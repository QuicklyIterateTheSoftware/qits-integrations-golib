package auth

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Defaults of the SessionGate.
const (
	DefaultSessionCookie = "qits-session"
	// DeviceCookie is idp's remembered-browser credential (idp's
	// DeviceCookie.NAME); no service reads it, and none may pass it on.
	DeviceCookie = "qits-device"
	// HostDeviceCookie is the same credential on a public installation since
	// qits-3523 (idp's DeviceCookie.NAME): host-only on idp's host.
	HostDeviceCookie         = "__Host-qits-device"
	DefaultLoginPath         = "/idp/login"
	DefaultSessionTTL        = 30 * time.Second
	DefaultSessionStaleGrace = 60 * time.Second
)

// Session is the browser session a SessionGate admitted. It is a gate only:
// the service still decides on a bearer for anything that needs roles.
type Session struct {
	UserID, Username string
	Roles            []string
	ExpiresAt        time.Time
}

type sessionKey struct{}

// SessionFrom returns the session a SessionGate admitted, or nil.
func SessionFrom(ctx context.Context) *Session {
	s, _ := ctx.Value(sessionKey{}).(*Session)
	return s
}

// SessionGate is the platform edge's browser gate (EdgeSessions), done by
// the service for the routes that serve pages (qits-3260). It reads the
// opaque qits-session cookie, which idp sets for the whole domain, and asks
// <idp>/api/sessions/introspect about it with this service's own idp client.
//
//   - A request that carries a Bearer or Basic credential, or offers the
//     WebSocket bearer, passes on untouched: the Normalizer judges it.
//   - A live session passes, with SessionFrom(ctx) set and no identity
//     header written. idp's answer is cached for CacheTTL; while idp cannot
//     be reached a cached session answers for StaleGrace more; an idp that
//     answers with an error vouches for nobody.
//   - Without one, a navigation gets 302 to
//     <LoginOrigin><LoginPath>?return_host=…&return_path=…; anything else
//     gets 401 with a Bearer challenge and {"error","login"}.
//
// A WebSocket upgrade, or a request with a method other than GET, HEAD and
// OPTIONS, that relies on the cookie gets 403 unless its Origin (without one,
// on a navigation, its Referer) is a private platform page (admitsOrigin); a loopback page
// never counts for the cookie.
//
// The return host is the request's host when it is a private application
// host (qits.<domain> or <app>.qits.<domain>, no port), else qits.<domain>. The return path is a same-origin
// path only. Put it in front of the Normalizer.
type SessionGate struct {
	// Client is this service's own idp client. Required.
	Client *ClientCredentials
	// IdpURL defaults to IdpURL().
	IdpURL string
	// Domain defaults to QITS_DOMAIN. Required.
	Domain string
	// Paths are the gated path prefixes; empty gates every path it wraps.
	Paths []string
	// CookieName defaults to qits-session, LoginPath to /idp/login,
	// LoginOrigin to https://idp.qits.<domain>.
	CookieName, LoginPath, LoginOrigin string
	// CacheTTL, StaleGrace and CacheSize default to DefaultSessionTTL,
	// DefaultSessionStaleGrace and DefaultCacheSize.
	CacheTTL, StaleGrace time.Duration
	CacheSize            int
	// HTTPClient makes the idp calls; a 5 s timeout when nil.
	HTTPClient *http.Client
	// RetryWindow defaults to DefaultIdpRetryWindow.
	RetryWindow time.Duration
	// Now is the clock; time.Now when nil.
	Now func() time.Time
	// Log defaults to slog.Default().
	Log *slog.Logger

	once     sync.Once
	domain   string
	sessions *lru[cachedSession]
	idp      idpCaller
}

type cachedSession struct {
	session    *Session
	freshUntil time.Time
}

func (g *SessionGate) setUp() {
	if basicOf(g.Client) == "" {
		panic("auth: a SessionGate needs this service's idp client (QITS_RESOURCE_IDP_CLIENT_ID and _SECRET) to introspect sessions")
	}
	g.domain = g.Domain
	if g.domain == "" {
		g.domain = os.Getenv("QITS_DOMAIN")
	}
	g.domain = strings.ToLower(strings.Trim(strings.TrimSpace(g.domain), "."))
	if g.domain == "" {
		panic("auth: a SessionGate needs the domain (QITS_DOMAIN)")
	}
	if g.CookieName == "" {
		g.CookieName = DefaultSessionCookie
	}
	if g.LoginPath == "" {
		g.LoginPath = DefaultLoginPath
	}
	if g.LoginOrigin == "" {
		g.LoginOrigin = "https://idp.qits." + g.domain
	}
	if g.CacheTTL <= 0 {
		g.CacheTTL = DefaultSessionTTL
	}
	if g.StaleGrace <= 0 {
		g.StaleGrace = DefaultSessionStaleGrace
	}
	g.sessions = newLRU[cachedSession](g.CacheSize)
	g.idp = newIdpCaller(g.HTTPClient, g.RetryWindow)
}

func (g *SessionGate) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

func (g *SessionGate) log() *slog.Logger {
	if g.Log != nil {
		return g.Log
	}
	return slog.Default()
}

// Middleware gates the paths as described on SessionGate. Wiring it without
// the service's idp client or the domain panics: the gate must not start
// open.
func (g *SessionGate) Middleware(next http.Handler) http.Handler {
	g.once.Do(g.setUp)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.gated(r.URL.Path) || carriesCredential(r.Header.Get("Authorization")) ||
			(isUpgrade(r) && offersBearer(r.Header)) {
			next.ServeHTTP(w, r)
			return
		}
		// A request that came through qits-public has no session, whatever it
		// carries (eleventh review): the public host reads public traffic in
		// plain text and may forward a cookie it saw. publicclaim sets Host and
		// X-Forwarded-Host to the public host, so the gate needs no list of
		// cookie names from the service.
		if g.viaPublicHost(r) {
			g.refuse(w, r)
			return
		}
		if cookie := cookieValue(r, g.CookieName); cookie != "" {
			if needsOrigin(r) && !g.sameSite(r) {
				// A cookie goes with every request the browser makes, also one
				// another site starts: a write or a socket on the cookie alone
				// must come from a page of the platform.
				http.Error(w, "this request must come from a page under the platform domain", http.StatusForbidden)
				return
			}
			if s := g.introspect(r.Context(), cookie); s != nil {
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, s)))
				return
			}
		}
		g.refuse(w, r)
	})
}

// viaPublicHost reports whether Host or X-Forwarded-Host names qits-public's
// host (any case, any port).
func (g *SessionGate) viaPublicHost(r *http.Request) bool {
	for _, authority := range append([]string{r.Host}, r.Header.Values("X-Forwarded-Host")...) {
		for _, a := range strings.Split(authority, ",") {
			host := strings.TrimSpace(a)
			if h, _, err := net.SplitHostPort(host); err == nil {
				host = h
			}
			if host != "" && isPublicHost(host, g.domain) {
				return true
			}
		}
	}
	return false
}

func (g *SessionGate) gated(path string) bool {
	if len(g.Paths) == 0 {
		return true
	}
	for _, p := range g.Paths {
		p = strings.TrimRight(p, "/")
		if p == "" || path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

// introspect returns the live session cookie stands for, or nil.
func (g *SessionGate) introspect(ctx context.Context, cookie string) *Session {
	key := fingerprint(cookie)
	now := g.now()
	known, cached := g.sessions.get(key)
	if cached && now.Before(known.freshUntil) && now.Before(known.session.ExpiresAt) {
		return known.session
	}
	s, err := sessionIntrospectCall(ctx, g.idp, idpBase(g.IdpURL, nil), basicOf(g.Client), cookie)
	var fault *idpFault
	if err != nil && (!errors.Is(err, errIdpUnreachable) || errors.As(err, &fault)) {
		// idp answered, and not that the session lives: a refusal (logout,
		// revocation, expiry), or an error, which vouches for nobody. The
		// belief goes now.
		g.sessions.remove(key)
		if !IsRefusal(err) {
			g.log().Log(ctx, failureLevel(ctx, err, slog.LevelError), "could not introspect a session", "error", err)
		}
		return nil
	}
	if err != nil {
		// Not an answer: idp is away, as a redeploy looks.
		moment := g.now()
		if cached && moment.Before(known.freshUntil.Add(g.StaleGrace)) && moment.Before(known.session.ExpiresAt) {
			g.log().Log(ctx, failureLevel(ctx, err, slog.LevelWarn), "the idp is unreachable; a cached session answers for a while longer", "error", err)
			return known.session
		}
		g.log().Log(ctx, failureLevel(ctx, err, slog.LevelError), "could not introspect a session", "error", err)
		return nil
	}
	g.sessions.put(key, cachedSession{s, g.now().Add(g.CacheTTL)})
	return s
}

func readSession(body []byte) *Session {
	var got struct {
		UserID    string   `json:"userId"`
		Username  string   `json:"username"`
		Roles     []string `json:"roles"`
		ExpiresAt string   `json:"expiresAt"`
	}
	if json.Unmarshal(body, &got) != nil || !headerSafe(got.UserID) || !headerSafe(got.Username) {
		return nil
	}
	s := &Session{UserID: got.UserID, Username: got.Username, ExpiresAt: time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)}
	for _, role := range got.Roles {
		if role = strings.TrimSpace(role); role != "" && headerSafe(role) && !strings.Contains(role, ",") {
			s.Roles = append(s.Roles, role)
		}
	}
	if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(got.ExpiresAt)); err == nil {
		s.ExpiresAt = t
	}
	return s
}

func headerSafe(v string) bool {
	if strings.TrimSpace(v) == "" {
		return false
	}
	for _, c := range v {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// cookieValue is the one reader of the session cookie (tenth review). It
// reads the raw Cookie lines itself, never through r.Cookie. When the name
// appears more than once, in any spelling a lenient reader would also take
// for it (after a ',', after whitespace, in another case, in a second Cookie
// line), the request carries no session: a sibling host under the domain can
// plant a second cookie with a longer Path, which browsers send first. A
// single clean pair "name=value" (value optionally quoted, cookie-octets
// only) is the session; anything else is none.
func cookieValue(r *http.Request, name string) string {
	return sessionCookie(r.Header.Values("Cookie"), name)
}

func sessionCookie(lines []string, name string) string {
	if name == "" {
		return ""
	}
	lower := strings.ToLower(name)
	seen, value := 0, ""
	for _, line := range lines {
		l := strings.ToLower(line)
		for i := 0; ; {
			j := strings.Index(l[i:], lower)
			if j < 0 {
				break
			}
			at := i + j
			i = at + len(lower)
			if at > 0 && !strings.ContainsRune(" \t;,\"", rune(l[at-1])) {
				continue
			}
			rest := strings.TrimLeft(l[i:], " \t")
			if !strings.HasPrefix(rest, "=") {
				continue
			}
			seen++
		}
		for _, pair := range strings.Split(line, ";") {
			pair = strings.TrimPrefix(pair, " ")
			if v, ok := strings.CutPrefix(pair, name+"="); ok {
				value = v
			}
		}
	}
	if seen != 1 {
		return ""
	}
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		value = value[1 : len(value)-1]
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c <= 0x20 || c >= 0x7f || c == '"' || c == ',' || c == ';' || c == '\\' {
			return ""
		}
	}
	return value
}

// needsOrigin: a WebSocket upgrade, or a method that is not safe.
func needsOrigin(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return isUpgrade(r)
	}
	return true
}

// sameSite reports whether the request's Origin passes the CORS rule with
// credentials (a private platform page; never a loopback page). Without an Origin,
// a navigation is judged by the origin of its Referer.
func (g *SessionGate) sameSite(r *http.Request) bool {
	if origin := r.Header.Get("Origin"); origin != "" {
		return admitsOrigin(origin, g.domain)
	}
	if !isNavigation(r) {
		return false
	}
	ref, err := url.Parse(r.Header.Get("Referer"))
	if err != nil || ref.Scheme == "" || ref.Host == "" {
		return false
	}
	return admitsOrigin(ref.Scheme+"://"+ref.Host, g.domain)
}

// refuse sends a navigation to the login page, and answers anything else 401.
func (g *SessionGate) refuse(w http.ResponseWriter, r *http.Request) {
	location := g.loginLocation(r)
	w.Header().Set("Cache-Control", "no-store")
	if isNavigation(r) {
		w.Header().Set("Location", location)
		w.WriteHeader(http.StatusFound)
		return
	}
	w.Header().Set("WWW-Authenticate", `Bearer realm="qits"`)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": "authentication required", "login": location})
}

// isNavigation: Sec-Fetch-Mode navigate, or without that header a GET that
// accepts text/html.
func isNavigation(r *http.Request) bool {
	if mode := r.Header.Get("Sec-Fetch-Mode"); mode != "" {
		return strings.EqualFold(strings.TrimSpace(mode), "navigate")
	}
	return r.Method == http.MethodGet && strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
}

func (g *SessionGate) loginLocation(r *http.Request) string {
	host := authorityOf(r.Host)
	if host == "" || !browserHost(host, g.domain) {
		host = "qits." + g.domain
	}
	return strings.TrimRight(g.LoginOrigin, "/") + g.LoginPath +
		"?return_host=" + url.QueryEscape(host) + "&return_path=" + url.QueryEscape(redirectTarget(r.URL.RequestURI()))
}

// browserHost: a private application host, qits.domain or <app>.qits.domain
// (one label, not qits-public's), with no port. Never the apex or
// node.domain: both resolve to the public address, where qits-public answers
// (ninth review).
func browserHost(host, domain string) bool {
	return !strings.Contains(host, ":") && privateHost(host, domain)
}

// authorityOf is a Host header as a lower-case host[:port], or "" when it is
// not a plain authority.
func authorityOf(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, `/\@?#`) {
		return ""
	}
	u, err := url.Parse("https://" + raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Host)
}

// redirectTarget is uri when it is a same-origin path, else "/".
func redirectTarget(uri string) string {
	if strings.TrimSpace(uri) == "" {
		return "/"
	}
	for _, c := range uri {
		if c < 0x20 || c == 0x7f {
			return "/"
		}
	}
	p := strings.ReplaceAll(uri, `\`, "/")
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return "/"
	}
	return uri
}
