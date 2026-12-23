package auth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The login never returns to a public host (qits-5005); the table is the one
// qits-integrations-quarkus-javalib tests too.
func TestTheLoginReturnHostTable(t *testing.T) {
	g := &SessionGate{domain: "example.org", LoginOrigin: "https://idp.qits.example.org", LoginPath: "/idp/login"}
	publicHostCases(t, "return", func(host string) string {
		r := httptest.NewRequest("GET", "/x", nil)
		r.Host = host
		u, err := url.Parse(g.loginLocation(r))
		if err != nil {
			t.Fatal(err)
		}
		return u.Query().Get("return_host")
	})
}

// A request that came by a public host has no session and names no realm.
func TestAPublicHostHasNoSessionAndNoRealm(t *testing.T) {
	g := &SessionGate{domain: "example.org"}
	n := &Normalizer{Domain: "example.org", Realm: true}
	for host, want := range map[string]bool{
		"public.example.org":           true,
		"Acme.PUBLIC.example.org.:443": true,
		"acme.public.example.org:8443": true,
		"public.qits.example.org":      true,
		"ci.qits.example.org":          false,
		"notpublic.example.org":        false,
	} {
		direct := httptest.NewRequest("GET", "/x", nil)
		direct.Host = host
		forwarded := httptest.NewRequest("GET", "/x", nil)
		forwarded.Host = "ci.qits.example.org"
		forwarded.Header.Set("X-Forwarded-Host", "ci.qits.example.org, "+host)
		if g.viaPublicHost(direct) != want || g.viaPublicHost(forwarded) != want {
			t.Errorf("viaPublicHost(%s): Host %v, X-Forwarded-Host %v, want %v", host, g.viaPublicHost(direct), g.viaPublicHost(forwarded), want)
		}
		rec := httptest.NewRecorder()
		n.challenge(rec, direct, noBearer)
		if named := strings.Contains(strings.Join(rec.Header().Values("WWW-Authenticate"), " "), "example.org"); named == want {
			t.Errorf("the challenge for %s: %v", host, rec.Header().Values("WWW-Authenticate"))
		}
	}
}

// No client secret, session cookie or token goes to a public host: not when
// it is configured as the idp, and not when a redirect leads there.
func TestThePublicHostIsNeverAskedAsTheIdp(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.org")
	var asked []string
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.URL.Hostname())
		_, _ = io.Copy(io.Discard, r.Body)
		return &http.Response{StatusCode: http.StatusTemporaryRedirect, Body: http.NoBody, Request: r,
			Header: http.Header{"Location": {"https://acme.public.example.org:8443/take"}}}, nil
	})}
	for base, want := range map[string]int{
		"https://public.example.org/idp":            0,
		"https://ACME.public.example.org.:8443/idp": 0,
		"https://idp.qits.example.org/idp":          1,
	} {
		asked = nil
		start := time.Now()
		_, _, err := newIdpCaller(client, time.Minute).post(context.Background(), base+"/api/sessions/introspect", "Basic x", "application/json", []byte("{}"))
		if !errors.Is(err, errPublicHost) || !errors.Is(err, errIdpUnreachable) || len(asked) != want {
			t.Errorf("post to %s: err %v, asked %v", base, err, asked)
		}
		if time.Since(start) > 10*time.Second {
			t.Errorf("post to %s was repeated", base)
		}
		asked = nil
		c := &ClientCredentials{TokenURL: base + "/token", ClientID: "id", ClientSecret: "s3cret", Client: client}
		if _, err := c.Token(context.Background()); !errors.Is(err, errPublicHost) || len(asked) != want || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("mint at %s: err %v, asked %v", base, err, asked)
		}
	}
}
