package telemetry

// This file is the same in httpx, telemetry, trust, tlscert and toggles (only the package line
// differs), as bearerhost.go is.

import (
	"net/http"
	"net/url"
	"os"
	"strings"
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

// TestNoBearerToAPublicHost: listed as allowed or not (qits-5005).
func TestNoBearerToAPublicHost(t *testing.T) {
	publicHostCases(t, "bearer", func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		listed := []string{u.Scheme + "://" + u.Host, u.Host}
		if BearerAllowed(u, "example.org", listed) {
			return "sent"
		}
		if BearerAllowed(u, "example.org", nil) {
			t.Errorf("%s gets the bearer only when it is not listed", raw)
		}
		return "refused"
	})
}

// TestARedirectToAPublicHostLosesTheBearer: also when the client's own rule
// would keep it, for a host below the first one, and on the hop after that.
func TestARedirectToAPublicHostLosesTheBearer(t *testing.T) {
	listed := []string{"https://example.org", "https://public.example.org", "https://a.public.example.org"}
	c := &http.Client{CheckRedirect: keepBearerOnRedirect("example.org", listed)}
	seen := map[string]string{}
	c.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		seen[r.URL.String()] = r.Header.Get("Authorization")
		next := map[string]string{
			"https://example.org/":         "https://public.example.org/1",
			"https://public.example.org/1": "https://public.example.org/2",
			"https://public.example.org/2": "https://a.public.example.org/",
		}[r.URL.String()]
		res := &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: http.NoBody, Request: r}
		if next != "" {
			res.StatusCode = http.StatusTemporaryRedirect
			res.Header.Set("Location", next)
		}
		return res, nil
	})
	req, err := http.NewRequest(http.MethodGet, "https://example.org/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer t")
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if len(seen) != 4 || seen["https://example.org/"] != "Bearer t" {
		t.Fatalf("requests: %v", seen)
	}
	delete(seen, "https://example.org/")
	for u, sent := range seen {
		if sent != "" {
			t.Errorf("%s got the bearer", u)
		}
	}
}

// TestBearerToTheNodesHost: exactly https://nodes.<domain> gets the bearer, and
// no name below it does, listed or not (qits-5014).
func TestBearerToTheNodesHost(t *testing.T) {
	below := []string{
		"https://web1.nodes.example.org/x",
		"https://WEB1.Nodes.example.org./x",
		"https://web1.nodes.example.org:8443/x",
		"http://web1.nodes.example.org/x",
		"https://public.web1.nodes.example.org/x",
		"https://acme.public.web1.nodes.example.org/x",
		"https://public.nodes.example.org/x",
		"https://nodes.nodes.example.org/x",
	}
	cases := map[string]bool{
		"https://nodes.example.org":                    true,
		"https://nodes.example.org/nodes/api/nodes?a=": true,
		"https://nodes.example.org:443/x":              true,
		"http://nodes.example.org/x":                   false,
		"http://nodes.example.org:443/x":               false,
		"https://nodes.example.org:8443/x":             false,
		"https://nodes.example.org:0443/x":             false,
		"https://nodes.example.org:/x":                 false,
		"https://nodes.example.org./x":                 false,
		"https://nodes.example.org.:443/x":             false,
		"https://NODES.example.org/x":                  false,
		"https://nodes.Example.org/x":                  false,
		"https://user:pw@nodes.example.org/x":          false,
		"https://@nodes.example.org/x":                 false,
		"https://nodes.example.org@evil.test/x":        false,
		"https://nodes.example.org.evil/x":             false,
		"https://nodes.example.organic/x":              false,
		"https://xnodes.example.org/x":                 false,
		"https://x-nodes.example.org/x":                false,
		"https://nodes-x.example.org/x":                false,
		"https://node.example.org/x":                   false,
		"https://nodes.example.com/x":                  false,
		"https://nodes/x":                              false,
		"https://ｎodes.example.org/x":                  false,
		"https://nodes。example.org/x":                  false,
		"https://example.org/x":                        false,
		"https://nodes.public.example.org/x":           false,
		"https://nodes.public.qits.example.org/x":      false,
		"https://web1.nodes.qits.example.org/x":        false,
		"https://nodes.qits.example.org/x":             true, // an application's host, as any other
	}
	for _, raw := range below {
		cases[raw] = false
	}
	for raw, want := range cases {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := BearerAllowed(u, ".Example.org.", nil); got != want {
			t.Errorf("BearerAllowed(%s) = %v, want %v", raw, got, want)
		}
	}
	for _, raw := range below {
		u, _ := url.Parse(raw)
		if BearerAllowed(u, "example.org", []string{u.Scheme + "://" + u.Host, u.Host}) {
			t.Errorf("%s gets the bearer when it is listed", raw)
		}
	}
	t.Setenv("QITS_DOMAIN", "")
	for _, raw := range []string{"https://nodes./x", "https://nodes/x", "https://nodes.example.org/x"} {
		u, _ := url.Parse(raw)
		if BearerAllowed(u, "", nil) {
			t.Errorf("%s gets the bearer without a domain", raw)
		}
	}
}

// TestARedirectFromTheNodesHostLosesTheBearer: to a name below it, on the hop
// after that, and to a look-alike. One on nodes.<domain> itself keeps it.
func TestARedirectFromTheNodesHostLosesTheBearer(t *testing.T) {
	next := map[string]string{
		"https://nodes.example.org/":              "https://nodes.example.org/1",
		"https://nodes.example.org/1":             "https://web1.nodes.example.org/2",
		"https://web1.nodes.example.org/2":        "https://web1.nodes.example.org/3",
		"https://web1.nodes.example.org/3":        "https://public.web1.nodes.example.org/4",
		"https://public.web1.nodes.example.org/4": "https://nodes.example.org.evil/5",
		"https://ci.qits.example.org/":            "https://nodes.example.org/from-ci",
	}
	seen := map[string]string{}
	c := &http.Client{CheckRedirect: keepBearerOnRedirect("example.org", nil)}
	c.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		seen[r.URL.String()] = r.Header.Get("Authorization")
		res := &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: http.NoBody, Request: r}
		if to := next[r.URL.String()]; to != "" {
			res.StatusCode = http.StatusTemporaryRedirect
			res.Header.Set("Location", to)
		}
		return res, nil
	})
	for _, start := range []string{"https://nodes.example.org/", "https://ci.qits.example.org/"} {
		req, err := http.NewRequest(http.MethodGet, start, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer t")
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
	}
	want := map[string]string{
		"https://nodes.example.org/":              "Bearer t",
		"https://nodes.example.org/1":             "Bearer t",
		"https://web1.nodes.example.org/2":        "",
		"https://web1.nodes.example.org/3":        "",
		"https://public.web1.nodes.example.org/4": "",
		"https://nodes.example.org.evil/5":        "",
		"https://ci.qits.example.org/":            "Bearer t",
		"https://nodes.example.org/from-ci":       "",
	}
	for u, sent := range want {
		if got, ok := seen[u]; !ok || got != sent {
			t.Errorf("%s: Authorization %q (requested %v), want %q", u, got, ok, sent)
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// publicHostCases runs check on every line of kind in the table that
// qits-integrations-quarkus-javalib tests too (testdata/public-hosts.tsv).
func publicHostCases(t *testing.T, kind string, check func(input string) string) {
	t.Helper()
	raw, err := os.ReadFile("../testdata/public-hosts.tsv")
	if err != nil {
		t.Fatal(err)
	}
	ran := 0
	for line := range strings.Lines(string(raw)) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		cells := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
		if len(cells) != 3 {
			t.Fatalf("%q does not have three cells", line)
		}
		if cells[0] != kind {
			continue
		}
		ran++
		if got := check(cells[1]); got != cells[2] {
			t.Errorf("%s %q: %s, want %s", kind, cells[1], got, cells[2])
		}
	}
	if ran == 0 {
		t.Fatalf("no line of kind %s", kind)
	}
}

func TestPublicHostTable(t *testing.T) {
	publicHostCases(t, "host", func(host string) string {
		if isPublicHost(host, "example.org") {
			return "public"
		}
		return "other"
	})
	t.Setenv("QITS_DOMAIN", " Example.org. ")
	if !isPublicHost("acme.public.example.org", "") {
		t.Error("QITS_DOMAIN is not used when the domain is empty")
	}
}
