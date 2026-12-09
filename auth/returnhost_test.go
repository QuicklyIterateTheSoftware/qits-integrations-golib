package auth

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// Ninth review: a login returns only to a private application host,
// qits.<domain> or <app>.qits.<domain>; every other Host returns to the door.
func TestALoginReturnsOnlyToAPrivateApplicationHost(t *testing.T) {
	g := &SessionGate{domain: "example.test", LoginOrigin: "https://idp.qits.example.test", LoginPath: "/idp/login"}
	for host, want := range map[string]string{
		"qits.example.test":              "qits.example.test",
		"ci.qits.example.test":           "ci.qits.example.test",
		"CI.Qits.example.test":           "ci.qits.example.test",
		"example.test":                   "qits.example.test",
		"node.example.test":              "qits.example.test",
		"x.node.example.test":            "qits.example.test",
		"public.qits.example.test":       "qits.example.test",
		"projects.dev.qits.example.test": "qits.example.test",
		"ci.acme.example.test":           "qits.example.test",
		"qits.example.test.evil.tld":     "qits.example.test",
		"ci.qits.example.test:8443":      "qits.example.test",
		"qits.example.test:443":          "qits.example.test",
		"ci.qits.example.test.":          "qits.example.test",
	} {
		r := httptest.NewRequest("GET", "/x", nil)
		r.Host = host
		got := g.loginLocation(r)
		if !strings.Contains(got, "?return_host="+want+"&") {
			t.Errorf("Host %q: %s, want return_host=%s", host, got, want)
		}
	}
}
