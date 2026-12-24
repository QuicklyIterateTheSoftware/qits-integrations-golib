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

// publicHostLabel is the label of the hosts that serve the public internet:
// public.<domain> and every name under it (qits-5005), and qits-public's
// public.qits.<domain> (qits-3523). They may be hostile. The same line is in
// every file that decides whether a host is the platform's (publicHostRule in
// the root test holds them equal).
const publicHostLabel = "public"

// nodesHostLabel is the label of nodes.<domain>, the host of the service that
// manages the nodes (qits-5014). The names under it are the nodes themselves.
const nodesHostLabel = "nodes"

// BearerAllowed reports whether the service's own bearer may be sent to u.
//
// Allowed are https URLs on the default port whose host is qits.<domain> or
// <app>.qits.<domain> with one label (domain is QITS_DOMAIN when empty), exactly
// https://nodes.<domain> (isNodesHost), and the origins listed in allowedHosts.
// A public host (isPublicHost: public.<domain>, public.qits.<domain> and every
// name under them) and a name under nodes.<domain> never get the bearer, not
// even when listed. An allowedHosts entry is an origin,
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
	if isPublicHost(u.Hostname(), domain) || isBelowNodesHost(u.Hostname(), domain) {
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
	if isNodesHost(u, domain) {
		return true
	}
	if p := u.Port(); p != "" && p != "443" {
		return false
	}
	platform := "qits." + domain
	if host == platform {
		return true
	}
	// One label under qits.<domain>, not qits-public's (tenth review).
	app, ok := strings.CutSuffix(host, "."+platform)
	return ok && app != publicHostLabel && bearerLabel(app)
}

// isNodesHost reports whether u is on https://nodes.<domain>, on the default
// port. It compares as written: user info, upper case, a trailing dot or
// another port is no match. domain is lower case, without outer dots.
func isNodesHost(u *url.URL, domain string) bool {
	host := nodesHostLabel + "." + domain
	return domain != "" && u.Scheme == "https" && u.User == nil && (u.Host == host || u.Host == host+":443")
}

// isBelowNodesHost reports whether host (no port) is a name under
// nodes.<domain>: a node, <node>.nodes.<domain>, or what it serves, such as
// public.<node>.nodes.<domain>.
func isBelowNodesHost(host, domain string) bool {
	host = strings.ToLower(strings.TrimRight(host, "."))
	return domain != "" && strings.HasSuffix(host, "."+nodesHostLabel+"."+domain)
}

// isPublicHost reports whether host (no port) serves the public internet:
// public.<domain> (the hosts of approved public endpoints, qits-5005),
// public.qits.<domain> (qits-public, qits-3523), or a name under either. Such
// a host may be hostile. domain is QITS_DOMAIN when empty. The function is the
// same in every file that has it (publichost_test.go in the root).
//
// A name with a byte outside ASCII counts as public: the resolver maps it to
// ASCII first (a fullwidth p, an ideographic full stop), so it may be one of them.
// Write such a name in its xn-- form.
func isPublicHost(host, domain string) bool {
	if domain == "" {
		domain = os.Getenv("QITS_DOMAIN")
	}
	domain = strings.ToLower(strings.Trim(strings.TrimSpace(domain), "."))
	if domain == "" {
		return false
	}
	if strings.ContainsFunc(host, func(r rune) bool { return r >= 0x80 }) {
		return true
	}
	host = strings.ToLower(strings.TrimRight(host, "."))
	for _, public := range []string{publicHostLabel + "." + domain, publicHostLabel + ".qits." + domain} {
		if host == public || strings.HasSuffix(host, "."+public) {
			return true
		}
	}
	return false
}

// bearerLabel: one DNS label, [a-z0-9] with inner '-'.
func bearerLabel(s string) bool {
	if s == "" || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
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
