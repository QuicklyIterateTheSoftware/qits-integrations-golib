package auth

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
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

// mockIdp is qits-idp as the ingress parts see it: discovery, keys, the
// client-credentials grant, and the token and session introspection APIs,
// which answer only this service's own client. No bypass: every credential
// is judged by this idp.
type mockIdp struct {
	*fakeIdp
	grants, tokenIntrospections, sessionIntrospections atomic.Int32
}

const (
	ownID, ownSecret = "dev-qits-svc", "own-secret"
	mavenID, mavenPW = "maven-ci", "maven-secret"
	otherID, otherPW = "other-aud", "other-secret"
)

func newMockIdp(t *testing.T) *mockIdp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	m := &mockIdp{fakeIdp: &fakeIdp{key: key, kid: "k1", ttl: time.Hour}}
	own := "Basic " + base64.StdEncoding.EncodeToString([]byte(ownID+":"+ownSecret))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /idp/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": m.issuer(), "jwks_uri": m.srv.URL + "/idp/jwks"})
	})
	mux.HandleFunc("GET /idp/jwks", func(w http.ResponseWriter, r *http.Request) {
		pub := m.key.PublicKey
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": m.kid, "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("POST /idp/token", func(w http.ResponseWriter, r *http.Request) {
		m.grants.Add(1)
		id, secret, _ := r.BasicAuth()
		if r.FormValue("grant_type") != "client_credentials" || r.FormValue("audience") != "" {
			http.Error(w, `{"error":"invalid_request"}`, 400)
			return
		}
		var tok string
		switch {
		case id == mavenID && secret == mavenPW:
			tok = m.mint(t, []string{RoleSystem}, time.Hour)
		case id == otherID && secret == otherPW:
			tok = m.mint(t, nil, time.Hour, func(c *Claims) { c.Audience = jwt.ClaimStrings{"elsewhere"} })
		default:
			http.Error(w, `{"error":"invalid_client"}`, 401)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": 3600})
	})
	mux.HandleFunc("POST /idp/api/tokens/introspect", func(w http.ResponseWriter, r *http.Request) {
		m.tokenIntrospections.Add(1)
		if r.Header.Get("Authorization") != own {
			http.Error(w, `{"error":"invalid_client"}`, 401)
			return
		}
		var in struct{ Token string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Token != "qits_tok_good" {
			http.Error(w, `{"error":"not_found"}`, 404)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": m.mint(t, []string{RoleSystem}, time.Hour), "expiresIn": 3600})
	})
	mux.HandleFunc("POST /idp/api/sessions/introspect", func(w http.ResponseWriter, r *http.Request) {
		m.sessionIntrospections.Add(1)
		if r.Header.Get("Authorization") != own {
			http.Error(w, `{"error":"invalid_client"}`, 401)
			return
		}
		var in struct{ Token string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Token != "live-session" {
			http.Error(w, `{"error":"not_found"}`, 404)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"userId": "u1", "username": "ann", "roles": []string{"qits:admin"},
			"expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	})
	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockIdp) normalizer() *Normalizer {
	return &Normalizer{
		Validator:   &Validator{IdpURL: m.issuer()},
		Client:      &ClientCredentials{ClientID: ownID, ClientSecret: ownSecret},
		Domain:      "example.test",
		RetryWindow: time.Millisecond,
	}
}

func basic(user, pw string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pw))
}

// seen is what the service's handler received.
type seen struct {
	called     bool
	auth       string
	claims     *Claims
	header     http.Header
	session    *Session
	subprotcol string
}

func (s *seen) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.called, s.auth, s.claims, s.header = true, r.Header.Get("Authorization"), ClaimsFrom(r.Context()), r.Header.Clone()
		s.session = SessionFrom(r.Context())
		s.subprotcol = r.Header.Get("Sec-WebSocket-Protocol")
	})
}

func do(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func request(method, path, authorization string) *http.Request {
	r := httptest.NewRequest(method, "https://ci.qits.example.test"+path, nil)
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	return r
}

func TestEveryCredentialFormArrivesAsABearerJWT(t *testing.T) {
	idp := newMockIdp(t)
	n := idp.normalizer()
	presented := idp.mint(t, []string{RoleAgent}, time.Hour)
	for name, authorization := range map[string]string{
		"bearer JWT":          "Bearer " + presented,
		"git oauth2 JWT":      basic("oauth2", presented),
		"bearer token":        "Bearer qits_tok_good",
		"basic token":         basic("token", "qits_tok_good"),
		"basic id and secret": basic(mavenID, mavenPW),
	} {
		var s seen
		rec := do(n.Middleware(s.handler()), request("GET", "/ci/api/runs", authorization))
		if rec.Code != 200 || !s.called {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
			continue
		}
		raw, ok := strings.CutPrefix(s.auth, "Bearer ")
		if !ok || strings.HasPrefix(raw, TokenPrefix) || strings.Count(raw, ".") != 2 {
			t.Errorf("%s: the handler got %q", name, s.auth)
		}
		if s.claims == nil || s.claims.Raw != raw {
			t.Errorf("%s: no claims on the context", name)
		}
		// The handler's own check accepts what it was handed.
		if _, err := n.Validator.Validate(t.Context(), raw); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestABasicAcceptanceIsCachedAndARefusalIsNot(t *testing.T) {
	idp := newMockIdp(t)
	h := idp.normalizer().Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for range 3 {
		if rec := do(h, request("GET", "/x", basic(mavenID, mavenPW))); rec.Code != 200 {
			t.Fatal(rec.Code)
		}
	}
	if got := idp.grants.Load(); got != 1 {
		t.Fatalf("grants = %d, want 1", got)
	}
	for range 2 {
		rec := do(h, request("GET", "/x", basic(mavenID, "wrong")))
		if rec.Code != 401 || !strings.Contains(strings.Join(rec.Header().Values("WWW-Authenticate"), "|"), `error="invalid_token"`) {
			t.Fatalf("%d %v", rec.Code, rec.Header())
		}
	}
	if got := idp.grants.Load(); got != 3 {
		t.Fatalf("grants = %d, want 3: a refusal was cached", got)
	}
}

func TestATokenAnswerIsCachedRefusalsToo(t *testing.T) {
	idp := newMockIdp(t)
	h := idp.normalizer().Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for range 2 {
		do(h, request("GET", "/x", "Bearer qits_tok_good"))
	}
	for range 2 {
		if rec := do(h, request("GET", "/x", "Bearer qits_tok_revoked")); rec.Code != 401 {
			t.Fatal(rec.Code)
		}
	}
	if got := idp.tokenIntrospections.Load(); got != 2 {
		t.Fatalf("introspections = %d, want 2", got)
	}
}

func TestATokenIsRefusedWithoutTheServicesOwnClient(t *testing.T) {
	idp := newMockIdp(t)
	n := idp.normalizer()
	n.Client = nil
	if rec := do(n.Middleware(http.NotFoundHandler()), request("GET", "/x", "Bearer qits_tok_good")); rec.Code != 401 {
		t.Fatal(rec.Code)
	}
	if idp.tokenIntrospections.Load() != 0 {
		t.Fatal("asked idp without a client")
	}
}

func TestRefusedCredentials(t *testing.T) {
	idp := newMockIdp(t)
	n := idp.normalizer()
	for name, authorization := range map[string]string{
		"another audience":   basic(otherID, otherPW),
		"expired JWT":        "Bearer " + idp.mint(t, nil, -time.Hour),
		"foreign audience":   "Bearer " + idp.mint(t, nil, time.Hour, func(c *Claims) { c.Audience = jwt.ClaimStrings{"x"} }),
		"garbage bearer":     "Bearer not-a-jwt",
		"basic without pair": "Basic " + base64.StdEncoding.EncodeToString([]byte("justone")),
		"basic not base64":   "Basic %%%",
		"oauth2 garbage":     basic("oauth2", "nope"),
	} {
		var s seen
		rec := do(n.Middleware(s.handler()), request("GET", "/x", authorization))
		if rec.Code != 401 || s.called {
			t.Errorf("%s: %d called=%v", name, rec.Code, s.called)
		}
	}
}

func TestANotAPairBasicIsRefusedWithoutAskingIdp(t *testing.T) {
	idp := newMockIdp(t)
	do(idp.normalizer().Middleware(http.NotFoundHandler()), request("GET", "/x", "Basic "+base64.StdEncoding.EncodeToString([]byte("id:"))))
	if idp.grants.Load() != 0 {
		t.Fatal("asked idp about a credential that is no pair")
	}
}

func TestAnAnonymousRequestIsRefusedExceptOnHealthAndDeclaredPaths(t *testing.T) {
	idp := newMockIdp(t)
	n := idp.normalizer()
	n.AnonymousPaths = []string{"/ci/api/public"}
	n.HealthPaths = []string{"/q/health/ready", "/ci/q/health"}
	for path, want := range map[string]int{
		"/ci/api/runs": 401, "/q/health/ready": 200, "/ci/q/health": 200, "/ci/api/public/x": 200, "/ci/api/publicx": 401,
		"/q/health": 401, "/q/health/live": 401,
		// spellings that a pattern or prefix match would let through
		"/api/x/q/health/ready":             401,
		"/ci/api/x/q/health/../secret":      401,
		"/q/health/ready/../../ci/api/runs": 401,
		"/q/health/ready/":                  401,
		"//q/health/ready":                  401,
		"/q/health%2Fready":                 401,
		"/ci/api/public/../runs":            401,
		"/ci/api/public/%2E%2E/runs":        401,
		"/ci/api/public%2F..%2Fruns":        401,
	} {
		var s seen
		rec := do(n.Middleware(s.handler()), request("GET", path, ""))
		if rec.Code != want {
			t.Errorf("%s: %d, want %d", path, rec.Code, want)
		}
		if want == 401 {
			ch := rec.Header().Values("WWW-Authenticate")
			if len(ch) != 2 || ch[0] != `Bearer realm="qits"` || ch[1] != `Basic realm="ci.qits.example.test"` {
				t.Errorf("%s: challenges %q", path, ch)
			}
		}
	}
	// A credential presented on an anonymous path is still checked.
	if rec := do(n.Middleware(http.NotFoundHandler()), request("GET", "/q/health", "Bearer junk")); rec.Code != 401 {
		t.Fatalf("junk on a health path: %d", rec.Code)
	}
}

func TestTheChallengeNamesTheRealmWhenTheServiceServesIt(t *testing.T) {
	idp := newMockIdp(t)
	n := idp.normalizer()
	n.Realm = true
	r := request("GET", "/v2/", "")
	r.Host = `registry.qits.example.test"x`
	rec := do(n.Middleware(http.NotFoundHandler()), r)
	if got := rec.Header().Values("WWW-Authenticate")[0]; got != `Bearer realm="https://registry.qits.example.testx/token",service="registry.qits.example.testx"` {
		t.Fatalf("challenge %q", got)
	}
	var body struct{ Errors []struct{ Code string } }
	if json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Errors[0].Code != "UNAUTHORIZED" {
		t.Fatalf("body %s", rec.Body)
	}
}

// qits-3523: a request that names qits-public's host is never told to log
// in there.
func TestTheChallengeNeverNamesThePublicHost(t *testing.T) {
	idp := newMockIdp(t)
	n := idp.normalizer()
	n.Realm = true
	r := request("GET", "/v2/", "")
	r.Host = "public.qits.example.test"
	rec := do(n.Middleware(http.NotFoundHandler()), r)
	for _, got := range rec.Header().Values("WWW-Authenticate") {
		if strings.Contains(got, "public") {
			t.Errorf("challenge %q names the public host", got)
		}
	}
}

func TestAnUnreachableIdpIs503NotA401(t *testing.T) {
	idp := newMockIdp(t)
	n := idp.normalizer()
	h := n.Middleware(http.NotFoundHandler())
	idp.srv.Close()
	for name, authorization := range map[string]string{
		"basic grant":  basic(mavenID, mavenPW),
		"token":        "Bearer qits_tok_good",
		"JWT, no keys": "Bearer " + idp.mint(t, nil, time.Hour),
	} {
		rec := do(h, request("GET", "/x", authorization))
		if rec.Code != 503 || rec.Header().Get("Retry-After") != "1" || len(rec.Header().Values("WWW-Authenticate")) != 0 {
			t.Errorf("%s: %d %v", name, rec.Code, rec.Header())
		}
	}
}

func TestQitsHeadersPassOnlyWithAServiceBearer(t *testing.T) {
	idp := newMockIdp(t)
	n := idp.normalizer()
	for name, tc := range map[string]struct {
		authorization string
		kept          bool
	}{
		"system JWT":           {"Bearer " + idp.mint(t, []string{RoleSystem}, time.Hour), true},
		"agent JWT":            {"Bearer " + idp.mint(t, []string{RoleAgent}, time.Hour), false},
		"basic for system JWT": {basic(mavenID, mavenPW), false},
		"token for system JWT": {"Bearer qits_tok_good", false},
		"anonymous":            {"", false},
	} {
		var s seen
		n.HealthPaths = []string{"/q/health"}
		r := request("GET", "/q/health", tc.authorization)
		r.Header.Set("X-Qits-On-Behalf-Of", "someone")
		r.Header.Set("X-Qits-Causation-Id", "c")
		do(n.Middleware(s.handler()), r)
		if kept := s.header.Get("X-Qits-On-Behalf-Of") != ""; kept != tc.kept {
			t.Errorf("%s: kept=%v", name, kept)
		}
	}
}

func upgrade(origin string, protocols ...string) *http.Request {
	r := request("GET", "/system/api/terminal", "")
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set("Connection", "Upgrade")
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	for _, p := range protocols {
		r.Header.Add("Sec-WebSocket-Protocol", p)
	}
	return r
}

func TestTheWebSocketBearerSubprotocol(t *testing.T) {
	idp := newMockIdp(t)
	n := idp.normalizer()
	good := idp.mint(t, []string{RoleAdmin}, time.Hour)

	for _, origin := range []string{"http://localhost:4200", "https://projects.qits.example.test", "https://qits.example.test"} {
		var s seen
		rec := do(n.Middleware(s.handler()), upgrade(origin, "chat, "+WebSocketBearerMarker, good))
		if rec.Code != 200 || s.auth != "Bearer "+good || s.subprotcol != "chat, "+WebSocketBearerMarker {
			t.Errorf("%s: %d auth=%q offer=%q", origin, rec.Code, s.auth, s.subprotcol)
		}
	}
	for _, origin := range []string{"https://evil.test", "https://example.test.evil.test", "", "null", "https://public.qits.example.test", "https://example.test", "https://node.example.test"} {
		if rec := do(n.Middleware(http.NotFoundHandler()), upgrade(origin, WebSocketBearerMarker+", "+good)); rec.Code != 403 {
			t.Errorf("%q: %d", origin, rec.Code)
		}
	}
	if rec := do(n.Middleware(http.NotFoundHandler()), upgrade("http://localhost", WebSocketBearerMarker)); rec.Code != 401 {
		t.Errorf("marker alone: %d", rec.Code)
	}
	if rec := do(n.Middleware(http.NotFoundHandler()), upgrade("http://localhost", WebSocketBearerMarker+", junk")); rec.Code != 401 {
		t.Errorf("junk token: %d", rec.Code)
	}
	// The offer replaces an Authorization header that was also sent.
	var s seen
	r := upgrade("http://localhost", WebSocketBearerMarker+", "+good)
	r.Header.Set("Authorization", "Bearer junk")
	do(n.Middleware(s.handler()), r)
	if s.auth != "Bearer "+good {
		t.Errorf("auth = %q", s.auth)
	}
}

func TestTheWebSocketBearerSubprotocolForPrivateSubdomains(t *testing.T) {
	idp := newMockIdp(t)
	good := idp.mint(t, []string{RoleAdmin}, time.Hour)

	// Default Normalizer refuses sibling project subdomains.
	defaultNorm := idp.normalizer()
	for _, origin := range []string{"https://acme.example.test", "https://app.acme.example.test"} {
		if rec := do(defaultNorm.Middleware(http.NotFoundHandler()), upgrade(origin, WebSocketBearerMarker+", "+good)); rec.Code != 403 {
			t.Errorf("default %s: %d, want 403", origin, rec.Code)
		}
	}

	// Opt-in Normalizer admits private sibling project subdomains (plus platform and loopback).
	optIn := idp.normalizer()
	optIn.AllowPrivateSubdomainsWebSocketBearer = true
	for _, origin := range []string{
		"https://acme.example.test",
		"https://app.acme.example.test",
		"https://App.Acme.Example.Test",
		"https://qits.example.test",
		"https://workspaces.qits.example.test",
		"http://localhost:4200",
	} {
		var s seen
		rec := do(optIn.Middleware(s.handler()), upgrade(origin, WebSocketBearerMarker+", "+good))
		if rec.Code != 200 || s.auth != "Bearer "+good || s.subprotcol != WebSocketBearerMarker {
			t.Errorf("opt-in %s: %d auth=%q offer=%q", origin, rec.Code, s.auth, s.subprotcol)
		}
	}

	// Blocked origins still get 403 even when opted in.
	for _, origin := range []string{
		"https://public.example.test",
		"https://app.public.example.test",
		"https://public.qits.example.test",
		"https://x.public.qits.example.test",
		"https://nodes.example.test",
		"https://web1.nodes.example.test",
		"https://node.example.test",
		"https://x.node.example.test",
		"https://example.test",
		"https://a.b.acme.example.test",
		"https://a.b.qits.example.test",
		"http://app.acme.example.test",
		"https://app.acme.example.test:8443",
		"https://app.acme.example.test.",
		"null",
		"",
		"https://evil.test",
	} {
		if rec := do(optIn.Middleware(http.NotFoundHandler()), upgrade(origin, WebSocketBearerMarker+", "+good)); rec.Code != 403 {
			t.Errorf("opt-in blocked %q: %d, want 403", origin, rec.Code)
		}
	}

	// SessionGate never accepts cookies from sibling project subdomains even when Normalizer opts in for WS bearer.
	var s seen
	gated := idp.gate().Middleware(optIn.Middleware(s.handler()))
	for _, origin := range []string{"https://acme.example.test", "https://app.acme.example.test"} {
		post := page("docs.qits.example.test", "/docs/x", "live-session")
		post.Method = http.MethodPost
		post.Header.Set("Sec-Fetch-Mode", "cors")
		post.Header.Set("Origin", origin)
		if rec := do(gated, post); rec.Code != 403 {
			t.Errorf("cookie POST from %s: %d, want 403", origin, rec.Code)
		}

		cookieWS := page("docs.qits.example.test", "/docs/x", "live-session")
		cookieWS.Header.Set("Sec-Fetch-Mode", "cors")
		cookieWS.Header.Set("Origin", origin)
		cookieWS.Header.Set("Upgrade", "websocket")
		if rec := do(gated, cookieWS); rec.Code != 403 {
			t.Errorf("cookie WS from %s: %d, want 403", origin, rec.Code)
		}

		s = seen{}
		bearerWS := upgrade(origin, WebSocketBearerMarker+", "+good)
		if rec := do(gated, bearerWS); rec.Code != 200 || s.auth != "Bearer "+good {
			t.Errorf("bearer WS through SessionGate from %s: %d auth=%q", origin, rec.Code, s.auth)
		}
	}
}

func realmGet(n *Normalizer, authorization string) *httptest.ResponseRecorder {
	r := request("GET", "/token?service=registry&scope=repository:x:pull", authorization)
	r.Host = "registry.qits.example.test"
	return do(&DockerRealm{Normalizer: n}, r)
}

func TestTheDockerRealm(t *testing.T) {
	idp := newMockIdp(t)
	n := idp.normalizer()
	n.Realm = true
	presented := idp.mint(t, nil, 10*time.Minute)

	for name, authorization := range map[string]string{
		"client id and secret": basic(mavenID, mavenPW),
		"token":                basic("token", "qits_tok_good"),
		"oauth2 JWT":           basic("oauth2", presented),
	} {
		rec := realmGet(n, authorization)
		var got struct {
			Token       string `json:"token"`
			AccessToken string `json:"access_token"`
			ExpiresIn   int64  `json:"expires_in"`
			IssuedAt    string `json:"issued_at"`
		}
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Token == "" || got.Token != got.AccessToken ||
			got.ExpiresIn <= 0 || got.IssuedAt == "" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
		if name == "oauth2 JWT" && (got.Token != presented || got.ExpiresIn > 600) {
			t.Errorf("oauth2: token changed or expires_in %d", got.ExpiresIn)
		}
	}
	rec := realmGet(n, "")
	if rec.Code != 401 || len(rec.Header().Values("WWW-Authenticate")) != 1 || rec.Header().Get("WWW-Authenticate") != `Basic realm="registry.qits.example.test"` {
		t.Errorf("no credential: %d %v", rec.Code, rec.Header())
	}
	for name, authorization := range map[string]string{
		"wrong secret":  basic(mavenID, "x"),
		"revoked token": basic("token", "qits_tok_bad"),
		"bad JWT":       basic("oauth2", "x.y.z"),
	} {
		if rec := realmGet(n, authorization); rec.Code != 401 || rec.Header().Get("WWW-Authenticate") != "" {
			t.Errorf("%s: %d %v", name, rec.Code, rec.Header())
		}
	}
	r := request("PUT", "/token", basic(mavenID, mavenPW))
	if rec := do(&DockerRealm{Normalizer: n}, r); rec.Code != 405 {
		t.Errorf("PUT: %d", rec.Code)
	}
	idp.srv.Close()
	if rec := realmGet(idp.normalizer(), basic(mavenID, mavenPW)); rec.Code != 502 {
		t.Errorf("idp away: %d", rec.Code)
	}
}

func (m *mockIdp) gate() *SessionGate {
	return &SessionGate{
		Client:      &ClientCredentials{ClientID: ownID, ClientSecret: ownSecret},
		IdpURL:      m.issuer(),
		Domain:      "example.test",
		RetryWindow: time.Millisecond,
	}
}

func page(host, uri, cookie string) *http.Request {
	r := httptest.NewRequest("GET", "https://"+host+uri, nil)
	r.Host = host
	r.Header.Set("Sec-Fetch-Mode", "navigate")
	if cookie != "" {
		r.AddCookie(&http.Cookie{Name: "qits-session", Value: cookie})
	}
	return r
}

func TestASessionOpensAPageAndWritesNoIdentity(t *testing.T) {
	idp := newMockIdp(t)
	g := idp.gate()
	n := idp.normalizer()
	var s seen
	h := g.Middleware(n.Middleware(s.handler()))
	r := page("docs.qits.example.test", "/docs/guide", "live-session")
	r.Header.Set("X-Qits-User", "spoofed")
	rec := do(h, r)
	if rec.Code != 200 || s.session == nil || s.session.Username != "ann" || s.auth != "" || s.header.Get("X-Qits-User") != "" {
		t.Fatalf("%d session=%+v auth=%q header=%v", rec.Code, s.session, s.auth, s.header)
	}
	do(h, page("docs.qits.example.test", "/docs/guide", "live-session"))
	if got := idp.sessionIntrospections.Load(); got != 1 {
		t.Fatalf("introspections = %d, want 1 (cached)", got)
	}
}

func TestANavigationWithoutASessionGoesToTheLoginPage(t *testing.T) {
	idp := newMockIdp(t)
	h := idp.gate().Middleware(http.NotFoundHandler())
	for _, tc := range []struct{ host, uri, cookie, location string }{
		{"docs.qits.example.test", "/docs/guide?x=1", "", "https://idp.qits.example.test/idp/login?return_host=docs.qits.example.test&return_path=%2Fdocs%2Fguide%3Fx%3D1"},
		{"docs.qits.example.test", "/docs", "dead-session", "https://idp.qits.example.test/idp/login?return_host=docs.qits.example.test&return_path=%2Fdocs"},
		{"evil.test", "/docs", "", "https://idp.qits.example.test/idp/login?return_host=qits.example.test&return_path=%2Fdocs"},
		{"a.b.c.d.example.test", "/", "", "https://idp.qits.example.test/idp/login?return_host=qits.example.test&return_path=%2F"},
		{"docs.qits.example.test", "//evil.test/x", "", "https://idp.qits.example.test/idp/login?return_host=docs.qits.example.test&return_path=%2F"},
	} {
		r := page(tc.host, "/", tc.cookie)
		r.URL, _ = url.ParseRequestURI(tc.uri)
		r.RequestURI = tc.uri
		rec := do(h, r)
		if rec.Code != 302 || rec.Header().Get("Location") != tc.location || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s%s: %d %q", tc.host, tc.uri, rec.Code, rec.Header().Get("Location"))
		}
	}
	// Without Sec-Fetch-Mode a GET that accepts HTML is a navigation too.
	r := page("docs.qits.example.test", "/docs", "")
	r.Header.Del("Sec-Fetch-Mode")
	r.Header.Set("Accept", "text/html,*/*")
	if rec := do(h, r); rec.Code != 302 {
		t.Errorf("Accept text/html: %d", rec.Code)
	}
}

func TestAFetchWithoutASessionIsA401ItCanRead(t *testing.T) {
	idp := newMockIdp(t)
	h := idp.gate().Middleware(http.NotFoundHandler())
	r := page("docs.qits.example.test", "/docs/api/x", "")
	r.Header.Set("Sec-Fetch-Mode", "cors")
	rec := do(h, r)
	var body struct{ Error, Login string }
	if rec.Code != 401 || json.Unmarshal(rec.Body.Bytes(), &body) != nil || !strings.HasPrefix(body.Login, "https://idp.qits.example.test/idp/login?") ||
		rec.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestAMachineCredentialPassesTheGateToTheNormalizer(t *testing.T) {
	idp := newMockIdp(t)
	var s seen
	h := idp.gate().Middleware(idp.normalizer().Middleware(s.handler()))
	r := page("docs.qits.example.test", "/docs", "")
	r.Header.Set("Authorization", basic(mavenID, mavenPW))
	if rec := do(h, r); rec.Code != 200 || s.session != nil || !strings.HasPrefix(s.auth, "Bearer ") {
		t.Fatalf("%d %+v", rec.Code, s)
	}
	if idp.sessionIntrospections.Load() != 0 {
		t.Fatal("a machine credential was taken for a session")
	}
	r = page("docs.qits.example.test", "/docs", "")
	r.Header.Set("Authorization", "Bearer junk")
	if rec := do(h, r); rec.Code != 401 {
		t.Fatalf("junk bearer: %d", rec.Code)
	}
}

func TestOnlyTheGatedPathsAreGated(t *testing.T) {
	idp := newMockIdp(t)
	g := idp.gate()
	g.Paths = []string{"/docs/guide"}
	var s seen
	h := g.Middleware(idp.normalizer().Middleware(s.handler()))
	if rec := do(h, page("docs.qits.example.test", "/docs/api/x", "")); rec.Code != 401 || rec.Header().Get("Location") != "" {
		t.Fatalf("ungated path: %d", rec.Code)
	}
	if rec := do(h, page("docs.qits.example.test", "/docs/guide/a", "")); rec.Code != 302 {
		t.Fatalf("gated path: %d", rec.Code)
	}
}

func TestACachedSessionOutlivesAnIdpThatIsBeingReplaced(t *testing.T) {
	idp := newMockIdp(t)
	now := time.Now()
	g := idp.gate()
	g.Now = func() time.Time { return now }
	var s seen
	h := g.Middleware(s.handler())
	do(h, page("docs.qits.example.test", "/docs", "live-session"))
	idp.srv.Close()
	now = now.Add(DefaultSessionTTL + 30*time.Second) // stale, inside the grace
	s = seen{}
	if rec := do(h, page("docs.qits.example.test", "/docs", "live-session")); rec.Code != 200 || s.session == nil {
		t.Fatalf("inside the grace: %d", rec.Code)
	}
	now = now.Add(DefaultSessionStaleGrace)
	if rec := do(h, page("docs.qits.example.test", "/docs", "live-session")); rec.Code != 302 {
		t.Fatalf("past the grace: %d", rec.Code)
	}
}

func TestASessionNobodyVouchedForIsRefusedWhileIdpIsAway(t *testing.T) {
	idp := newMockIdp(t)
	g := idp.gate()
	idp.srv.Close()
	if rec := do(g.Middleware(http.NotFoundHandler()), page("docs.qits.example.test", "/docs", "live-session")); rec.Code != 302 {
		t.Fatalf("%d", rec.Code)
	}
}

func TestTheGateRefusesToStartWithoutItsClient(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	(&SessionGate{Domain: "example.test"}).Middleware(http.NotFoundHandler())
}

func TestTheNormalizerRefusesToStartWithoutAValidator(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	(&Normalizer{}).Middleware(http.NotFoundHandler())
}

func TestBelieveUntil(t *testing.T) {
	now := time.Unix(1000, 0)
	if got := believeUntil(now, 5*time.Minute, now.Add(time.Hour)); !got.Equal(now.Add(5 * time.Minute)) {
		t.Fatal(got)
	}
	if got := believeUntil(now, 5*time.Minute, now.Add(90*time.Second)); !got.Equal(now.Add(30 * time.Second)) {
		t.Fatal(got)
	}
	if got := believeUntil(now, 5*time.Minute, now.Add(10*time.Second)); !got.Equal(now) {
		t.Fatal(got)
	}
}

func TestNoDeclaredPathsMeansNothingIsAnonymous(t *testing.T) {
	idp := newMockIdp(t)
	for _, path := range []string{"/q/health", "/q/health/ready", "/x/q/health/live"} {
		if rec := do(idp.normalizer().Middleware(http.NotFoundHandler()), request("GET", path, "")); rec.Code != 401 {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
}

func TestACookieAloneMustComeFromAPlatformPageToWrite(t *testing.T) {
	idp := newMockIdp(t)
	var s seen
	h := idp.gate().Middleware(idp.normalizer().Middleware(s.handler()))
	for name, tc := range map[string]struct {
		method, origin, referer string
		upgrade                 bool
		want                    int
	}{
		"GET, no origin":               {"GET", "", "", false, 200},
		"POST from the platform":       {"POST", "https://docs.qits.example.test", "", false, 200},
		"POST from the door":           {"POST", "https://qits.example.test", "", false, 200},
		"POST from the apex":           {"POST", "https://example.test", "", false, 403},
		"POST from another site":       {"POST", "https://evil.test", "", false, 403},
		"POST from qits-public":        {"POST", "https://public.qits.example.test", "", false, 403},
		"POST from a null origin":      {"POST", "null", "", false, 403},
		"socket from qits-public":      {"GET", "https://public.qits.example.test", "", true, 403},
		"navigating POST, public ref":  {"POST", "", "https://public.qits.example.test/x", false, 403},
		"POST from a look-alike":       {"POST", "https://example.test.evil.test", "", false, 403},
		"POST from a loopback page":    {"POST", "http://localhost:4200", "", false, 403},
		"POST with no origin":          {"POST", "", "", false, 403},
		"DELETE from another site":     {"DELETE", "https://evil.test", "", false, 403},
		"socket from the platform":     {"GET", "https://docs.qits.example.test", "", true, 200},
		"socket from another site":     {"GET", "https://evil.test", "", true, 403},
		"socket with no origin":        {"GET", "", "", true, 403},
		"socket from a loopback page":  {"GET", "http://localhost", "", true, 403},
		"navigating POST, referer ok":  {"POST", "", "https://docs.qits.example.test/docs/x", false, 200},
		"navigating POST, referer bad": {"POST", "", "https://evil.test/x", false, 403},
	} {
		s = seen{}
		r := page("docs.qits.example.test", "/docs/x", "live-session")
		r.Method = tc.method
		if tc.method != "POST" || tc.referer == "" {
			r.Header.Set("Sec-Fetch-Mode", "cors")
		}
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		if tc.referer != "" {
			r.Header.Set("Referer", tc.referer)
		}
		if tc.upgrade {
			r.Header.Set("Upgrade", "websocket")
		}
		if rec := do(h, r); rec.Code != tc.want {
			t.Errorf("%s: %d, want %d", name, rec.Code, tc.want)
		}
	}
	// A request with its own credential is not held to the origin.
	r := page("docs.qits.example.test", "/docs/x", "live-session")
	r.Method = "POST"
	r.Header.Set("Origin", "https://evil.test")
	r.Header.Set("Authorization", basic(mavenID, mavenPW))
	if rec := do(h, r); rec.Code != 200 {
		t.Errorf("own credential: %d", rec.Code)
	}
}
