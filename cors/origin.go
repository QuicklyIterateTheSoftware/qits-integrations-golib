package cors

// This file is the same in auth and cors (only the package line differs):
// the packages of this module never import each other. origin_test.go in the
// root holds the copies equal.

import (
	"net/url"
	"os"
	"strconv"
	"strings"
)

// admitsOrigin reports whether origin is a page of the platform itself: https,
// no port, and a host that is domain or ends in .domain, at any depth.
// domain is QITS_DOMAIN when empty. The edge used the same anchor for CORS,
// the WebSocket bearer and the login return (EdgeSessions.admitsOrigin).
func admitsOrigin(origin, domain string) bool {
	if domain == "" {
		domain = os.Getenv("QITS_DOMAIN")
	}
	domain = strings.ToLower(strings.Trim(strings.TrimSpace(domain), "."))
	if origin == "" || domain == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil || u.Opaque != "" ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Port() != "" || u.Host == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == domain {
		return true
	}
	return strings.HasSuffix(host, "."+domain) && len(host) > len(domain)+1 && !strings.HasPrefix(host, ".")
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
