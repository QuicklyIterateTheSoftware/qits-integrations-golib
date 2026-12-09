package telemetry

// This file is the same in httpx, telemetry, trust, tlscert and toggles (only the package line
// differs), as bearerhost.go is.

import (
	"net/http"
	"net/url"
	"testing"
)

func TestBearerRuleEdges(t *testing.T) {
	if BearerAllowed(nil, "example.org", nil) {
		t.Error("a nil URL got the bearer")
	}
	if BearerAllowed(&url.URL{Path: "/only/a/path"}, "example.org", nil) {
		t.Error("a URL without a host got the bearer")
	}
	allowed := []string{"http://dev-qits-idp:80", "://broken", " https://ok.internal:443 ", "bare.internal", "public.qits.example.org"}
	cases := map[string]bool{
		"http://dev-qits-idp/x":              true, // :80 is the default port of http
		"http://dev-qits-idp:80/x":           true,
		"https://ok.internal/x":              true,
		"https://ok.internal.:443/x":         true,
		"https://broken/x":                   false,
		"https://git.qits.example.org":       true,
		"https://git.qits.example.org:8443/": false,
		"https://bare.internal/x":            true,
		"http://bare.internal/x":             false,
		// qits-3523: qits-public's host may be hostile, listed or not.
		"https://public.qits.example.org/x":   false,
		"https://PUBLIC.qits.example.org./x":  false,
		"https://a.public.qits.example.org/x": false,
		"https://ci.qits.example.org/x":       true,
		"https://a.b.qits.example.org/x":      false, // tenth review: one label only
		"https://ci.dev.qits.example.org/x":   false,
		"https://-ci.qits.example.org/x":      false,
		"https://ci_x.qits.example.org/x":     false,
	}
	for raw, want := range cases {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := BearerAllowed(u, ".Example.org.", allowed); got != want {
			t.Errorf("BearerAllowed(%s) = %v, want %v", raw, got, want)
		}
	}
	t.Setenv("QITS_DOMAIN", "example.org")
	u, _ := url.Parse("https://git.qits.example.org/")
	if !BearerAllowed(u, "", nil) {
		t.Error("QITS_DOMAIN is not used when the domain is empty")
	}
}

func TestRedirectRule(t *testing.T) {
	check := keepBearerOnRedirect("example.org", nil)
	req := func(raw string) *http.Request {
		r, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer t")
		return r
	}

	same := req("https://git.qits.example.org:443/b")
	if err := check(same, []*http.Request{req("https://git.qits.example.org/a")}); err != nil || same.Header.Get("Authorization") == "" {
		t.Fatalf("same origin: err %v, header %q", err, same.Header.Get("Authorization"))
	}
	down := req("http://git.qits.example.org/b")
	if err := check(down, []*http.Request{req("https://git.qits.example.org/a")}); err != nil || down.Header.Get("Authorization") != "" {
		t.Fatalf("https to http kept the bearer: err %v", err)
	}
	via := make([]*http.Request, 10)
	for i := range via {
		via[i] = req("https://git.qits.example.org/a")
	}
	if err := check(req("https://git.qits.example.org/b"), via); err == nil {
		t.Fatal("an eleventh redirect was followed")
	}
}
