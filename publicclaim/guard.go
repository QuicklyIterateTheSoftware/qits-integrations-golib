package publicclaim

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// qits-public sees public traffic in plain text, so the client treats it as
// hostile (qits-3523, review finding 3): it may open any number of streams
// and send any method, path, headers and body. These are the bounds.
const (
	// DefaultMaxHeaderBytes bounds the request line and headers of one
	// request. net/http adds 4 KiB of slack to it.
	DefaultMaxHeaderBytes = 16 << 10
	// DefaultMaxBodyBytes bounds one request body.
	DefaultMaxBodyBytes = 10 << 20
	// DefaultHeaderTimeout bounds the wait for the request line and headers.
	DefaultHeaderTimeout = 10 * time.Second
	// DefaultBodyTimeout bounds the wait for the body, after the headers.
	DefaultBodyTimeout = 60 * time.Second
	// DefaultIdleTimeout closes a stream on which no byte moved either way
	// for that long.
	DefaultIdleTimeout = 60 * time.Second
	// DefaultWriteTimeout bounds one write to qits-public that makes no
	// progress; each write that moves bytes starts it again.
	DefaultWriteTimeout = 60 * time.Second
	// DefaultMaxRequestDuration ends every request this long after its
	// stream opened, answer included: qits-public's own
	// QITS_PUBLIC_MAX_REQUEST_DURATION default.
	DefaultMaxRequestDuration = 5 * time.Minute
	// DefaultMaxStreams caps the streams served at a time, over every
	// session.
	DefaultMaxStreams = 64
)

// PrefixHeader names the claimed prefix the request matched (contract C4).
// The client sets it on every request it hands to Handler and overwrites
// what qits-public sent, so it marks a request from the public internet.
const PrefixHeader = "X-Qits-Public-Prefix"

// prefixGrammar is qits-public's prefix grammar (its routing package).
var prefixGrammar = regexp.MustCompile(`^(/[a-z0-9][a-z0-9._-]*)+$`)

// allowed are the end-to-end request headers that reach Handler, by lower
// case name; every other header qits-public sends is dropped (an
// allowlist: X-Real-IP, Via, X-Original-URL, X-HTTP-Method-Override and
// names nobody thought of yet never pass). traceparent and tracestate are
// dropped too: a public caller does not join the platform's traces.
// Authorization is dropped, and the platform's own cookies are taken out of
// Cookie (see publicCookies): a public request reaches Handler anonymous, so
// no platform credential can authenticate it, whatever it carries.
var allowed = map[string]bool{
	"accept": true, "accept-charset": true, "accept-encoding": true, "accept-language": true,
	"cache-control": true, "pragma": true,
	"content-type": true, "content-length": true, "content-language": true,
	"cookie": true, "user-agent": true, "origin": true, "referer": true,
	"if-match": true, "if-none-match": true, "if-modified-since": true, "if-unmodified-since": true,
	"if-range": true, "range": true, "dnt": true, "upgrade-insecure-requests": true,
	"sec-fetch-dest": true, "sec-fetch-mode": true, "sec-fetch-site": true, "sec-fetch-user": true,
}

// allowedPrefix covers the client hints (Sec-CH-UA, Sec-CH-UA-Mobile, ...).
const allowedPrefix = "sec-ch-"

// headerAllowed tells whether a header name from qits-public reaches
// Handler. A name with '_' never does: some frameworks read '_' as '-'.
func headerAllowed(name string, extra map[string]bool) bool {
	lower := strings.ToLower(name)
	if strings.ContainsRune(lower, '_') {
		return false
	}
	return allowed[lower] || extra[lower] || strings.HasPrefix(lower, allowedPrefix)
}

// checkExtraHeaders validates Options.ExtraHeaders: exact names, never a
// wildcard, '_', X-Qits-*, X-Forwarded-*, Forwarded, Host, Authorization or
// a hop-by-hop header.
func checkExtraHeaders(names []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, n := range names {
		lower := strings.ToLower(strings.TrimSpace(n))
		bad := lower == "" || strings.ContainsAny(lower, "*_ :") ||
			strings.HasPrefix(lower, "x-qits-") || strings.HasPrefix(lower, "x-forwarded-") ||
			lower == "forwarded" || lower == "host" || lower == "authorization" || hopByHop[lower]
		if bad {
			return nil, fmt.Errorf("publicclaim: ExtraHeaders may not name %q", n)
		}
		out[lower] = true
	}
	return out, nil
}

// hopByHop are the headers of one connection (RFC 9110 7.6.1).
var hopByHop = map[string]bool{
	"connection": true, "keep-alive": true, "proxy-connection": true, "te": true,
	"trailer": true, "transfer-encoding": true, "upgrade": true,
	"proxy-authorization": true, "proxy-authenticate": true,
}

// guard checks one request from qits-public before Handler sees it: only a
// canonical path inside a claimed prefix, no CONNECT, no upgrade, no
// absolute target, a bounded body, and headers qits-public cannot forge.
type guard struct {
	prefixes   []string
	publicHost string
	// hosts are the Host values that pass, each with how Handler sees it
	// (ingressHosts). Any other becomes publicHost; nil lets none pass.
	hosts    map[string]string
	maxBody  int64
	bodyWait time.Duration
	extra    map[string]bool
	cookies  []string // Options.PlatformCookies, dropped with platformCookies
	next     http.Handler
}

func (g *guard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The headers are read. If the request carries a body, arm bodyWait
	// before any 400/404/413/415 rejection so stalled and discarded bodies
	// stay bounded; bodyDeadline clears the read deadline once the body is
	// finished (never in a defer here, so an unread body ignored by next
	// stays bounded during net/http cleanup). For bodyless requests, clear
	// any read deadline so net/http's background disconnect reader does not
	// time out and cancel r.Context() during a streaming response; the
	// answer's deadlines are the stream's (see stream).
	rc := http.NewResponseController(w)
	hasBody := !bodyless(r)
	var deadline time.Time
	if hasBody {
		deadline = time.Now().Add(g.bodyWait)
	}
	if rc.SetReadDeadline(deadline) != nil {
		http.Error(w, "500 no deadline", http.StatusInternalServerError)
		return
	}
	if r.Method == http.MethodConnect || r.ProtoMajor != 1 {
		http.Error(w, "400 bad request", http.StatusBadRequest)
		return
	}
	// Origin form only: no absolute URL, no authority, no "*".
	if !strings.HasPrefix(r.RequestURI, "/") || r.URL.IsAbs() || r.URL.Host != "" {
		http.Error(w, "400 bad request", http.StatusBadRequest)
		return
	}
	if r.Header.Get("Upgrade") != "" || headerHasToken(r.Header, "Connection", "upgrade") {
		http.Error(w, "400 no upgrade on a public request", http.StatusBadRequest)
		return
	}
	// Trailers arrive after the checks, so a request that declares them is
	// refused.
	if len(r.Header.Values("Trailer")) > 0 || len(r.Trailer) > 0 {
		http.Error(w, "400 no trailers on a public request", http.StatusBadRequest)
		return
	}
	raw, _, _ := strings.Cut(r.RequestURI, "?")
	clean, ok := canonicalPath(raw)
	if !ok {
		http.Error(w, "400 bad request", http.StatusBadRequest)
		return
	}
	prefix := g.match(clean)
	if prefix == "" {
		http.NotFound(w, r)
		return
	}
	// The body bound counts the bytes Handler reads; a compressed body would
	// pass it and grow past it in a server that decompresses (ninth
	// review). So only identity passes, and the header is not forwarded.
	if !identityOnly(r.Header.Values("Content-Encoding")) {
		http.Error(w, "415 a public request body is not compressed", http.StatusUnsupportedMediaType)
		return
	}
	if r.ContentLength > g.maxBody {
		http.Error(w, "413 request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	// Handler gets a copy with its own header and no trailer map. net/http
	// writes chunked trailers it still finds at EOF into the original
	// request only, so they never reach Handler.
	out := r.WithContext(r.Context())
	r.Trailer = nil
	out.Trailer = nil
	out.Body = http.MaxBytesReader(w, r.Body, g.maxBody)
	if hasBody {
		clear := sync.OnceFunc(func() {
			_ = rc.SetReadDeadline(time.Time{})
		})
		out.Body = &bodyDeadline{
			rc:    out.Body,
			clear: clear,
			limit: max(r.ContentLength, 0),
		}
	}
	out.Header = http.Header{}
	for name, v := range r.Header {
		if headerAllowed(name, g.extra) {
			out.Header[name] = v
		}
	}
	publicCookies(out.Header, g.cookies)
	// Handler gets a string of ours, never the bytes that were sent.
	host, ok := g.hosts[r.Host]
	if !ok {
		host = g.publicHost
	}
	out.Host = host
	out.URL = &url.URL{Path: clean, RawQuery: r.URL.RawQuery}
	out.Header.Set("X-Forwarded-Proto", "https")
	out.Header.Set("X-Forwarded-Host", host)
	out.Header.Set(PrefixHeader, prefix)
	g.next.ServeHTTP(w, out)
}

// bodyless reports whether r carries no request body on the wire. guard serves
// HTTP/1.x only (r.ProtoMajor != 1 is rejected), where a body exists only when
// Content-Length > 0 or a Transfer-Encoding is present.
func bodyless(r *http.Request) bool {
	return r.Body == nil || r.Body == http.NoBody || (r.ContentLength == 0 && len(r.TransferEncoding) == 0)
}

// bodyDeadline clears the connection's read deadline once a request body has
// been fully read or closed cleanly without a prior non-EOF read error.
type bodyDeadline struct {
	rc        io.ReadCloser
	clear     func()
	limit     int64 // r.ContentLength when > 0, else 0
	readBytes atomic.Int64
	readErr   atomic.Bool
}

func (b *bodyDeadline) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		total := b.readBytes.Add(int64(n))
		if err == nil && b.limit > 0 && total >= b.limit {
			b.clear()
		}
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			b.clear()
		} else {
			b.readErr.Store(true)
		}
	}
	return n, err
}

func (b *bodyDeadline) Close() error {
	err := b.rc.Close()
	if err == nil && !b.readErr.Load() {
		b.clear()
	}
	return err
}

// identityOnly reports whether every Content-Encoding value is empty or
// identity.
func identityOnly(values []string) bool {
	for _, v := range values {
		for _, coding := range strings.Split(v, ",") {
			if c := strings.TrimSpace(coding); c != "" && !strings.EqualFold(c, "identity") {
				return false
			}
		}
	}
	return true
}

// platformCookies are the platform's credentials: a public request never
// carries them to Handler. Names are matched without case, as some readers
// do. They are auth.DefaultSessionCookie, auth.DeviceCookie and
// auth.HostDeviceCookie: no package
// of this module imports another (README, "Module path"), so
// TestPlatformCookiesAreAuthsNames reads them from auth/session.go.
var platformCookies = []string{"qits-session", "qits-device", "__Host-qits-device"}

// Bounds of the Cookie header publicCookies writes.
const (
	maxCookiePairs = 50
	maxCookieBytes = 8192
	maxCookieName  = 64
	maxCookieValue = 4096
)

// publicCookies writes the Cookie header anew (eighth review, qits-3523). A
// filter that compares names after its own split is not enough: a reader
// that parses the header more leniently may find a platform cookie the
// filter did not see (",qits-session=x"). So the header is parsed strictly
// (RFC 6265 4.2.1): pairs separated by ';' and at most one space; a name is
// [A-Za-z0-9_-]{1,64} exactly (narrower than a token, because some readers
// percent-decode a name or turn '.' or a space into '_'); a value is at most
// 4096 cookie-octets, optionally in double quotes, and nothing is decoded. A
// pair that does not parse is dropped, and so is every platform cookie,
// matched without case and with '_' read as '-'. A comma outside a quoted value,
// more than maxCookiePairs pairs or more than maxCookieBytes bytes yields
// no cookies at all. The result is "name=value; name=value".
func publicCookies(h http.Header, drop []string) {
	lines := h.Values("Cookie")
	h.Del("Cookie")
	if kept := buildCookies(lines, drop); kept != "" {
		h.Set("Cookie", kept)
	}
}

func buildCookies(lines []string, drop []string) string {
	total := 0
	for _, l := range lines {
		total += len(l)
	}
	if total > maxCookieBytes {
		return ""
	}
	var kept []string
	pairs := 0
	for _, line := range lines {
		if bareComma(line) {
			return ""
		}
		for i, p := range strings.Split(line, ";") {
			if i > 0 {
				p = strings.TrimPrefix(p, " ")
			}
			if pairs++; pairs > maxCookiePairs {
				return ""
			}
			name, value, ok := strings.Cut(p, "=")
			if !ok || !cookieName(name) || len(value) > maxCookieValue || !cookieValue(value) {
				continue
			}
			platform := false
			for _, pc := range append(platformCookies[:len(platformCookies):len(platformCookies)], drop...) {
				if foldCookieName(name) == foldCookieName(pc) {
					platform = true
				}
			}
			if !platform {
				kept = append(kept, name+"="+value)
			}
		}
	}
	return strings.Join(kept, "; ")
}

// bareComma reports a ',' outside double quotes.
func bareComma(s string) bool {
	quoted := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			quoted = !quoted
		case ',':
			if !quoted {
				return true
			}
		}
	}
	return false
}

// cookieName: [A-Za-z0-9_-]{1,maxCookieName}.
func cookieName(s string) bool {
	if s == "" || len(s) > maxCookieName {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// foldCookieName is a name as compared with the platform's: lower case, '_'
// read as '-'.
func foldCookieName(s string) string {
	return strings.ReplaceAll(strings.ToLower(s), "_", "-")
}

// cookieValue: *cookie-octet, or the same in double quotes.
func cookieValue(v string) bool {
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		v = v[1 : len(v)-1]
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if !(c == 0x21 || c >= 0x23 && c <= 0x2b || c >= 0x2d && c <= 0x3a || c >= 0x3c && c <= 0x5b || c >= 0x5d && c <= 0x7e) {
			return false
		}
	}
	return true
}

// match is the longest claimed prefix that covers p on a segment boundary,
// or "".
func (g *guard) match(p string) string {
	best := ""
	for _, c := range g.prefixes {
		if (p == c || strings.HasPrefix(p, c+"/")) && len(c) > len(best) {
			best = c
		}
	}
	return best
}

// canonicalPath decodes the raw request path and refuses what could mean
// another path to some reader: ';' parameters, encoded '/' or '\', a '\',
// control bytes, empty segments and dot segments (also encoded ones).
func canonicalPath(raw string) (string, bool) {
	if raw == "" || raw[0] != '/' || strings.ContainsAny(raw, ";\\#") {
		return "", false
	}
	lower := strings.ToLower(raw)
	if strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") || strings.Contains(lower, "%3b") {
		return "", false
	}
	p, err := url.PathUnescape(raw)
	// A '%' left after decoding is a double encoding (%252e, %252f); bytes
	// that are not valid UTF-8 include overlong forms such as %c0%ae.
	if err != nil || strings.ContainsRune(p, '%') || !utf8.ValidString(p) {
		return "", false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return "", false
		}
	}
	trimmed := strings.TrimSuffix(p, "/")
	if trimmed != "" && path.Clean(trimmed) != trimmed {
		return "", false
	}
	return p, true
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, tok := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), token) {
				return true
			}
		}
	}
	return false
}

// gate caps the streams served at a time, over every session of a client:
// at most max. The limiter asks it for each new stream; one over the cap is
// reset at once, alone, so a burst over the cap delays nobody else.
// There is no rate cap: one shared by all users would let one anonymous
// client get everyone's streams refused; qits-public limits each address.
// Refusals are logged as WARN at most once a second, with counts.
type gate struct {
	peer  string // who opens the streams, for the log
	max   int
	slots chan struct{}
	log   *slog.Logger

	mu       sync.Mutex
	refused  int
	lastWarn time.Time
}

func newGate(max int, log *slog.Logger) *gate {
	return &gate{peer: ingressPeerName, max: max, slots: make(chan struct{}, max), log: log}
}

// admit takes a slot for a new stream, or refuses it at once.
func (g *gate) admit() bool {
	select {
	case g.slots <- struct{}{}:
		return true
	default:
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refused++
	if now := time.Now(); now.Sub(g.lastWarn) >= time.Second {
		g.log.Warn("refused streams from "+g.peer+" over the cap",
			"refused", g.refused, "active", len(g.slots), "maxStreams", g.max)
		g.refused = 0
		g.lastWarn = now
	}
	return false
}

func (g *gate) done() {
	<-g.slots
}

// stream is one admitted stream. It closes itself when no byte moved
// either way for idle, or maxDur after it opened. Each write may wait at
// most writeIdle without progress, and never past maxDur. Its slot comes
// back (finished) when the server is done with it, after the handler
// returned, not when it is closed: a closed stream's handler may still run.
type stream struct {
	net.Conn
	done      func()
	idle      time.Duration
	writeIdle time.Duration
	end       time.Time
	last      atomic.Int64
	closing   sync.Once
	finishing sync.Once
	timer     *time.Timer
}

// newStream watches c; done runs once, from finished.
func newStream(c net.Conn, done func(), idle, writeIdle, maxDur time.Duration) *stream {
	s := &stream{Conn: c, done: done, idle: idle, writeIdle: writeIdle, end: time.Now().Add(maxDur)}
	s.last.Store(time.Now().UnixNano())
	s.timer = time.AfterFunc(min(idle, maxDur), s.watch)
	return s
}

func (s *stream) watch() {
	since := time.Since(time.Unix(0, s.last.Load()))
	left := time.Until(s.end)
	if since >= s.idle || left <= 0 {
		_ = s.Conn.SetDeadline(time.Now())
		_ = s.Close()
		return
	}
	s.timer.Reset(min(s.idle-since, left))
}

func (s *stream) Read(p []byte) (int, error) {
	n, err := s.Conn.Read(p)
	if n > 0 {
		s.last.Store(time.Now().UnixNano())
	}
	return n, err
}

func (s *stream) Write(p []byte) (int, error) {
	deadline := time.Now().Add(s.writeIdle)
	if deadline.After(s.end) {
		deadline = s.end
	}
	_ = s.Conn.SetWriteDeadline(deadline)
	n, err := s.Conn.Write(p)
	if n > 0 {
		s.last.Store(time.Now().UnixNano())
	}
	return n, err
}

func (s *stream) Close() error {
	err := s.Conn.Close()
	s.closing.Do(func() { s.timer.Stop() })
	return err
}

// finished gives the slot back, once.
func (s *stream) finished() {
	s.finishing.Do(s.done)
}

// limits fills the zero limits with the defaults and refuses a negative one:
// no value turns a bound off.
func (o *Options) limits() error {
	if o.PublicHost == "" {
		o.PublicHost = o.ServerName
	}
	ints := []struct {
		name string
		v    *int
		def  int
	}{
		{"MaxHeaderBytes", &o.MaxHeaderBytes, DefaultMaxHeaderBytes},
		{"MaxStreams", &o.MaxStreams, DefaultMaxStreams},
	}
	for _, l := range ints {
		if *l.v < 0 {
			return fmt.Errorf("publicclaim: %s is negative; leave it 0 for the default", l.name)
		}
		if *l.v == 0 {
			*l.v = l.def
		}
	}
	if o.MaxBodyBytes < 0 {
		return fmt.Errorf("publicclaim: MaxBodyBytes is negative; leave it 0 for the default")
	}
	if o.MaxBodyBytes == 0 {
		o.MaxBodyBytes = DefaultMaxBodyBytes
	}
	durs := []struct {
		name string
		v    *time.Duration
		def  time.Duration
	}{
		{"HeaderTimeout", &o.HeaderTimeout, DefaultHeaderTimeout},
		{"BodyTimeout", &o.BodyTimeout, DefaultBodyTimeout},
		{"IdleTimeout", &o.IdleTimeout, DefaultIdleTimeout},
		{"WriteTimeout", &o.WriteTimeout, DefaultWriteTimeout},
		{"MaxRequestDuration", &o.MaxRequestDuration, DefaultMaxRequestDuration},
	}
	for _, d := range durs {
		if *d.v < 0 {
			return fmt.Errorf("publicclaim: %s is negative; leave it 0 for the default", d.name)
		}
		if *d.v == 0 {
			*d.v = d.def
		}
	}
	return nil
}
