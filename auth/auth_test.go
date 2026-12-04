package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// fakeIdp is a minimal qits-idp: discovery, JWKS and a client-credentials token endpoint.
type fakeIdp struct {
	srv        *httptest.Server
	key        *rsa.PrivateKey
	kid        string
	tokenCalls atomic.Int32
	jwksCalls  atomic.Int32
	ttl        time.Duration
}

func newFakeIdp(t *testing.T) *fakeIdp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIdp{key: key, kid: "k1", ttl: time.Hour}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /idp/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":         f.issuer(),
			"jwks_uri":       f.srv.URL + "/idp/jwks",
			"token_endpoint": f.srv.URL + "/idp/token",
		})
	})
	mux.HandleFunc("GET /idp/jwks", func(w http.ResponseWriter, r *http.Request) {
		f.jwksCalls.Add(1)
		pub := f.key.PublicKey
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": f.kid, "use": "sig", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("POST /idp/token", func(w http.ResponseWriter, r *http.Request) {
		f.tokenCalls.Add(1)
		// qits-idp form-decodes both halves (RFC 6749 §2.3.1).
		id, secret, ok := r.BasicAuth()
		id, _ = url.QueryUnescape(id)
		secret, _ = url.QueryUnescape(secret)
		if !ok || id != "dev-qits-go" || secret != "s3cr+t" {
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		}
		if r.FormValue("grant_type") != "client_credentials" || r.FormValue("audience") != Audience {
			http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": f.mint(t, []string{RoleSystem}, f.ttl),
			"token_type":   "Bearer",
			"expires_in":   int(f.ttl.Seconds()),
		})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeIdp) issuer() string { return f.srv.URL + "/idp" }

func (f *fakeIdp) mint(t *testing.T, groups []string, ttl time.Duration, mutate ...func(*Claims)) string {
	t.Helper()
	c := &Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    f.issuer(),
			Subject:   "dev-qits-go",
			Audience:  jwt.ClaimStrings{Audience},
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(ttl)),
		},
		Groups: groups,
	}
	for _, m := range mutate {
		m(c)
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = f.kid
	s, err := tok.SignedString(f.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFromEnvDerivesTheIdpFromTheDomain(t *testing.T) {
	t.Setenv("QITS_RESOURCE_IDP_URL", "")
	t.Setenv("QITS_DOMAIN", "example.test")
	t.Setenv("QITS_RESOURCE_IDP_CLIENT_ID", "dev-qits-go")
	t.Setenv("QITS_RESOURCE_IDP_CLIENT_SECRET", "x")
	cc, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cc.TokenURL != "https://idp.qits.example.test/idp/token" {
		t.Fatalf("TokenURL = %s", cc.TokenURL)
	}
	t.Setenv("QITS_RESOURCE_IDP_URL", "http://dev-qits-idp:8080/idp/")
	cc, _ = FromEnv()
	if cc.TokenURL != "http://dev-qits-idp:8080/idp/token" {
		t.Fatalf("TokenURL = %s", cc.TokenURL)
	}
	t.Setenv("QITS_RESOURCE_IDP_URL", "")
	t.Setenv("QITS_DOMAIN", "")
	if _, err := FromEnv(); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("err = %v, want ErrNotConfigured", err)
	}
}

func TestClientCredentialsGetsCachesAndRenews(t *testing.T) {
	idp := newFakeIdp(t)
	now := time.Now()
	cc := &ClientCredentials{
		TokenURL: idp.srv.URL + "/idp/token", ClientID: "dev-qits-go", ClientSecret: "s3cr+t",
		Now: func() time.Time { return now },
	}
	ctx := context.Background()
	first, err := cc.Token(ctx)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := cc.Token(ctx)
	if again != first || idp.tokenCalls.Load() != 1 {
		t.Fatalf("token not cached: %d calls", idp.tokenCalls.Load())
	}
	now = now.Add(time.Hour - 20*time.Second) // inside the 30 s renewal window
	if _, err := cc.Token(ctx); err != nil {
		t.Fatal(err)
	}
	if idp.tokenCalls.Load() != 2 {
		t.Fatalf("token not renewed before exp: %d calls", idp.tokenCalls.Load())
	}
	cc.Invalidate()
	_, _ = cc.Token(ctx)
	if idp.tokenCalls.Load() != 3 {
		t.Fatalf("Invalidate did not force a new token: %d calls", idp.tokenCalls.Load())
	}

	// The token it got passes the validator.
	tok, _ := cc.Token(ctx)
	claims, err := (&Validator{IdpURL: idp.issuer()}).Validate(ctx, tok)
	if err != nil || !claims.HasRole(RoleSystem) {
		t.Fatalf("own token refused: %v", err)
	}
}

func TestClientCredentialsReportsARefusal(t *testing.T) {
	idp := newFakeIdp(t)
	cc := &ClientCredentials{TokenURL: idp.srv.URL + "/idp/token", ClientID: "dev-qits-go", ClientSecret: "wrong"}
	if _, err := cc.Token(context.Background()); err == nil {
		t.Fatal("a refused client got a token")
	}
}

func TestValidatorRefusesBadTokens(t *testing.T) {
	idp := newFakeIdp(t)
	v := &Validator{IdpURL: idp.issuer()}
	ctx := context.Background()
	other, _ := rsa.GenerateKey(rand.Reader, 2048)

	cases := map[string]string{
		"expired":        idp.mint(t, nil, -time.Hour),
		"wrong audience": idp.mint(t, nil, time.Hour, func(c *Claims) { c.Audience = jwt.ClaimStrings{"someone-else"} }),
		"wrong issuer":   idp.mint(t, nil, time.Hour, func(c *Claims) { c.Issuer = "https://evil" }),
		"not a jwt":      "abc.def.ghi",
	}
	forged := jwt.NewWithClaims(jwt.SigningMethodRS256, &Claims{RegisteredClaims: jwt.RegisteredClaims{
		Issuer: idp.issuer(), Audience: jwt.ClaimStrings{Audience}, ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}})
	forged.Header["kid"] = idp.kid
	cases["wrong key"], _ = forged.SignedString(other)
	hs := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{Issuer: idp.issuer()})
	cases["HS256"], _ = hs.SignedString([]byte("k"))

	for name, tok := range cases {
		if _, err := v.Validate(ctx, tok); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("%s: err = %v, want ErrUnauthenticated", name, err)
		}
	}
}

func TestValidatorRefetchesKeysOnUnknownKid(t *testing.T) {
	idp := newFakeIdp(t)
	v := &Validator{IdpURL: idp.issuer(), MinRefresh: time.Nanosecond}
	ctx := context.Background()
	if _, err := v.Validate(ctx, idp.mint(t, nil, time.Hour)); err != nil {
		t.Fatal(err)
	}
	// The idp rotates its key.
	idp.key, _ = rsa.GenerateKey(rand.Reader, 2048)
	idp.kid = "k2"
	if _, err := v.Validate(ctx, idp.mint(t, nil, time.Hour)); err != nil {
		t.Fatalf("rotated key refused: %v", err)
	}
	if idp.jwksCalls.Load() != 2 {
		t.Fatalf("jwks calls = %d, want 2", idp.jwksCalls.Load())
	}
}

func TestMiddleware(t *testing.T) {
	idp := newFakeIdp(t)
	v := &Validator{IdpURL: idp.issuer()}
	var seen *Claims
	h := v.Middleware(RoleAdmin)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = ClaimsFrom(r.Context())
	}))
	call := func(auth string) int {
		r := httptest.NewRequest(http.MethodGet, "/api/x", nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if code := call(""); code != 401 {
		t.Fatalf("no bearer: %d", code)
	}
	if code := call("Bearer garbage"); code != 401 {
		t.Fatalf("bad bearer: %d", code)
	}
	if code := call("Bearer " + idp.mint(t, []string{RoleAgent}, time.Hour)); code != 403 {
		t.Fatalf("agent on an admin API: %d", code)
	}
	if code := call("Bearer " + idp.mint(t, []string{RoleAdmin}, time.Hour)); code != 200 || seen == nil || !seen.HasRole(RoleAdmin) {
		t.Fatalf("admin: %d %+v", code, seen)
	}
	if code := call("bearer " + idp.mint(t, []string{RoleSystem}, time.Hour)); code != 200 {
		t.Fatalf("qits:system must pass every API: %d", code)
	}
}

func TestMiddlewareAnswers503WhenTheIdpIsDown(t *testing.T) {
	idp := newFakeIdp(t)
	tok := idp.mint(t, []string{RoleSystem}, time.Hour)
	v := &Validator{IdpURL: idp.issuer()}
	idp.srv.Close()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	v.Middleware()(http.NotFoundHandler()).ServeHTTP(w, r)
	if w.Code != 503 {
		t.Fatalf("code = %d, want 503", w.Code)
	}
}

func TestTokenErrorsShowNoSecrets(t *testing.T) {
	const secret = "Sup3rS3cret"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_client","error_description":"bad secret ` + secret + `"}`))
	}))
	defer srv.Close()
	for _, tokenURL := range []string{srv.URL + "/idp/token", "http://user:" + secret + "@127.0.0.1:1/idp/token", "http://u:" + secret + "@bad host/"} {
		cc := &ClientCredentials{TokenURL: tokenURL, ClientID: "c", ClientSecret: secret}
		_, err := cc.Token(context.Background())
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("error shows a secret: %v", err)
		}
	}
}
