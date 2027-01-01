// Package cors gives a service the CORS rules the platform edge applied, so a
// service that terminates its own TLS (qits-3260) answers browsers the same.
//
//   - An Origin that is a private platform page (qits.domain or
//     <app>.qits.domain, see admitsOrigin), https and no port, is echoed
//     with Access-Control-Allow-Credentials. qits-public's host and "null"
//     never are (qits-3523).
//   - A loopback page (http://localhost[:port], http://127.0.0.1[:port]) is
//     echoed without credentials: an SPA under ng serve calls with a bearer,
//     never with the session cookie (owner ruling, epic qits-112).
//   - When MiddlewareWithOptions is configured with
//     AllowPrivateSubdomainsBearerOnly, a private sibling project page
//     (<project>.<domain> or <app>.<project>.<domain>, excluding public, nodes,
//     node and qits) is likewise echoed without credentials for bearer calls.
//   - Any other origin gets no Access-Control-Allow-Origin.
//   - An admitted preflight (OPTIONS with Origin and
//     Access-Control-Request-Method) is answered 204 here, before any auth.
//   - The middleware owns every Access-Control-* header: whatever the handler
//     set under that prefix is replaced.
//   - Vary: Origin goes on every response.
//
// Exposed headers: Location, ETag, Retry-After, Content-Disposition, Link.
// Preflight max-age: 600 s.
package cors

import (
	"bufio"
	"net"
	"net/http"
	"strings"
)

// The headers this package writes.
const (
	AllowOrigin      = "Access-Control-Allow-Origin"
	AllowCredentials = "Access-Control-Allow-Credentials"
	AllowMethods     = "Access-Control-Allow-Methods"
	AllowHeaders     = "Access-Control-Allow-Headers"
	ExposeHeaders    = "Access-Control-Expose-Headers"
	MaxAge           = "Access-Control-Max-Age"
	RequestMethod    = "Access-Control-Request-Method"
	RequestHeaders   = "Access-Control-Request-Headers"

	// Exposed is what a cross-origin script may read beyond the safelisted
	// response headers.
	Exposed = "Location, ETag, Retry-After, Content-Disposition, Link"
	// PreflightMaxAge is ten minutes, in seconds.
	PreflightMaxAge = "600"
)

const prefix = "access-control-"

// Options configures MiddlewareWithOptions.
type Options struct {
	// Domain is the platform root domain (QITS_DOMAIN when empty).
	Domain string
	// AllowPrivateSubdomainsBearerOnly admits private sibling project origins
	// (<project>.<domain> and <app>.<project>.<domain>, excluding public,
	// nodes, node and qits) without Access-Control-Allow-Credentials, so
	// bearer-authenticated SPAs on sibling subdomains can call this service
	// without cookie credentials.
	AllowPrivateSubdomainsBearerOnly bool
}

// Middleware applies the rules for domain (QITS_DOMAIN when empty).
func Middleware(domain string) func(http.Handler) http.Handler {
	return MiddlewareWithOptions(Options{Domain: domain})
}

// MiddlewareWithOptions applies the rules configured by opts.
func MiddlewareWithOptions(opts Options) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			credentials := admitsOrigin(origin, opts.Domain)
			admitted := credentials || isLoopback(origin) ||
				(opts.AllowPrivateSubdomainsBearerOnly && admitsPrivateSubdomainOrigin(origin, opts.Domain))
			if !admitted {
				origin = ""
			}
			var pre *preflight
			if origin != "" && isPreflight(r) {
				pre = &preflight{method: r.Header.Get(RequestMethod), headers: r.Header.Get(RequestHeaders)}
			}
			rule := func(h http.Header) { applyRule(h, origin, credentials, pre) }
			if pre != nil {
				rule(w.Header())
				w.WriteHeader(http.StatusNoContent)
				return
			}
			cw := &writer{ResponseWriter: w, apply: rule}
			next.ServeHTTP(cw, r)
			cw.fix()
		})
	}
}

type preflight struct{ method, headers string }

func isPreflight(r *http.Request) bool {
	return r.Method == http.MethodOptions && r.Header.Get("Origin") != "" && r.Header.Get(RequestMethod) != ""
}

// applyRule writes the rule onto one response's headers: every Access-Control-*
// header is dropped, then this package's own are written. origin is the
// admitted origin, or "" for a foreign or absent one; credentials is true
// for a private platform page and false for a loopback or bearer-only sibling
// subdomain page; pre is the preflight being answered, or nil.
func applyRule(h http.Header, origin string, credentials bool, pre *preflight) {
	for name := range h {
		if strings.HasPrefix(strings.ToLower(name), prefix) {
			delete(h, name)
		}
	}
	vary(h, "Origin")
	if origin == "" {
		return
	}
	h.Set(AllowOrigin, origin)
	if credentials {
		h.Set(AllowCredentials, "true")
	}
	if pre == nil {
		h.Set(ExposeHeaders, Exposed)
		return
	}
	h.Set(AllowMethods, pre.method)
	if strings.TrimSpace(pre.headers) != "" {
		h.Set(AllowHeaders, pre.headers)
	}
	h.Set(MaxAge, PreflightMaxAge)
	vary(h, RequestMethod)
	vary(h, RequestHeaders)
}

// vary adds one name to Vary, once.
func vary(h http.Header, want string) {
	for _, v := range h.Values("Vary") {
		for _, tok := range strings.Split(v, ",") {
			tok = strings.TrimSpace(tok)
			if tok == "*" || strings.EqualFold(tok, want) {
				return
			}
		}
	}
	h.Add("Vary", want)
}

// writer applies the rule once, just before the head is written.
type writer struct {
	http.ResponseWriter
	apply func(http.Header)
	done  bool
}

func (w *writer) fix() {
	if !w.done {
		w.done = true
		w.apply(w.ResponseWriter.Header())
	}
}

func (w *writer) WriteHeader(code int) {
	w.fix()
	w.ResponseWriter.WriteHeader(code)
}

func (w *writer) Write(b []byte) (int, error) {
	w.fix()
	return w.ResponseWriter.Write(b)
}

// Flush keeps SSE working through the middleware.
func (w *writer) Flush() {
	w.fix()
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

// Hijack keeps WebSocket upgrades working. A WebSocket needs no CORS.
func (w *writer) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

// Unwrap lets http.ResponseController reach the real writer.
func (w *writer) Unwrap() http.ResponseWriter { return w.ResponseWriter }
