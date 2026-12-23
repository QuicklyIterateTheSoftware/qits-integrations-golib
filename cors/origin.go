package cors

// This file is the same in auth and cors (only the package line differs):
// the packages of this module never import each other. origin_test.go in the
// root holds the copies equal.

import (
	"os"
	"strconv"
	"strings"
)

// publicHostLabel is the label of the hosts that serve the public internet:
// public.<domain> and every name under it (qits-5005), and qits-public's
// public.qits.<domain> (qits-3523). They may be hostile. The same line is in
// every file that decides whether a host is the platform's (publicHostRule in
// the root test holds them equal).
const publicHostLabel = "public"

// admitsOrigin reports whether origin is a private page of the platform, one
// that may call with the session cookie: https, no port, and a host that is
// the platform's door (qits.domain) or one application of it
// (<app>.qits.domain, one label). A public host (isPublicHost) is never
// admitted, nor the apex or node.domain (both resolve to the public address),
// a deeper name, another project's host or "null". domain is QITS_DOMAIN when empty.
func admitsOrigin(origin, domain string) bool {
	if domain == "" {
		domain = os.Getenv("QITS_DOMAIN")
	}
	domain = strings.ToLower(strings.Trim(strings.TrimSpace(domain), "."))
	if origin == "" || domain == "" {
		return false
	}
	// Read by hand, not through url.Parse, which accepts an empty port
	// ("host:") and an empty query or fragment ("host?", "host#"): an Origin
	// is "https://" and a bare host, nothing else (tenth review).
	const scheme = "https://"
	if len(origin) <= len(scheme) || !strings.EqualFold(origin[:len(scheme)], scheme) {
		return false
	}
	host := origin[len(scheme):]
	if strings.ContainsAny(host, ":/?#@[]\\%") || isPublicHost(host, domain) {
		return false
	}
	return privateHost(strings.ToLower(host), domain)
}

// privateHost reports whether host is qits.domain or <app>.qits.domain with
// one label that is not qits-public's: a private application host.
func privateHost(host, domain string) bool {
	door := "qits." + domain
	if host == door {
		return true
	}
	app, ok := strings.CutSuffix(host, "."+door)
	return ok && app != publicHostLabel && hostLabel(app)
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

// hostLabel: one DNS label, [a-z0-9] with inner '-'.
func hostLabel(s string) bool {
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

// isLoopback reports whether origin is a page served from this machine's
// loopback: exactly http://localhost or http://127.0.0.1, with or without a
// port, and nothing else (owner ruling, epic qits-112: an SPA under ng serve).
func isLoopback(origin string) bool {
	var rest string
	switch {
	case strings.HasPrefix(origin, "http://localhost"):
		rest = origin[len("http://localhost"):]
	case strings.HasPrefix(origin, "http://127.0.0.1"):
		rest = origin[len("http://127.0.0.1"):]
	default:
		return false
	}
	if rest == "" {
		return true
	}
	if rest[0] != ':' || len(rest) < 2 || len(rest) > 6 {
		return false
	}
	for _, c := range rest[1:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	port, _ := strconv.Atoi(rest[1:])
	return port <= 65535
}
