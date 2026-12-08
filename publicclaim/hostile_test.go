package publicclaim

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

// A hostile qits-public (qits-3523, review finding 3): it grants the claim
// and then opens whatever streams it likes and writes whatever bytes it
// likes on them. Every rule of guard.go is tested against it.

type hostileHost struct {
	ys     *yamux.Session
	calls  atomic.Int32
	mu     sync.Mutex
	seen   []*http.Request
	logged *lockedBuffer
}

// startHostile runs a claimer against a task that grants the claim and hands
// its session to the test. handler nil records the request and answers 200.
func startHostile(t *testing.T, handler http.Handler, tune func(*Options)) *hostileHost {
	t.Helper()
	p := newPKI(t)
	h := &hostileHost{logged: &lockedBuffer{}}
	if handler == nil {
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h.mu.Lock()
			h.seen = append(h.seen, r.Clone(context.Background()))
			h.mu.Unlock()
			_, _ = io.WriteString(w, "ok "+r.URL.Path)
		})
	}
	counted := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.calls.Add(1)
		handler.ServeHTTP(w, r)
	})
	got := make(chan *yamux.Session, 1)
	end := make(chan struct{})
	port := scriptedTask(t, p, true, func(ys *yamux.Session, ctl net.Conn, _ *bufio.Scanner) {
		_, _ = io.WriteString(ctl, `{"op":"claimed","prefixes":["/svc/api/public"],"task":"t1"}`+"\n")
		got <- ys
		<-end
	})
	opts := Options{Prefixes: []string{"/svc/api/public"}, Handler: counted,
		Workload: workload{p.leaf(t, nil, "application:svc")}, Roots: p.pool,
		Address: "127.0.0.1:" + port, ServerName: publicName, ReleaseGrace: 10 * time.Millisecond, DrainTimeout: time.Millisecond,
		Log: slog.New(slog.NewTextHandler(h.logged, nil))}
	if tune != nil {
		tune(&opts)
	}
	c, err := newClaimer(opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_, _ = c.session(ctx, c.log, func() {})
		close(done)
	}()
	t.Cleanup(func() {
		close(end)
		cancel()
		<-done
	})
	select {
	case h.ys = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("no session")
	}
	return h
}

// send opens a stream, writes raw and reads one response; nil when the
// client closed the stream without one.
func (h *hostileHost) send(t *testing.T, raw string) *http.Response {
	t.Helper()
	st, err := h.ys.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	_ = st.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(st, raw); err != nil {
		return nil
	}
	res, err := http.ReadResponse(bufio.NewReader(st), nil)
	if err != nil {
		return nil
	}
	_, _ = io.ReadAll(res.Body)
	return res
}

func rawGet(path string, headers ...string) string {
	return "GET " + path + " HTTP/1.1\r\nHost: public.qits.example.test\r\n" + strings.Join(headers, "") + "\r\n"
}

func status(res *http.Response) int {
	if res == nil {
		return 0
	}
	return res.StatusCode
}

func TestOnlyAPathInsideAClaimedPrefixReachesTheHandler(t *testing.T) {
	h := startHostile(t, nil, nil)
	for path, want := range map[string]int{
		"/svc/api/public":       200,
		"/svc/api/public/":      200,
		"/svc/api/public/a/b":   200,
		"/svc/api/public?x=1":   200,
		"/":                     404,
		"/admin":                404,
		"/q/health":             404,
		"/svc/api":              404,
		"/svc/api/publicx":      404,
		"/svc/api/public-admin": 404,
		"/SVC/api/public":       404,
	} {
		if got := status(h.send(t, rawGet(path))); got != want {
			t.Errorf("%s: %d, want %d", path, got, want)
		}
	}
	if n := h.calls.Load(); n != 4 {
		t.Fatalf("the handler saw %d requests, want the 4 inside the prefix", n)
	}
}

func TestAPathThatCouldMeanAnotherPathIsRefused(t *testing.T) {
	h := startHostile(t, nil, nil)
	for _, path := range []string{
		"/svc/api/public/../../../admin",
		"/svc/api/public/./x",
		"/svc/api/public/%2e%2e/%2e%2e/admin",
		"/svc/api/public/%2E%2E/x",
		"/svc/api/public/a%2fb",
		"/svc/api/public/a%2Fb",
		"/svc/api/public/a%5cb",
		"/svc/api/public;x=1/a",
		"/svc/api/public/..;/admin",
		"/svc/api/public/a%3bb",
		"//svc/api/public",
		"/svc/api/public//x",
		"/svc/api/public/a%00b",
		"/svc/api/public/%zz",
	} {
		if got := status(h.send(t, rawGet(path))); got != 400 {
			t.Errorf("%s: %d, want 400", path, got)
		}
	}
	if n := h.calls.Load(); n != 0 {
		t.Fatalf("the handler saw %d requests", n)
	}
}

func TestAStreamCarriesExactlyOneRequest(t *testing.T) {
	h := startHostile(t, nil, nil)
	st, err := h.ys.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(st, rawGet("/svc/api/public/one")+rawGet("/svc/api/public/two")+rawGet("/admin"))
	r := bufio.NewReader(st)
	res, err := http.ReadResponse(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(res.Body)
	if res.StatusCode != 200 || !res.Close {
		t.Fatalf("first answer %d, close %v", res.StatusCode, res.Close)
	}
	if _, err := http.ReadResponse(r, nil); err == nil {
		t.Fatal("a second, pipelined request was answered")
	}
	if n := h.calls.Load(); n != 1 {
		t.Fatalf("the handler saw %d requests, want 1", n)
	}
}

func TestNoUpgradeConnectOrForeignTarget(t *testing.T) {
	h := startHostile(t, nil, nil)
	for name, raw := range map[string]string{
		"CONNECT":       "CONNECT internal.example:443 HTTP/1.1\r\nHost: internal.example:443\r\n\r\n",
		"absolute form": "GET http://internal.example/svc/api/public/x HTTP/1.1\r\nHost: internal.example\r\n\r\n",
		"websocket":     rawGet("/svc/api/public/ws", "Upgrade: websocket\r\n", "Connection: Upgrade\r\n", "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n", "Sec-WebSocket-Version: 13\r\n"),
		"h2c upgrade":   rawGet("/svc/api/public/x", "Upgrade: h2c\r\n", "Connection: Upgrade, HTTP2-Settings\r\n", "HTTP2-Settings: AAMAAABkAARAAAAAAAIAAAAA\r\n"),
		"h2 prior":      "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n",
		"HTTP/2.0 line": "GET /svc/api/public/x HTTP/2.0\r\nHost: x\r\n\r\n",
	} {
		if got := status(h.send(t, raw)); got >= 200 && got < 300 {
			t.Errorf("%s: answered %d", name, got)
		}
	}
	// net/http answers OPTIONS * itself; the handler never sees it.
	h.send(t, "OPTIONS * HTTP/1.1\r\nHost: x\r\n\r\n")
	if n := h.calls.Load(); n != 0 {
		t.Fatalf("the handler saw %d requests", n)
	}
}

// A request hidden in the body of another, by Content-Length against
// Transfer-Encoding, never reaches the handler: the stream ends after the
// first request.
func TestASmuggledRequestNeverReachesTheHandler(t *testing.T) {
	h := startHostile(t, nil, nil)
	for _, raw := range []string{
		"POST /svc/api/public/x HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\nGET /admin HTTP/1.1\r\nHost: x\r\n\r\n",
		"POST /svc/api/public/x HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n\r\nGET /admin HTTP/1.1\r\nHost: x\r\n\r\n",
		"POST /svc/api/public/x HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\nContent-Length: 40\r\n\r\nGET /admin HTTP/1.1\r\nHost: x\r\n\r\n",
	} {
		h.send(t, raw)
	}
	time.Sleep(100 * time.Millisecond)
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.seen {
		if r.URL.Path != "/svc/api/public/x" {
			t.Errorf("the handler saw %s", r.URL.Path)
		}
	}
}

func TestHeadersQitsPublicCouldForgeAreReplaced(t *testing.T) {
	h := startHostile(t, nil, nil)
	res := h.send(t, "GET /svc/api/public/x HTTP/1.1\r\n"+
		"Host: internal.example\r\n"+
		"X-Forwarded-For: 127.0.0.1\r\n"+
		"X-Forwarded-Host: internal.example\r\n"+
		"X-Forwarded-Proto: http\r\n"+
		"X-Forwarded-Prefix: /\r\n"+
		"Forwarded: for=127.0.0.1;host=internal.example\r\n"+
		"X-Real-IP: 127.0.0.1\r\n"+
		"True-Client-IP: 127.0.0.1\r\n"+
		"X-Qits-User: admin\r\n"+
		"X-Qits-Roles: qits:admin\r\n"+
		"X-Qits-Caller: qits-projects\r\n"+
		"x-qits-public-prefix: /other\r\n"+
		"X-Qits-Public-Prefix: /admin\r\n"+
		"Connection: X-Internal\r\n"+
		"X-Internal: yes\r\n"+
		"Keep-Alive: timeout=5\r\n"+
		"Proxy-Authorization: Basic eDp5\r\n"+
		"Authorization: Bearer kept\r\n"+
		"X_Qits_Principal: application:qits-idp\r\n"+
		"X_Forwarded_For: 127.0.0.1\r\n"+
		"X-Client-IP: 127.0.0.1\r\n"+
		"CF-Connecting-IP: 127.0.0.1\r\n"+
		"Via: 1.1 internal\r\n"+
		"X-Original-URL: /admin\r\n"+
		"X-Rewrite-URL: /admin\r\n"+
		"X-HTTP-Method-Override: DELETE\r\n"+
		"X-Envoy-Internal: true\r\n"+
		"traceparent: 00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01\r\n"+
		"Accept: text/html\r\n"+
		"Sec-Fetch-Mode: navigate\r\n"+
		"Sec-CH-UA-Mobile: ?0\r\n"+
		"\r\n")
	if status(res) != 200 {
		t.Fatalf("answered %d", status(res))
	}
	r := h.seen[0]
	if r.Host != publicName {
		t.Errorf("Host %q", r.Host)
	}
	want := map[string][]string{
		"X-Forwarded-Host":     {publicName},
		"X-Forwarded-Proto":    {"https"},
		"X-Qits-Public-Prefix": {"/svc/api/public"},
		"Authorization":        {"Bearer kept"},
		"Accept":               {"text/html"},
		"Sec-Fetch-Mode":       {"navigate"},
		"Sec-Ch-Ua-Mobile":     {"?0"},
	}
	for name, v := range r.Header {
		w, ok := want[name]
		if !ok {
			t.Errorf("header %s: %q reached the handler", name, v)
			continue
		}
		if strings.Join(v, ",") != strings.Join(w, ",") {
			t.Errorf("header %s: %q, want %q", name, v, w)
		}
	}
}

func TestTheHeaderSizeIsBounded(t *testing.T) {
	h := startHostile(t, nil, nil)
	big := "X-Big: " + strings.Repeat("a", 64<<10) + "\r\n"
	if got := status(h.send(t, rawGet("/svc/api/public/x", big))); got != 431 {
		t.Fatalf("answered %d, want 431", got)
	}
	if n := h.calls.Load(); n != 0 {
		t.Fatalf("the handler saw %d requests", n)
	}
}

func TestTheBodySizeIsBounded(t *testing.T) {
	read := make(chan error, 1)
	h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		read <- err
	}), func(o *Options) { o.MaxBodyBytes = 1024 })
	announced := "POST /svc/api/public/x HTTP/1.1\r\nHost: x\r\nContent-Length: 2048\r\n\r\n"
	if got := status(h.send(t, announced)); got != 413 {
		t.Fatalf("an announced large body answered %d, want 413", got)
	}
	chunk := strings.Repeat("a", 4096)
	chunked := "POST /svc/api/public/x HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n1000\r\n" + chunk + "\r\n0\r\n\r\n"
	h.send(t, chunked)
	select {
	case err := <-read:
		if err == nil {
			t.Fatal("the handler read a chunked body over the bound")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the handler never read")
	}
}

func TestTheDefaultBodyBoundHolds(t *testing.T) {
	h := startHostile(t, nil, nil)
	raw := "POST /svc/api/public/x HTTP/1.1\r\nHost: x\r\nContent-Length: 1073741824\r\n\r\n"
	if got := status(h.send(t, raw)); got != 413 {
		t.Fatalf("a 1 GiB body answered %d, want 413", got)
	}
}

// waitClosed reports whether the client closed the stream within d.
func waitClosed(st net.Conn, d time.Duration) bool {
	_ = st.SetReadDeadline(time.Now().Add(d))
	_, err := io.Copy(io.Discard, st)
	return err == nil || err == io.EOF || !isTimeout(err)
}

func isTimeout(err error) bool {
	ne, ok := err.(net.Error)
	return ok && ne.Timeout()
}

func TestSlowHeadersAreCut(t *testing.T) {
	h := startHostile(t, nil, func(o *Options) { o.HeaderTimeout = 200 * time.Millisecond })
	st, _ := h.ys.OpenStream()
	defer st.Close()
	_, _ = io.WriteString(st, "GET /svc/api/public/x HTTP/1.1\r\nHost: x\r\n")
	if !waitClosed(st, 3*time.Second) {
		t.Fatal("a request whose headers never end held the stream")
	}
}

func TestAStalledBodyIsCut(t *testing.T) {
	h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
	}), func(o *Options) { o.BodyTimeout = 200 * time.Millisecond })
	st, _ := h.ys.OpenStream()
	defer st.Close()
	_, _ = io.WriteString(st, "POST /svc/api/public/x HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\nab")
	if !waitClosed(st, 3*time.Second) {
		t.Fatal("a body that never ends held the stream")
	}
}

func TestAnIdleStreamIsCut(t *testing.T) {
	// The handler streams an answer qits-public never reads; once the
	// stream window is full no byte moves.
	h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 32<<10)
		for {
			if _, err := w.Write(buf); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}), func(o *Options) { o.IdleTimeout = 300 * time.Millisecond })
	st, _ := h.ys.OpenStream()
	defer st.Close()
	_, _ = io.WriteString(st, rawGet("/svc/api/public/x"))
	time.Sleep(time.Second)
	// After the cut the stream ends once the buffered bytes are read.
	if !waitClosed(st, 3*time.Second) {
		t.Fatal("a stream on which nothing moved stayed open")
	}
}

func TestConcurrentStreamsAreCapped(t *testing.T) {
	release := make(chan struct{})
	h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}), func(o *Options) { o.MaxStreams = 2 })
	defer close(release)
	warned := h.logged.signalOn("refused streams from qits-public")
	var held []net.Conn
	for range 2 {
		st, _ := h.ys.OpenStream()
		defer st.Close()
		_, _ = io.WriteString(st, rawGet("/svc/api/public/x"))
		held = append(held, st)
	}
	time.Sleep(100 * time.Millisecond) // both in the handler
	if h.send(t, rawGet("/svc/api/public/x")) != nil {
		t.Fatal("a third stream was served over a cap of 2")
	}
	select {
	case <-warned:
	case <-time.After(3 * time.Second):
		t.Fatal("no WARN")
	}
	log := h.logged.String()
	if !strings.Contains(log, "level=WARN") || !strings.Contains(log, "cap=concurrent") || !strings.Contains(log, "active=2") || !strings.Contains(log, "refused=1") {
		t.Fatalf("log %q", log)
	}
	_ = held
}

func TestStreamsPerSecondAreCapped(t *testing.T) {
	h := startHostile(t, nil, func(o *Options) { o.StreamsPerSecond = 5 })
	served := 0
	for range 20 {
		if status(h.send(t, rawGet("/svc/api/public/x"))) == 200 {
			served++
		}
	}
	if served > 7 {
		t.Fatalf("%d of 20 streams served at 5 per second", served)
	}
	if log := h.logged.String(); !strings.Contains(log, "cap=rate") {
		t.Fatalf("log %q", log)
	}
}

func TestNoBoundCanBeTurnedOff(t *testing.T) {
	base := func() Options {
		return Options{Prefixes: []string{"/svc"}, Handler: http.NotFoundHandler(), Workload: workload{}, Address: "h:1"}
	}
	for name, tune := range map[string]func(*Options){
		"MaxHeaderBytes":   func(o *Options) { o.MaxHeaderBytes = -1 },
		"MaxBodyBytes":     func(o *Options) { o.MaxBodyBytes = -1 },
		"HeaderTimeout":    func(o *Options) { o.HeaderTimeout = -1 },
		"BodyTimeout":      func(o *Options) { o.BodyTimeout = -1 },
		"IdleTimeout":      func(o *Options) { o.IdleTimeout = -1 },
		"MaxStreams":       func(o *Options) { o.MaxStreams = -1 },
		"StreamsPerSecond": func(o *Options) { o.StreamsPerSecond = -1 },
		"prefix /":         func(o *Options) { o.Prefixes = []string{"/"} },
		"prefix dots":      func(o *Options) { o.Prefixes = []string{"/a/../b"} },
		"prefix upper":     func(o *Options) { o.Prefixes = []string{"/A"} },
		"prefix slash":     func(o *Options) { o.Prefixes = []string{"/a/"} },
	} {
		o := base()
		tune(&o)
		if _, err := newClaimer(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	o := base()
	c, err := newClaimer(o)
	if err != nil {
		t.Fatal(err)
	}
	if c.opts.MaxBodyBytes != DefaultMaxBodyBytes || c.opts.MaxStreams != DefaultMaxStreams || c.opts.PublicHost != "h" {
		t.Fatalf("defaults %+v", c.opts)
	}
}

func TestAnExtraHeaderPassesOnlyWhenNamed(t *testing.T) {
	h := startHostile(t, nil, func(o *Options) { o.ExtraHeaders = []string{"X-Captcha-Token"} })
	h.send(t, rawGet("/svc/api/public/x", "X-Captcha-Token: abc\r\n", "X-Other: no\r\n"))
	r := h.seen[0]
	if r.Header.Get("X-Captcha-Token") != "abc" || r.Header.Get("X-Other") != "" {
		t.Fatalf("headers %v", r.Header)
	}
	base := func(extra ...string) Options {
		return Options{Prefixes: []string{"/svc"}, Handler: http.NotFoundHandler(), Workload: workload{},
			Address: "h:1", ExtraHeaders: extra}
	}
	for _, bad := range []string{"*", "X-*", "X_Token", "X-Qits-User", "x-forwarded-for", "Forwarded", "Host", "Connection", ""} {
		if _, err := newClaimer(base(bad)); err == nil {
			t.Errorf("ExtraHeaders %q accepted", bad)
		}
	}
}

// Trailers come after every check, so a forged X-Qits-* trailer must never
// reach the handler: declared trailers are refused, undeclared ones are
// kept out of the handler's request.
func TestATrailerNeverReachesTheHandler(t *testing.T) {
	trailers := make(chan http.Header, 2)
	h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		trailers <- r.Trailer.Clone()
	}), nil)
	declared := "POST /svc/api/public/x HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\nTrailer: X-Qits-User\r\n\r\n" +
		"2\r\nab\r\n0\r\nX-Qits-User: admin\r\n\r\n"
	if got := status(h.send(t, declared)); got != 400 {
		t.Fatalf("a declared trailer answered %d, want 400", got)
	}
	undeclared := "POST /svc/api/public/x HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n" +
		"2\r\nab\r\n0\r\nX-Qits-User: admin\r\nX-Forwarded-For: 127.0.0.1\r\n\r\n"
	h.send(t, undeclared)
	select {
	case tr := <-trailers:
		if len(tr) != 0 {
			t.Fatalf("trailers reached the handler: %v", tr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the handler never ran")
	}
}
