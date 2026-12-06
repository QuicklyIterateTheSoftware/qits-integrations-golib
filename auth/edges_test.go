package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// keyServer is an idp front whose discovery names the fake idp's issuer and
// whose JWKS answer the test chooses.
type keyServer struct {
	srv   *httptest.Server
	jwks  atomic.Value // func(w http.ResponseWriter)
	calls atomic.Int32
}

func newKeyServer(t *testing.T, idp *fakeIdp) *keyServer {
	t.Helper()
	k := &keyServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": idp.issuer(), "jwks_uri": k.srv.URL + "/jwks"})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, r *http.Request) {
		k.calls.Add(1)
		k.jwks.Load().(func(http.ResponseWriter))(w)
	})
	k.srv = httptest.NewServer(mux)
	t.Cleanup(k.srv.Close)
	return k
}

func jwk(idp *fakeIdp, kty, kid, use string) map[string]string {
	pub := idp.key.PublicKey
	return map[string]string{
		"kty": kty, "kid": kid, "use": use,
		"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}
}

func keys(set ...map[string]string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { _ = json.NewEncoder(w).Encode(map[string]any{"keys": set}) }
}

func TestNewValidatorReadsTheIdpFromTheEnvironment(t *testing.T) {
	t.Setenv("QITS_RESOURCE_IDP_URL", "http://dev-qits-idp:8080/idp/")
	if got := NewValidator().IdpURL; got != "http://dev-qits-idp:8080/idp" {
		t.Fatalf("IdpURL = %q", got)
	}
	t.Setenv("QITS_RESOURCE_IDP_URL", "")
	t.Setenv("QITS_DOMAIN", "")
	if _, err := NewValidator().Validate(context.Background(), "x"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("err = %v, want ErrNotConfigured", err)
	}
}

func TestDiscoveryFailures(t *testing.T) {
	ctx := context.Background()
	answer := func(status int, body string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	cases := map[string]string{
		"names no issuer or jwks_uri":        answer(200, `{"issuer":"x"}`).URL,
		"answered 500":                       answer(500, `{}`).URL,
		"invalid character":                  answer(200, `not json`).URL,
		"the address is not usable":          "http://u:secret@[::1",
		"GET http://u:xxxxx@" + gone.URL[7:]: "http://u:secret@" + gone.URL[7:],
	}
	for want, idp := range cases {
		_, err := (&Validator{IdpURL: idp}).Validate(ctx, "x")
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: err = %v", want, err)
		}
		if errors.Is(err, ErrUnauthenticated) {
			t.Errorf("%s: an idp failure reads as a refused bearer", want)
		}
	}
}

func TestJWKSDownIsNotARefusal(t *testing.T) {
	idp := newFakeIdp(t)
	ks := newKeyServer(t, idp)
	ks.jwks.Store(func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) })
	v := &Validator{IdpURL: ks.srv.URL}
	tok := idp.mint(t, []string{RoleSystem}, time.Hour)

	_, err := v.Validate(context.Background(), tok)
	var fe *fetchError
	if !errors.As(err, &fe) || errors.Is(err, ErrUnauthenticated) || !strings.Contains(err.Error(), "answered 502") {
		t.Fatalf("err = %v", err)
	}
	if errors.Unwrap(fe) == nil || errors.Unwrap(fe).Error() != fe.Error() {
		t.Fatalf("fetchError does not unwrap to its cause: %v", errors.Unwrap(fe))
	}

	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	v.Middleware()(http.NotFoundHandler()).ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d, want 503", w.Code)
	}
}

func TestJWKSSkipsKeysItCannotUse(t *testing.T) {
	idp := newFakeIdp(t)
	ks := newKeyServer(t, idp)
	badN := jwk(idp, "RSA", "bad-n", "sig")
	badN["n"] = "!!"
	longE := jwk(idp, "RSA", "long-e", "sig")
	longE["e"] = base64.RawURLEncoding.EncodeToString([]byte{1, 2, 3, 4, 5})
	ks.jwks.Store(keys(
		jwk(idp, "EC", "ec", "sig"),
		jwk(idp, "RSA", "enc", "enc"),
		badN, longE,
		jwk(idp, "RSA", "k1", ""), // no use means any use
	))
	v := &Validator{IdpURL: ks.srv.URL}
	ctx := context.Background()
	if _, err := v.Validate(ctx, idp.mint(t, nil, time.Hour)); err != nil {
		t.Fatalf("the usable key was not taken: %v", err)
	}
	if len(v.keys) != 1 {
		t.Fatalf("keys taken: %d, want 1", len(v.keys))
	}
	for _, kid := range []string{"ec", "enc", "bad-n", "long-e"} {
		idp.kid = kid
		_, err := v.Validate(ctx, idp.mint(t, nil, time.Hour))
		if !errors.Is(err, ErrUnauthenticated) || !strings.Contains(err.Error(), "unknown signing key") {
			t.Errorf("%s: err = %v", kid, err)
		}
	}
	// Within MinRefresh an unknown kid does not refetch the keys.
	if ks.calls.Load() != 1 {
		t.Fatalf("jwks calls = %d, want 1", ks.calls.Load())
	}
}

func TestATokenWithoutKidMatchesTheOnlyKey(t *testing.T) {
	idp := newFakeIdp(t)
	v := &Validator{IdpURL: idp.issuer()}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, &Claims{RegisteredClaims: jwt.RegisteredClaims{
		Issuer: idp.issuer(), Audience: jwt.ClaimStrings{Audience}, ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}})
	raw, err := tok.SignedString(idp.key)
	if err != nil {
		t.Fatal(err)
	}
	c, err := v.Validate(context.Background(), raw)
	if err != nil || c.Raw != raw {
		t.Fatalf("claims %+v, err %v", c, err)
	}
}

func TestTokenResponseFailures(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"token response: unexpected EOF": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte(`{"access_token":`))
		},
		"holds no access_token": func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"expires_in":60}`))
		},
		"answered 400": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`not json`))
		},
	}
	for want, h := range cases {
		srv := httptest.NewServer(h)
		_, err := (&ClientCredentials{TokenURL: srv.URL, ClientID: "c"}).Token(context.Background())
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", want, err)
		}
	}
}

func TestOAuthErrorShowsOnlyAPlainCode(t *testing.T) {
	cases := map[string]string{
		`{"error":"invalid_client"}`:                  ": invalid_client",
		`{"error":"Invalid client <script>"}`:         "",
		`{"error":""}`:                                "",
		`{"error":"` + strings.Repeat("a", 65) + `"}`: "",
		`not json`: "",
	}
	for body, want := range cases {
		if got := oauthError([]byte(body)); got != want {
			t.Errorf("oauthError(%s) = %q, want %q", body, got, want)
		}
	}
}

func TestPactProbesFail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	ctx := t.Context()
	if err := PactDiscover(ctx, srv.Client(), srv.URL); err == nil || !strings.Contains(err.Error(), "names no issuer or jwks_uri") {
		t.Fatalf("discovery without names: %v", err)
	}
	if err := PactMint(ctx, srv.Client(), srv.URL+"/", "id", "secret"); err == nil || !strings.Contains(err.Error(), "holds no access_token") {
		t.Fatalf("mint without a token: %v", err)
	}
}
