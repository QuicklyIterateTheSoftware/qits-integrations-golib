package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// constIdp answers every POST with one status and body: an idp that answers
// but holds nothing usable.
func constIdp(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func closedURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	return srv.URL
}

func TestTheLRUKeepsTheRecentAndDropsTheOldest(t *testing.T) {
	c := newLRU[int](2)
	c.put("a", 1)
	c.put("b", 2)
	c.put("a", 10) // an update moves a to the front
	c.put("c", 3)  // so b, the oldest, goes
	if _, ok := c.get("b"); ok {
		t.Fatal("the oldest entry was kept")
	}
	if v, ok := c.get("a"); !ok || v != 10 {
		t.Fatalf("a = %d, %v", v, ok)
	}
	c.remove("a")
	c.remove("missing")
	if _, ok := c.get("a"); ok {
		t.Fatal("a removed entry is still there")
	}
	if v, ok := c.get("c"); !ok || v != 3 {
		t.Fatalf("c = %d, %v", v, ok)
	}
	if newLRU[int](0).cap != 1024 {
		t.Fatal("no default capacity")
	}
}

func TestReadSessionRefusesWhatCannotBeAHeader(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON":        `{`,
		"blank user id":   `{"userId":" ","username":"ann"}`,
		"control in name": `{"userId":"u1","username":"an\nn"}`,
		"DEL in user id":  `{"userId":"u\u007f1","username":"ann"}`,
		"no username":     `{"userId":"u1"}`,
	} {
		if s := readSession([]byte(body)); s != nil {
			t.Errorf("%s: %+v", name, s)
		}
	}
	s := readSession([]byte(`{"userId":"u1","username":"ann","roles":[" qits:admin ","","a,b","x\ty"],"expiresAt":"bad"}`))
	if s == nil || strings.Join(s.Roles, "|") != "qits:admin" || s.ExpiresAt.Year() != 9999 {
		t.Fatalf("%+v", s)
	}
}

func TestLoginLocationHelpers(t *testing.T) {
	if !browserHost("example.test", "example.test") || browserHost("a.b.c.d.example.test", "example.test") ||
		browserHost("public.qits.example.test", "example.test") || browserHost("x.public.qits.example.test", "example.test") ||
		!browserHost("ci.qits.example.test", "example.test") {
		t.Fatal("browserHost")
	}
	for raw, want := range map[string]string{
		"":                  "",
		"a/b":               "",
		"user@host":         "",
		"[::1":              "",
		"Docs.Example.Test": "docs.example.test",
		" host:8443 ":       "host:8443",
	} {
		if got := authorityOf(raw); got != want {
			t.Errorf("authorityOf(%q) = %q, want %q", raw, got, want)
		}
	}
	for uri, want := range map[string]string{
		"":         "/",
		"  ":       "/",
		"/a\x00b":  "/",
		"/a\x7fb":  "/",
		`/\evil`:   "/",
		"relative": "/",
		"/ok?x=1":  "/ok?x=1",
	} {
		if got := redirectTarget(uri); got != want {
			t.Errorf("redirectTarget(%q) = %q, want %q", uri, got, want)
		}
	}
}

func TestAWriteWithABrokenRefererIsRefused(t *testing.T) {
	idp := newMockIdp(t)
	var s seen
	h := idp.gate().Middleware(s.handler())
	for _, referer := range []string{"", "%zz", "/only/a/path", "https://evil.test/x"} {
		r := page("docs.qits.example.test", "/docs", "live-session")
		r.Method = http.MethodPost
		if referer != "" {
			r.Header.Set("Referer", referer)
		}
		if rec := do(h, r); rec.Code != http.StatusForbidden || s.called {
			t.Errorf("Referer %q: %d called=%v", referer, rec.Code, s.called)
		}
	}
	r := page("docs.qits.example.test", "/docs", "live-session")
	r.Method = http.MethodPost
	r.Header.Set("Referer", "https://docs.qits.example.test/docs/page")
	if rec := do(h, r); rec.Code != http.StatusOK || !s.called {
		t.Fatalf("a platform Referer: %d", rec.Code)
	}
}

func TestTheGateTakesTheDomainFromTheEnvironmentAndLogsWhereTold(t *testing.T) {
	idp := newMockIdp(t)
	t.Setenv("QITS_DOMAIN", " Example.Test. ")
	var logged bytes.Buffer
	g := idp.gate()
	g.Domain = ""
	g.Log = slog.New(slog.NewTextHandler(&logged, nil))
	h := g.Middleware(http.NotFoundHandler())
	if g.domain != "example.test" || g.LoginOrigin != "https://idp.qits.example.test" {
		t.Fatalf("domain %q origin %q", g.domain, g.LoginOrigin)
	}
	idp.srv.Close()
	if rec := do(h, page("docs.qits.example.test", "/docs", "live-session")); rec.Code != http.StatusFound {
		t.Fatalf("%d", rec.Code)
	}
	if !strings.Contains(logged.String(), "could not introspect a session") {
		t.Fatalf("log %q", logged.String())
	}
}

func TestTheGateRefusesToStartWithoutADomain(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "")
	defer func() {
		if r := recover(); r == nil || !strings.Contains(r.(string), "domain") {
			t.Fatalf("recovered %v", r)
		}
	}()
	(&SessionGate{Client: &ClientCredentials{ClientID: ownID, ClientSecret: ownSecret}}).Middleware(http.NotFoundHandler())
}

func TestAnUnknownSchemeIsARefusalThatSaysSo(t *testing.T) {
	n := newMockIdp(t).normalizer()
	_, _, err := n.Check(context.Background(), "Digest abc")
	if !IsRefusal(err) || err.Error() != noBearer {
		t.Fatalf("err %v", err)
	}
}

func TestCachedCredentialsAreAskedAgainOnceTheirTimeIsUp(t *testing.T) {
	idp := newMockIdp(t)
	now := time.Now()
	var logged bytes.Buffer
	n := idp.normalizer()
	n.Now = func() time.Time { return now }
	n.Log = slog.New(slog.NewTextHandler(&logged, nil))
	n.BasicTTL, n.TokenTTL = time.Minute, time.Minute
	ctx := context.Background()
	for range 2 {
		if _, _, err := n.Check(ctx, basic(mavenID, mavenPW)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := n.Check(ctx, "Bearer qits_tok_good"); err != nil {
			t.Fatal(err)
		}
	}
	if idp.grants.Load() != 1 || idp.tokenIntrospections.Load() != 1 {
		t.Fatalf("inside the TTL: grants %d introspections %d", idp.grants.Load(), idp.tokenIntrospections.Load())
	}
	now = now.Add(2 * time.Minute)
	if _, _, err := n.Check(ctx, basic(mavenID, mavenPW)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := n.Check(ctx, "Bearer qits_tok_good"); err != nil {
		t.Fatal(err)
	}
	if idp.grants.Load() != 2 || idp.tokenIntrospections.Load() != 2 {
		t.Fatalf("past the TTL: grants %d introspections %d", idp.grants.Load(), idp.tokenIntrospections.Load())
	}
	// A Normalizer whose own client is missing says so in its own log.
	n2 := idp.normalizer()
	n2.Client = nil
	n2.Log = n.Log
	n2.init()
	if !strings.Contains(logged.String(), "no idp client of its own") {
		t.Fatalf("log %q", logged.String())
	}
}

func TestAnIdpThatIssuesNothingUsableIsARefusal(t *testing.T) {
	idp := newMockIdp(t)
	ctx := context.Background()
	for name, body := range map[string]string{"empty": `{}`, "not a JWT": `{"access_token":"x.y.z","accessToken":"x.y.z"}`} {
		n := idp.normalizer()
		n.IdpURL = constIdp(t, http.StatusOK, body).URL
		if _, _, err := n.Check(ctx, basic(mavenID, mavenPW)); !IsRefusal(err) {
			t.Errorf("%s grant: %v", name, err)
		}
		if _, _, err := n.Check(ctx, "Bearer qits_tok_good"); !IsRefusal(err) {
			t.Errorf("%s introspection: %v", name, err)
		}
	}
}

func TestAnIntrospectedTokenWhoseKeysCannotBeFetchedIsNotARefusal(t *testing.T) {
	idp := newMockIdp(t)
	n := idp.normalizer()
	n.IdpURL = idp.issuer()                                 // introspection works
	n.Validator = &Validator{IdpURL: closedURL(t) + "/idp"} // the keys do not
	_, _, err := n.Check(context.Background(), "Bearer qits_tok_good")
	if err == nil || IsRefusal(err) || !errors.Is(err, errIdpUnreachable) {
		t.Fatalf("err %v", err)
	}
}

func TestTheRealmAnswers502WhenTheIdpCannotBeAsked(t *testing.T) {
	idp := newMockIdp(t)
	minted := idp.mint(t, []string{RoleSystem}, time.Hour)
	n := idp.normalizer()
	n.IdpURL = closedURL(t) + "/idp"
	n.Validator = &Validator{IdpURL: closedURL(t) + "/idp"}
	for name, authorization := range map[string]string{
		"a token":       basic("token", "qits_tok_good"),
		"an oauth2 JWT": basic("oauth2", minted),
	} {
		if rec := realmGet(n, authorization); rec.Code != http.StatusBadGateway {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	notAPair := "Basic " + base64.StdEncoding.EncodeToString([]byte("no-colon-here"))
	if rec := realmGet(n, notAPair); rec.Code != http.StatusUnauthorized || !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Basic ") {
		t.Fatalf("not a pair: %d %v", rec.Code, rec.Header())
	}
}

func TestSmallHelpers(t *testing.T) {
	if !expiryOf(nil).IsZero() || !expiryOf(&Claims{}).IsZero() {
		t.Fatal("expiryOf without an expiry")
	}
	if requestScheme(httptest.NewRequest("GET", "http://x/", nil)) != "http" {
		t.Fatal("a plain request is http")
	}
	t.Setenv("QITS_RESOURCE_IDP_URL", "")
	t.Setenv("QITS_DOMAIN", "")
	if got := idpBase(" ", &Validator{}); got != "" {
		t.Fatalf("idpBase with nothing configured: %q", got)
	}
	if c := newIdpCaller(nil, 0); c.window != DefaultIdpRetryWindow || c.client.Timeout != DefaultIdpCallTimeout {
		t.Fatalf("defaults %+v", c)
	}
}

func TestTheIdpCallerRetriesUntilTheContextEnds(t *testing.T) {
	c := newIdpCaller(nil, time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, _, err := c.post(ctx, closedURL(t)+"/token", "Basic x", "text/plain", nil)
	if !errors.Is(err, errIdpUnreachable) || ctx.Err() == nil {
		t.Fatalf("err %v ctx %v", err, ctx.Err())
	}
}

func TestTheIdpCallerSaysWhenTheAddressIsUnusable(t *testing.T) {
	_, _, err := newIdpCaller(nil, time.Millisecond).post(context.Background(), "http://x/%zz", "Basic x", "text/plain", nil)
	if !errors.Is(err, errIdpUnreachable) || !strings.Contains(err.Error(), "not usable") {
		t.Fatalf("err %v", err)
	}
}

func TestAnAnswerCutShortIsNotAnAnswer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 4096)
			_, _ = conn.Read(buf)
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\n{\"acc")
			_ = conn.Close()
		}
	}()
	_, _, err = newIdpCaller(nil, time.Millisecond).post(context.Background(), "http://"+ln.Addr().String()+"/token", "Basic x", "text/plain", nil)
	if !errors.Is(err, errIdpUnreachable) {
		t.Fatalf("err %v", err)
	}
}

func TestPactCallsRefuseWhatTheyCannotUse(t *testing.T) {
	ctx := context.Background()
	noIssuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": ""})
	}))
	defer noIssuer.Close()
	if err := PactDiscover(ctx, noIssuer.Client(), noIssuer.URL); err == nil {
		t.Fatal("a discovery document without an issuer passed")
	}
	empty := constIdp(t, http.StatusOK, `{"token_type":"Bearer"}`)
	if err := PactMint(ctx, empty.Client(), empty.URL+"/token", "id", "secret"); err == nil {
		t.Fatal("a mint without a token passed")
	}
	if err := PactGrant(ctx, empty.Client(), empty.URL, "Bearer x"); err == nil || !strings.Contains(err.Error(), "no HTTP Basic") {
		t.Fatalf("a bearer for a grant: %v", err)
	}
	if err := PactGrant(ctx, empty.Client(), empty.URL, basic("id", "secret")); err == nil || !strings.Contains(err.Error(), "holds nothing usable") {
		t.Fatalf("an empty grant: %v", err)
	}
	if err := PactGrant(ctx, empty.Client(), closedURL(t), basic("id", "secret")); !errors.Is(err, errIdpUnreachable) {
		t.Fatalf("an idp away: %v", err)
	}
}
