package telemetry

// This file is the same in httpx, telemetry, trust, tlscert and toggles (only the package line
// differs): the packages of this module never import each other, so the
// domain stays in go.mod alone. bearerhost_test.go in the root holds the
// copies equal.

import (
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// publicHostLabel is qits-public's label: it serves the public internet at
// public.qits.<domain>, and it may be hostile (qits-3523). The same line is in
// every file that decides whether a host is the platform's (publicHostRule in
// the root test holds them equal).
const publicHostLabel = "public"

// BearerAllowed reports whether the service's own bearer may be sent to u.
//
// Allowed are https URLs on the default port whose host is qits.<domain> or
// ends in .qits.<domain> (domain is QITS_DOMAIN when empty), and the origins
// listed in allowedHosts. qits-public's host, public.qits.<domain>, and every
// name under it never get the bearer, not even when listed. An allowedHosts entry is an origin,
// "scheme://host[:port]", or a bare host, which means https on the default
// port; it matches exactly. Everything else gets no bearer: another host, a
// look-alike such as qits.<domain>.evil.com, plain http, another port.
func BearerAllowed(u *url.URL, domain string, allowedHosts []string) bool {
	if u == nil || u.Host == "" {
		return false
	}
	if domain == "" {
		domain = os.Getenv("QITS_DOMAIN")
	}
	domain = strings.ToLower(strings.Trim(strings.TrimSpace(domain), "."))
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	public := publicHostLabel + ".qits." + domain
	if domain != "" && (host == public || strings.HasSuffix(host, "."+public)) {
		return false
	}
	origin := normaliseOrigin(u.Scheme, u.Host)
	for _, a := range allowedHosts {
		a = strings.TrimSpace(a)
		if !strings.Contains(a, "://") {
			a = "https://" + a
		}
		if p, err := url.Parse(a); err == nil && p.Host != "" && normaliseOrigin(p.Scheme, p.Host) == origin {
			return true
		}
	}
	if domain == "" || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	if p := u.Port(); p != "" && p != "443" {
		return false
	}
	platform := "qits." + domain
	return host == platform || strings.HasSuffix(host, "."+platform)
}

func normaliseOrigin(scheme, host string) string {
	scheme = strings.ToLower(scheme)
	host = strings.ToLower(host)
	switch {
	case scheme == "https" && strings.HasSuffix(host, ":443"):
		host = strings.TrimSuffix(host, ":443")
	case scheme == "http" && strings.HasSuffix(host, ":80"):
		host = strings.TrimSuffix(host, ":80")
	}
	return scheme + "://" + strings.TrimSuffix(host, ".")
}

// keepBearerOnRedirect is an http.Client CheckRedirect: it removes
// Authorization when a redirect changes the scheme or host, or leads where
// the bearer is not allowed. Go's client would otherwise keep the header on
// a redirect to the same host or a subdomain of it.
func keepBearerOnRedirect(domain string, allowedHosts []string) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		prev := via[len(via)-1].URL
		if normaliseOrigin(prev.Scheme, prev.Host) != normaliseOrigin(req.URL.Scheme, req.URL.Host) ||
			!BearerAllowed(req.URL, domain, allowedHosts) {
			req.Header.Del("Authorization")
		}
		return nil
	}
}
