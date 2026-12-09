package httpx

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestBearerAllowed(t *testing.T) {
	allowed := []string{"http://dev-qits-idp:8080", "certificates.internal"}
	cases := map[string]bool{
		"https://git.qits.example.org/x":        true,
		"https://GIT.QITS.example.org:443/x":    true,
		"https://qits.example.org/":             true,
		"https://a.b.qits.example.org/":         false, // one label only (tenth review)
		"https://qits.example.org.evil.com/":    false,
		"https://git.qits.example.org.evil.com": false,
		"https://evilqits.example.org/":         false,
		"https://example.org/":                  false,
		"https://other.example.com/":            false,
		"http://git.qits.example.org/":          false,
		"https://git.qits.example.org:8443/":    false,
		"http://dev-qits-idp:8080/idp/token":    true,
		"http://dev-qits-idp:8081/idp/token":    false,
		"https://dev-qits-idp:8080/":            false,
		"https://certificates.internal/x":       true,
		"http://certificates.internal/x":        false,
	}
	for raw, want := range cases {
		u, _ := url.Parse(raw)
		if got := BearerAllowed(u, "example.org", allowed); got != want {
			t.Errorf("BearerAllowed(%s) = %v, want %v", raw, got, want)
		}
	}
	t.Setenv("QITS_DOMAIN", "")
	u, _ := url.Parse("https://git.qits.example.org/")
	if BearerAllowed(u, "", nil) {
		t.Error("without a domain nothing but the allow list may get the bearer")
	}
}

// recorder answers every request itself and remembers what it was sent.
type recorder struct {
	seen     map[string]string // URL -> Authorization
	redirect map[string]string // URL -> Location
}

func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if r.seen == nil {
		r.seen = map[string]string{}
	}
	r.seen[req.URL.String()] = req.Header.Get("Authorization")
	res := &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: req}
	if loc, ok := r.redirect[req.URL.String()]; ok {
		res.StatusCode = http.StatusFound
		res.Header.Set("Location", loc)
	}
	return res, nil
}

func TestBearerGoesOnlyToPlatformHosts(t *testing.T) {
	rec := &recorder{}
	tokens := &fakeTokens{}
	client := &http.Client{Transport: &Transport{Base: rec, Tokens: tokens, Domain: "example.org"}}
	urls := map[string]bool{
		"https://git.qits.example.org/a":     true,
		"https://other.example.com/a":        false,
		"https://qits.example.org.evil.com/": false,
		"https://evilqits.example.org/":      false,
		"http://git.qits.example.org/a":      false,
	}
	for u := range urls {
		res, err := client.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
	}
	for u, want := range urls {
		if got := rec.seen[u] != ""; got != want {
			t.Errorf("%s: bearer sent = %v (%q)", u, got, rec.seen[u])
		}
	}
	if tokens.n.Load() != 1 {
		t.Errorf("a token was fetched for a host that may not get it: %d fetches", tokens.n.Load())
	}
}

func TestRedirectToAnotherHostCarriesNoBearer(t *testing.T) {
	rec := &recorder{redirect: map[string]string{
		"https://git.qits.example.org/a":        "https://evil.example.com/steal",
		"https://ci.qits.example.org/a":         "https://git.qits.example.org/b", // another platform host
		"https://projects.qits.example.org/own": "https://sub.projects.qits.example.org/x",
	}}
	tr := &Transport{Base: rec, Tokens: &fakeTokens{}, Domain: "example.org"}
	client := &http.Client{Transport: tr, CheckRedirect: keepBearerOnRedirect(tr.Domain, nil)}

	for _, u := range []string{"https://git.qits.example.org/a", "https://ci.qits.example.org/a"} {
		res, err := client.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
	}
	if rec.seen["https://git.qits.example.org/a"] == "" {
		t.Fatal("the platform host got no bearer")
	}
	if a := rec.seen["https://evil.example.com/steal"]; a != "" {
		t.Fatalf("the outside host got %q", a)
	}
	if a := rec.seen["https://git.qits.example.org/b"]; a != "" {
		t.Fatalf("a cross-host redirect carried %q", a)
	}

	// A header the caller set is removed on a cross-host redirect too, even
	// to a subdomain, which Go's client would otherwise keep it for.
	req, _ := http.NewRequest(http.MethodGet, "https://projects.qits.example.org/own", nil)
	req.Header.Set("Authorization", "Bearer callers-own")
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if a := rec.seen["https://sub.projects.qits.example.org/x"]; a != "" {
		t.Fatalf("the caller's header followed the redirect: %q", a)
	}
}

func TestNewClientStripsOnRedirect(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.org")
	c := NewClient(&fakeTokens{})
	if c.CheckRedirect == nil {
		t.Fatal("NewClient sets no CheckRedirect")
	}
	prev, _ := http.NewRequest(http.MethodGet, "https://git.qits.example.org/", nil)
	next, _ := http.NewRequest(http.MethodGet, "https://evil.example.com/", nil)
	next.Header.Set("Authorization", "Bearer x")
	if err := c.CheckRedirect(next, []*http.Request{prev}); err != nil || next.Header.Get("Authorization") != "" {
		t.Fatalf("err %v, header %q", err, next.Header.Get("Authorization"))
	}
}
