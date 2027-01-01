package publicclaim

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime"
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
	ctl    net.Conn
	calls  atomic.Int32
	mu     sync.Mutex
	seen   []*http.Request
	logged *lockedBuffer
	gate   *gate // the client's stream slots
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
		h.ctl = ctl
		got <- ys
		<-end
	})
	opts := Options{Prefixes: []string{"/svc/api/public"}, Handler: counted,
		Workload: workload{p.leaf(t, nil, "application:svc")}, Roots: p.pool,
		Address: "127.0.0.1:" + port, ServerName: ingressName, ReleaseGrace: 10 * time.Millisecond, DrainTimeout: time.Millisecond,
		Log: slog.New(slog.NewTextHandler(h.logged, nil))}
	if tune != nil {
		tune(&opts)
	}
	c, err := newClaimer(opts)
	if err != nil {
		t.Fatal(err)
	}
	h.gate = c.gate
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_, err := c.session(ctx, c.log, func() {})
		if err != nil {
			h.logged.Write([]byte("session error: " + err.Error() + "\n"))
		}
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
	defer st.Close()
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

// reset reports whether a stream with this request is reset (refused at
// once) rather than answered.
func (h *hostileHost) reset(t *testing.T, raw string) bool {
	t.Helper()
	st, err := h.ys.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(st, raw)
	_, err = http.ReadResponse(bufio.NewReader(st), nil)
	return errors.Is(err, yamux.ErrConnectionReset)
}

// slotsBack waits until every slot is free. A slot comes back only after the
// handler returned and the stream ended, which can be after the client has
// read the answer.
func (h *hostileHost) slotsBack(t *testing.T) {
	t.Helper()
	eventually(t, "every slot back", func() bool { return len(h.gate.slots) == 0 })
}

// control writes a line on the control stream.
func (h *hostileHost) control(line string) {
	_, _ = io.WriteString(h.ctl, line)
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
		"/svc/api/public/%252e%252e/admin",
		"/svc/api/public/a%252fb",
		"/svc/api/public/%c0%ae%c0%ae/x",
		"/svc/api/public/%ff",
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
	if r.Host != ingressName {
		t.Errorf("Host %q", r.Host)
	}
	want := map[string][]string{
		"X-Forwarded-Host":     {ingressName},
		"X-Forwarded-Proto":    {"https"},
		"X-Qits-Public-Prefix": {"/svc/api/public"},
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

func TestAPublicRequestReachesTheHandlerAnonymous(t *testing.T) {
	h := startHostile(t, nil, nil)
	res := h.send(t, "GET /svc/api/public/x HTTP/1.1\r\n"+
		"Host: x\r\n"+
		"Authorization: Bearer eyJhbGciOiJSUzI1NiJ9.e30.sig\r\n"+
		"Cookie: theme=dark; qits-session=stolen; QITS-SESSION=upper\r\n"+
		"Cookie: qits-device=dev;tz=CET\r\n"+
		"X-Qits-User: admin\r\n"+
		"X-Forwarded-User: admin\r\n"+
		"X-Remote-User: admin\r\n"+
		"\r\n")
	if status(res) != 200 {
		t.Fatalf("answered %d", status(res))
	}
	r := h.seen[0]
	if v := r.Header.Values("Authorization"); len(v) != 0 {
		t.Errorf("Authorization %q reached the handler", v)
	}
	if got := r.Header.Values("Cookie"); strings.Join(got, "|") != "theme=dark; tz=CET" {
		t.Errorf("Cookie %q, want only theme and tz", got)
	}
	for _, c := range r.Cookies() {
		if strings.EqualFold(c.Name, "qits-session") || strings.EqualFold(c.Name, "qits-device") {
			t.Errorf("platform cookie %s reached the handler", c.Name)
		}
	}
	for _, n := range []string{"X-Qits-User", "X-Forwarded-User", "X-Remote-User"} {
		if r.Header.Get(n) != "" {
			t.Errorf("%s reached the handler", n)
		}
	}
	if !strings.Contains(fmt.Sprint(checkExtra("Authorization")), "may not") {
		t.Error("ExtraHeaders accepted Authorization")
	}
}

// hostileCookies carry the value STOLEN in a platform cookie, spelled so a
// filter may miss it (eighth review).
var hostileCookies = []string{
	",qits-session=STOLEN",
	"theme=dark,qits-session=STOLEN",
	"qits-session =STOLEN",
	" qits-session=STOLEN",
	`"qits-session"=STOLEN`,
	"QITS-SESSION=STOLEN",
	"Qits-Device=STOLEN",
	"$Version=1; qits-session=STOLEN",
	"$Version=1, qits-session=STOLEN",
	"\tqits-session=STOLEN",
	"theme=dark;\tqits-session=STOLEN",
	"theme=dark;  qits-session=STOLEN",
	"theme=dark;qits-session=STOLEN",
	"\x00qits-session=STOLEN",
	"theme=dark; \x00qits-session=STOLEN",
	"\x80qits-session=STOLEN",
	"theme=dark; \x80qits-session=STOLEN",
	`theme="dark,qits-session=STOLEN"`,
	"theme=dark; qits-session=STOLEN; qits-device=STOLEN",
	"qits%2Dsession=STOLEN",
	"qits%2dsession=STOLEN",
	"qits.session=STOLEN",
	"qits_session=STOLEN",
	"QITS_DEVICE=STOLEN",
	"qits-session%00=STOLEN",
	"qits session=STOLEN",
}

func TestNoSpellingOfAPlatformCookieReachesTheHandler(t *testing.T) {
	h := startHostile(t, nil, nil)
	for _, cookie := range hostileCookies {
		before := len(h.seen)
		code := status(h.send(t, rawGet("/svc/api/public/x", "Cookie: "+cookie+"\r\n")))
		if code == 400 {
			continue
		}
		if code != 200 || len(h.seen) != before+1 {
			t.Fatalf("%q: answered %d", cookie, code)
		}
		r := h.seen[len(h.seen)-1]
		for _, name := range []string{"qits-session", "QITS-SESSION", "qits-device", "Qits-Device", "qits_session", "qits.session", "qits%2Dsession"} {
			if c, err := r.Cookie(name); err == nil {
				t.Errorf("%q: r.Cookie(%s) = %q", cookie, name, c.Value)
			}
		}
		if raw := strings.Join(r.Header.Values("Cookie"), "|"); strings.Contains(raw, "STOLEN") {
			t.Errorf("%q: the handler's Cookie header is %q", cookie, raw)
		}
	}
	before := len(h.seen)
	h.send(t, rawGet("/svc/api/public/x", "Cookie: theme=dark;  tz=CET; a=\"q\"; $x=1; b=c d; c=d; e.f=1; g%2Dh=1; i_j=2; "+
		"k="+strings.Repeat("v", maxCookieValue+1)+"; "+strings.Repeat("n", maxCookieName+1)+"=1\r\n"))
	if got := h.seen[before].Header.Values("Cookie"); strings.Join(got, "|") != `theme=dark; a="q"; c=d; i_j=2` {
		t.Errorf("Cookie %q, want only the pairs that parse, written anew", got)
	}
	before = len(h.seen)
	h.send(t, rawGet("/svc/api/public/x", "Cookie: "+strings.Repeat("a=b; ", maxCookiePairs)+"c=d\r\n"))
	if got := h.seen[before].Header.Values("Cookie"); len(got) != 0 {
		t.Errorf("too many pairs: Cookie %q", got)
	}
}

func checkExtra(n string) error { _, err := checkExtraHeaders([]string{n}); return err }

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
	warned := h.logged.signalOn("refused streams from public-ingress")
	var held []net.Conn
	for range 2 {
		st, _ := h.ys.OpenStream()
		defer st.Close()
		_, _ = io.WriteString(st, rawGet("/svc/api/public/x"))
		held = append(held, st)
	}
	time.Sleep(100 * time.Millisecond) // both in the handler
	if !h.reset(t, rawGet("/svc/api/public/x")) {
		t.Fatal("a third stream over a cap of 2 was not reset")
	}
	select {
	case <-warned:
	case <-time.After(3 * time.Second):
		t.Fatal("no WARN")
	}
	log := h.logged.String()
	if !strings.Contains(log, "level=WARN") || !strings.Contains(log, "active=2") || !strings.Contains(log, "refused=1") {
		t.Fatalf("log %q", log)
	}
	_ = held
}

// Fifth review: there is no rate cap in the client. One shared by all users
// let one anonymous address that sends quick requests get everyone's streams
// refused; qits-public limits each address.
func TestQuickRequestsAreNeverRefused(t *testing.T) {
	h := startHostile(t, nil, nil)
	var served atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				if status(h.send(t, rawGet("/svc/api/public/x"))) == 200 {
					served.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if n := served.Load(); n != 400 {
		t.Fatalf("%d of 400 quick requests served", n)
	}
}

// Review note: nothing waits for a slot. A stream over the cap is reset at
// once (qits-public answers that request 502), and a burst over the cap
// delays no stream behind it (no head-of-line blocking).
func TestABurstOverTheCapDelaysNobody(t *testing.T) {
	release := make(chan struct{})
	h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/svc/api/public/held" {
			<-release
		}
		_, _ = io.WriteString(w, "ok")
	}), func(o *Options) { o.MaxStreams = 1 })
	st, _ := h.ys.OpenStream()
	defer st.Close()
	_, _ = io.WriteString(st, rawGet("/svc/api/public/held"))
	time.Sleep(100 * time.Millisecond)
	var wg sync.WaitGroup
	var notReset atomic.Int32
	start := time.Now()
	for range 10 { // 10 × the cap
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !h.reset(t, rawGet("/svc/api/public/x")) {
				notReset.Add(1)
			}
		}()
	}
	wg.Wait()
	if n := notReset.Load(); n != 0 {
		t.Fatalf("%d streams over the cap were not reset", n)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("10 refusals took %v", d)
	}
	// The held request ends; qits-public reads its answer and closes the
	// stream, as it does for every request.
	close(release)
	_ = st.SetDeadline(time.Now().Add(3 * time.Second))
	if res, err := http.ReadResponse(bufio.NewReader(st), nil); err != nil || res.StatusCode != 200 {
		t.Fatalf("the held request: %v %v", res, err)
	}
	_ = st.Close()
	h.slotsBack(t)
	begin := time.Now()
	if s := status(h.send(t, rawGet("/svc/api/public/x"))); s != 200 {
		t.Fatalf("after the burst: %d", s)
	}
	if d := time.Since(begin); d > 300*time.Millisecond {
		t.Fatalf("the stream after the burst waited %v", d)
	}
}

func TestNoBoundCanBeTurnedOff(t *testing.T) {
	base := func() Options {
		return Options{Prefixes: []string{"/svc"}, Handler: http.NotFoundHandler(), Workload: workload{}, Address: "h:1"}
	}
	for name, tune := range map[string]func(*Options){
		"MaxHeaderBytes": func(o *Options) { o.MaxHeaderBytes = -1 },
		"MaxBodyBytes":   func(o *Options) { o.MaxBodyBytes = -1 },
		"HeaderTimeout":  func(o *Options) { o.HeaderTimeout = -1 },
		"BodyTimeout":    func(o *Options) { o.BodyTimeout = -1 },
		"IdleTimeout":    func(o *Options) { o.IdleTimeout = -1 },
		"MaxStreams":     func(o *Options) { o.MaxStreams = -1 },
		"prefix /":       func(o *Options) { o.Prefixes = []string{"/"} },
		"prefix dots":    func(o *Options) { o.Prefixes = []string{"/a/../b"} },
		"prefix upper":   func(o *Options) { o.Prefixes = []string{"/A"} },
		"prefix slash":   func(o *Options) { o.Prefixes = []string{"/a/"} },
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

// qits-3523 review: a chunk size that is not plain hex, or one past the
// bound, never gives the handler more than MaxBodyBytes or a clean body.
func TestAChunkSizeThatIsNotPlainHexGetsNoBody(t *testing.T) {
	type read struct {
		n   int
		err error
	}
	reads := make(chan read, 16)
	h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		reads <- read{len(b), err}
	}), func(o *Options) { o.MaxBodyBytes = 1024; o.BodyTimeout = 300 * time.Millisecond })
	// net/http's chunked reader takes hex digits only and refuses more than
	// 16; a valid huge size waits for bytes that never come, and MaxBytesReader
	// counts the bytes read, not the size announced.
	for _, size := range []string{"-1", "+5", "7fffffffffffffff", " 5", "", "10000000000000000", "0x5"} {
		raw := "POST /svc/api/public/x HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n" +
			size + "\r\nabcde\r\n0\r\n\r\n"
		h.send(t, raw)
		select {
		case r := <-reads:
			if r.err == nil || r.n > 1024 {
				t.Errorf("size %q: the handler read %d bytes, error %v", size, r.n, r.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("size %q: the handler never ran", size)
		}
	}
}

// startShared runs a claimer against f with the given caps; the handler holds
// every request until the test ends and counts them.
func startShared(t *testing.T, f *fakePublic, p *pki, maxStreams int, calls *atomic.Int32) {
	t.Helper()
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		cl, err := newClaimer(Options{Prefixes: []string{"/svc/api/public"},
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				<-release
			}),
			Workload: workload{p.leaf(t, nil, "application:svc")}, Roots: p.pool,
			Address: f.addr, ServerName: ingressName, MaxStreams: maxStreams,
			ReleaseGrace: 10 * time.Millisecond, DrainTimeout: 10 * time.Millisecond,
			Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err == nil {
			cl.run(ctx)
		}
		close(done)
	}()
	t.Cleanup(func() {
		close(release)
		cancel()
		<-done
	})
}

// A goaway that makes the client dial again gives the host no second
// stream cap.
func TestTheStreamCapIsSharedByEverySession(t *testing.T) {
	p := newPKI(t)
	f := newFakePublic(t, p, "127.0.0.1", "0")
	var calls atomic.Int32
	startShared(t, f, p, 2, &calls)
	eventually(t, "the first claim", func() bool { return len(f.granted()) == 1 })
	f.goawayKeepGranting()
	eventually(t, "a second session", func() bool { return len(f.granted()) == 2 })
	s := f.granted()
	for range 2 {
		st, err := s[0].ys.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		_, _ = io.WriteString(st, rawGet("/svc/api/public/x"))
	}
	eventually(t, "both in the handler", func() bool { return calls.Load() == 2 })
	st, err := s[1].ys.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, _ = io.WriteString(st, rawGet("/svc/api/public/x"))
	time.Sleep(300 * time.Millisecond)
	if n := calls.Load(); n != 2 {
		t.Fatalf("%d requests reached the handler over a shared cap of 2", n)
	}
}

// A host that answers every claim with goaway cannot make the client spin
// or pile up sessions.
func TestGoawayRedialsBackOffAndAtMostTwoSessionsLive(t *testing.T) {
	p := newPKI(t)
	f := newFakePublic(t, p, "127.0.0.1", "0")
	f.goawayOnClaim.Store(true)
	var calls atomic.Int32
	startShared(t, f, p, 0, &calls)
	time.Sleep(2500 * time.Millisecond)
	// 0, 0.5, 1.5 s: three dials; without a backoff, hundreds.
	if n := f.claims.Load(); n < 2 || n > 4 {
		t.Fatalf("%d claims in 2.5 s", n)
	}
	eventually(t, "at most two live sessions", func() bool { return f.live() <= MaxSessions })
}

// Second review (qits-3523): a host that floods ping requests while it
// stops reading. yamux starts a goroutine per ping; LimitSession ends the
// session first.
func TestAPingFloodEndsTheSession(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	hostSide := make(chan net.Conn, 1)
	go func() { c, _ := ln.Accept(); hostSide <- c }()
	cc, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	ys, err := yamux.Client(LimitSession(cc, Limits{}), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ys.Close()
	h := <-hostSide
	defer h.Close()
	g0 := runtime.NumGoroutine()
	frame := make([]byte, 12)
	frame[1] = yamuxTypePing
	binary.BigEndian.PutUint16(frame[2:], yamuxFlagSYN)
	batch := make([]byte, 0, 12*4096)
	for i := range 4096 {
		binary.BigEndian.PutUint32(frame[8:], uint32(i))
		batch = append(batch, frame...)
	}
	_ = h.SetWriteDeadline(time.Now().Add(time.Second))
	for {
		if _, err := h.Write(batch); err != nil {
			break
		}
	}
	eventually(t, "the session closed", ys.IsClosed)
	if g := runtime.NumGoroutine(); g > g0+DefaultPingBurst+10 {
		t.Fatalf("goroutines %d -> %d", g0, g)
	}
}

func TestPingsWithinTheLimitPass(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	client, err := yamux.Client(LimitSession(a, Limits{}), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := yamux.Server(b, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	for range DefaultPingBurst {
		if _, err := server.Ping(); err != nil {
			t.Fatal(err)
		}
	}
	if client.IsClosed() {
		t.Fatal("pings within the burst closed the session")
	}
}

// Refused streams the host keeps writing to must not pile up, and must not
// end the session either (fourth review): they are reset at once, the
// served request answers.
func TestRefusedStreamsCannotPileUp(t *testing.T) {
	release := make(chan struct{})
	h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		_, _ = io.WriteString(w, "ok")
	}), func(o *Options) { o.MaxStreams = 1 })
	st0, _ := h.ys.OpenStream()
	defer st0.Close()
	_, _ = io.WriteString(st0, rawGet("/svc/api/public/x"))
	chunk := make([]byte, 64<<10)
	for i := 0; i < 40 && !h.ys.IsClosed(); i++ {
		st, err := h.ys.OpenStream()
		if err != nil {
			break
		}
		_ = st.SetWriteDeadline(time.Now().Add(300 * time.Millisecond))
		for range 8 {
			if _, err := st.Write(chunk); err != nil {
				break
			}
		}
	}
	if h.ys.IsClosed() {
		t.Fatal("the session ended")
	}
	close(release)
	res, err := http.ReadResponse(bufio.NewReader(st0), nil)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("the served request: %v %v", res, err)
	}
}

// Fifth review: every served stream and the control stream keep a full
// window of their own, whatever streams nobody serves send. Those are
// reset at once and hold nothing.
func TestServedStreamsKeepTheirWindowWhateverOthersHold(t *testing.T) {
	release := make(chan struct{})
	h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release // never reads the body: a slow upload
		_, _ = io.WriteString(w, "ok")
	}), func(o *Options) { o.MaxStreams = 4 })
	head := "POST /svc/api/public/x HTTP/1.1\r\nHost: x\r\nContent-Length: 1000000\r\n\r\n"
	full := make([]byte, 256<<10-len(head))
	var served []*yamux.Stream
	for range 4 {
		st, err := h.ys.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		_ = st.SetWriteDeadline(time.Now().Add(3 * time.Second))
		_, _ = io.WriteString(st, head)
		served = append(served, st)
	}
	time.Sleep(200 * time.Millisecond) // admitted by now
	// Streams nobody serves (refused over the cap, or waiting) try to fill
	// far more than the shared bound.
	for range 40 {
		st, err := h.ys.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		_ = st.SetWriteDeadline(time.Now().Add(300 * time.Millisecond))
		_, err = st.Write(full)
		if err == nil {
			_ = st.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
			_, _ = io.Copy(io.Discard, st)
		}
	}
	for i, st := range served {
		if _, err := st.Write(full); err != nil {
			t.Fatalf("served stream %d lost its window: %v", i, err)
		}
	}
	// A stream over the cap is reset at once.
	if !h.reset(t, head) {
		t.Fatal("a stream over the cap was not reset")
	}

	// The control stream still takes a large line.
	said := h.logged.signalOn("revoked public prefixes")
	h.control(`{"op":"revoked","prefixes":["` + strings.Repeat("p", 60000) + `"]}` + "\n")
	select {
	case <-said:
	case <-time.After(3 * time.Second):
		t.Fatal("the control stream took no line")
	}
	if h.ys.IsClosed() {
		t.Fatal("the session ended")
	}
	close(release)
	for i, st := range served {
		res, err := http.ReadResponse(bufio.NewReader(st), nil)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("served stream %d: %v %v", i, res, err)
		}
	}
}

// A body nobody reads after a 404 still has the body deadline: the handler
// ends, and the slot comes back when the stream ends. A host that keeps
// writing to the closed stream holds it only until yamux's close timeout
// resets it.
func TestABodyAfterA404HasTheBodyDeadline(t *testing.T) {
	h := startHostile(t, nil, func(o *Options) {
		o.MaxStreams = 1
		o.BodyTimeout = 200 * time.Millisecond
		o.IdleTimeout = 5 * time.Second
	})
	st, _ := h.ys.OpenStream()
	defer st.Close()
	_, _ = io.WriteString(st, "POST /elsewhere HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n100000\r\n")
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
				_, _ = st.Write([]byte("a"))
			}
		}
	}()
	deadline := time.Now().Add(streamCloseTimeout + 3*time.Second)
	for status(h.send(t, rawGet("/svc/api/public/x"))) != 200 {
		if time.Now().After(deadline) {
			t.Fatal("never: a fresh request served")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A host that reads the answer one byte at a time holds no handler past the
// write deadline: no progress for WriteTimeout ends the write.
func TestASlowReaderIsCut(t *testing.T) {
	done := make(chan error, 1)
	h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 64<<10)
		for {
			if _, err := w.Write(buf); err != nil {
				done <- err
				return
			}
		}
	}), func(o *Options) { o.WriteTimeout = 300 * time.Millisecond; o.IdleTimeout = time.Minute })
	st, _ := h.ys.OpenStream()
	defer st.Close()
	_, _ = io.WriteString(st, rawGet("/svc/api/public/x"))
	go func() {
		one := make([]byte, 1)
		for {
			if _, err := st.Read(one); err != nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler kept writing to a slow reader")
	}
}

// After refused, the control reader ends even when the host keeps sending
// lines; revoked lines are logged within bounds.
func TestTheControlReaderEndsAndRevokedLogsAreBounded(t *testing.T) {
	p := newPKI(t)
	port := scriptedTask(t, p, true, func(ys *yamux.Session, ctl net.Conn, _ *bufio.Scanner) {
		_, _ = io.WriteString(ctl, `{"op":"refused","reason":"x","prefix":"/p"}`+"\n")
		for range 50 {
			_, _ = io.WriteString(ctl, `{"op":"noise"}`+"\n")
		}
		time.Sleep(time.Second)
	})
	c := scriptedClaimer(t, p, port, nil, io.Discard)
	_, _ = c.session(context.Background(), c.log, func() {})
	eventually(t, "no control reader left", func() bool {
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		return !strings.Contains(string(buf[:n]), "publicclaim.(*claimer).session.func")
	})

	p2 := newPKI(t)
	big := strings.Repeat("a", 60000)
	port2 := scriptedTask(t, p2, true, func(ys *yamux.Session, ctl net.Conn, _ *bufio.Scanner) {
		_, _ = io.WriteString(ctl, `{"op":"claimed"}`+"\n")
		for range 500 {
			_, _ = io.WriteString(ctl, `{"op":"revoked","prefixes":["`+big+`"]}`+"\n")
		}
		_ = ys.Close()
	})
	logged := &lockedBuffer{}
	c2 := scriptedClaimer(t, p2, port2, nil, logged)
	_, _ = c2.session(context.Background(), c2.log, func() {})
	if n := len(logged.String()); n > 16<<10 {
		t.Fatalf("500 revoked lines wrote %d bytes of log", n)
	}
}

// Data that is read returns its window and never counts against the bound.
func TestDataThatIsReadDoesNotCount(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	client, err := yamux.Client(LimitSession(a, Limits{MaxOpen: 4}), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := yamux.Server(b, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	go func() {
		for {
			st, err := client.AcceptStream()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, st); _ = st.Close() }()
		}
	}()
	chunk := make([]byte, 64<<10)
	for range 20 {
		st, err := server.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		for range 8 { // 512 KiB a stream, 10 MiB in all
			if _, err := st.Write(chunk); err != nil {
				t.Fatal(err)
			}
		}
		_ = st.Close()
	}
	if client.IsClosed() {
		t.Fatal("streams that ended counted against MaxOpen")
	}
}

// Fourth review: a session that drops says why.
func TestADroppedSessionSaysWhy(t *testing.T) {
	h := startHostile(t, nil, nil)
	said := h.logged.signalOn("faster than allowed")
	for range 60 {
		go func() { _, _ = h.ys.Ping() }()
	}
	select {
	case <-said:
	case <-time.After(5 * time.Second):
		t.Fatalf("no reason logged:\n%s", h.logged.String())
	}
}

// Ninth review: the body bound counts the bytes the handler reads, so a
// compressed body would pass it and grow past it in a server that
// decompresses. Any Content-Encoding but identity is refused with 415, and
// the header never reaches the handler.
func TestACompressedBodyIsRefused(t *testing.T) {
	seen := make(chan http.Header, 16)
	h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		seen <- r.Header.Clone()
	}), nil)
	for _, encoding := range []string{"gzip", "GZIP", "deflate", "br", "zstd", "identity, gzip", "x-gzip", "compress"} {
		req := "POST /svc/api/public/x HTTP/1.1\r\nHost: x\r\nContent-Encoding: " + encoding +
			"\r\nContent-Length: 2\r\n\r\nab"
		if got := status(h.send(t, req)); got != 415 {
			t.Errorf("Content-Encoding %q answered %d, want 415", encoding, got)
		}
	}
	twice := "POST /svc/api/public/x HTTP/1.1\r\nHost: x\r\nContent-Encoding: identity\r\n" +
		"Content-Encoding: gzip\r\nContent-Length: 2\r\n\r\nab"
	if got := status(h.send(t, twice)); got != 415 {
		t.Errorf("a second Content-Encoding line answered %d, want 415", got)
	}
	select {
	case got := <-seen:
		t.Fatalf("a compressed body reached the handler: %v", got)
	default:
	}
	for _, encoding := range []string{"", "identity", "Identity"} {
		req := "POST /svc/api/public/x HTTP/1.1\r\nHost: x\r\n"
		if encoding != "" {
			req += "Content-Encoding: " + encoding + "\r\n"
		}
		req += "Content-Length: 2\r\n\r\nab"
		if got := status(h.send(t, req)); got != 200 {
			t.Errorf("Content-Encoding %q answered %d, want 200", encoding, got)
		}
		select {
		case got := <-seen:
			if got.Get("Content-Encoding") != "" {
				t.Errorf("Content-Encoding reached the handler: %v", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("Content-Encoding %q: the handler never ran", encoding)
		}
	}
}

// A service whose auth.SessionGate reads another cookie name (CookieName)
// names it in Options.PlatformCookies; it is dropped like qits-session
// (tenth review, D).
// Eleventh review: idp's device cookie is __Host-qits-device since qits-3523.
func TestTheHostOnlyDeviceCookieNeverReachesTheHandler(t *testing.T) {
	h := startHostile(t, nil, nil)
	for _, cookie := range []string{"__Host-qits-device=STOLEN", "theme=dark; __HOST-QITS-DEVICE=STOLEN"} {
		before := len(h.seen)
		if code := status(h.send(t, rawGet("/svc/api/public/x", "Cookie: "+cookie+"\r\n"))); code != 200 {
			t.Fatalf("%q: answered %d", cookie, code)
		}
		if raw := strings.Join(h.seen[before].Header.Values("Cookie"), "|"); strings.Contains(raw, "STOLEN") {
			t.Errorf("%q: the handler's Cookie header is %q", cookie, raw)
		}
	}
}

func TestAConfiguredSessionCookieNeverReachesTheHandler(t *testing.T) {
	h := startHostile(t, nil, func(o *Options) { o.PlatformCookies = []string{"qits-sid"} })
	for _, cookie := range []string{"qits-sid=STOLEN", "theme=dark; QITS-SID=STOLEN", "qits_sid=STOLEN"} {
		before := len(h.seen)
		if code := status(h.send(t, rawGet("/svc/api/public/x", "Cookie: "+cookie+"\r\n"))); code != 200 {
			t.Fatalf("%q: answered %d", cookie, code)
		}
		if raw := strings.Join(h.seen[before].Header.Values("Cookie"), "|"); strings.Contains(raw, "STOLEN") {
			t.Errorf("%q: the handler's Cookie header is %q", cookie, raw)
		}
	}
	for _, bad := range []string{"", "qits sid", "a=b", strings.Repeat("n", maxCookieName+1)} {
		if _, err := newClaimer(Options{PlatformCookies: []string{bad}}); err == nil || !strings.Contains(err.Error(), "PlatformCookies") {
			t.Errorf("PlatformCookies %q: %v, want refused", bad, err)
		}
	}
}

// qits-6155: BodyTimeout must not cancel r.Context() while streaming a
// response to a bodyless GET longer than BodyTimeout.
func TestBodylessGetStreamingPastBodyTimeoutCompletes(t *testing.T) {
	const (
		bodyTimeout = 150 * time.Millisecond
		chunks      = 5
		chunkPause  = 80 * time.Millisecond // total ~400ms > bodyTimeout
		chunkBody   = "chunk-data\n"
	)
	ctxErrCh := make(chan error, 1)
	h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		w.WriteHeader(http.StatusOK)
		for range chunks {
			select {
			case <-r.Context().Done():
				ctxErrCh <- r.Context().Err()
				return
			case <-time.After(chunkPause):
			}
			if _, err := io.WriteString(w, chunkBody); err != nil {
				ctxErrCh <- err
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		ctxErrCh <- r.Context().Err()
	}), func(o *Options) { o.BodyTimeout = bodyTimeout })

	st, err := h.ys.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(st, rawGet("/svc/api/public/download")); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(st), nil)
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", res.StatusCode)
	}
	want := strings.Repeat(chunkBody, chunks)
	if string(body) != want {
		t.Fatalf("body %q, want %q", string(body), want)
	}
	select {
	case err := <-ctxErrCh:
		if err != nil {
			t.Fatalf("handler context error: %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not finish")
	}
}

// qits-6155: A POST whose body is fully read — either by exact Content-Length
// without a trailing EOF read (e.g. json.NewDecoder / io.ReadFull) or via
// chunked Transfer-Encoding read to io.EOF — clears the read deadline so a
// subsequent streaming response longer than BodyTimeout completes HTTP 200.
func TestPostStreamingPastBodyTimeoutAfterFullReadCompletes(t *testing.T) {
	const (
		bodyTimeout = 150 * time.Millisecond
		chunks      = 5
		chunkPause  = 80 * time.Millisecond
		chunkBody   = "reply-chunk\n"
	)
	streamReply := func(w http.ResponseWriter, r *http.Request, ctxErrCh chan<- error) {
		flusher, _ := w.(http.Flusher)
		w.WriteHeader(http.StatusOK)
		for range chunks {
			select {
			case <-r.Context().Done():
				ctxErrCh <- r.Context().Err()
				return
			case <-time.After(chunkPause):
			}
			if _, err := io.WriteString(w, chunkBody); err != nil {
				ctxErrCh <- err
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		ctxErrCh <- r.Context().Err()
	}

	t.Run("ContentLengthExactRead", func(t *testing.T) {
		ctxErrCh := make(chan error, 1)
		gotReqBody := make(chan string, 1)
		h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Exact Content-Length read without a trailing EOF read or Close.
			buf := make([]byte, r.ContentLength)
			if _, err := io.ReadFull(r.Body, buf); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				ctxErrCh <- err
				return
			}
			gotReqBody <- string(buf)
			streamReply(w, r, ctxErrCh)
		}), func(o *Options) { o.BodyTimeout = bodyTimeout })

		st, err := h.ys.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		_ = st.SetDeadline(time.Now().Add(5 * time.Second))
		payload := `{"action":"stream"}`
		raw := fmt.Sprintf("POST /svc/api/public/post-cl HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(payload), payload)
		if _, err := io.WriteString(st, raw); err != nil {
			t.Fatal(err)
		}
		res, err := http.ReadResponse(bufio.NewReader(st), nil)
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if res.StatusCode != http.StatusOK {
			t.Fatalf("status %d, want 200", res.StatusCode)
		}
		if want := strings.Repeat(chunkBody, chunks); string(body) != want {
			t.Fatalf("body %q, want %q", string(body), want)
		}
		if got := <-gotReqBody; got != payload {
			t.Fatalf("request body %q, want %q", got, payload)
		}
		if err := <-ctxErrCh; err != nil {
			t.Fatalf("handler context error: %v, want nil", err)
		}
	})

	t.Run("ChunkedReadToEOF", func(t *testing.T) {
		ctxErrCh := make(chan error, 1)
		gotReqBody := make(chan string, 1)
		h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				ctxErrCh <- err
				return
			}
			gotReqBody <- string(b)
			streamReply(w, r, ctxErrCh)
		}), func(o *Options) { o.BodyTimeout = bodyTimeout })

		st, err := h.ys.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		_ = st.SetDeadline(time.Now().Add(5 * time.Second))
		raw := "POST /svc/api/public/post-chunked HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n" +
			"5\r\nhello\r\n6\r\n world\r\n0\r\n\r\n"
		if _, err := io.WriteString(st, raw); err != nil {
			t.Fatal(err)
		}
		res, err := http.ReadResponse(bufio.NewReader(st), nil)
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if res.StatusCode != http.StatusOK {
			t.Fatalf("status %d, want 200", res.StatusCode)
		}
		if want := strings.Repeat(chunkBody, chunks); string(body) != want {
			t.Fatalf("body %q, want %q", string(body), want)
		}
		if got := <-gotReqBody; got != "hello world" {
			t.Fatalf("request body %q, want %q", got, "hello world")
		}
		if err := <-ctxErrCh; err != nil {
			t.Fatalf("handler context error: %v, want nil", err)
		}
	})
}

// qits-6155: Client disconnect during a bodyless streaming response still
// cancels r.Context() promptly via net/http's background reader.
func TestClientDisconnectDuringBodylessStreamingCancelsContext(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan error, 1)
	h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "first-chunk\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		close(started)
		<-r.Context().Done()
		cancelled <- r.Context().Err()
	}), func(o *Options) {
		o.BodyTimeout = 10 * time.Second
		o.IdleTimeout = 10 * time.Second
	})

	st, err := h.ys.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	_ = st.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(st, rawGet("/svc/api/public/stream")); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(st)
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", res.StatusCode)
	}
	buf := make([]byte, len("first-chunk\n"))
	if _, err := io.ReadFull(res.Body, buf); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	<-started

	// Client disconnects abruptly.
	start := time.Now()
	_ = st.Close()

	select {
	case err := <-cancelled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("context error %v, want context.Canceled", err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("context cancellation took %v, want prompt cancellation", d)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("r.Context() was not cancelled after client disconnect")
	}
}

// qits-6155: A stalled request body ignored by a handler still hits BodyTimeout
// during net/http cleanup because guard does not clear ReadDeadline in a defer.
func TestUnreadStalledBodyIgnoredByHandlerStillCutsAtBodyTimeout(t *testing.T) {
	h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Intentionally ignore r.Body and respond immediately.
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ignored")
	}), func(o *Options) {
		o.MaxStreams = 1
		o.BodyTimeout = 200 * time.Millisecond
		o.IdleTimeout = 5 * time.Second
	})

	st, err := h.ys.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, _ = io.WriteString(st, "POST /svc/api/public/x HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\nab")

	// Response arrives immediately, while finishRequest() stays blocked in
	// w.reqBody.Close() draining the remaining 98 bytes. With BodyTimeout still
	// armed, the server cuts and closes the stream around 200ms rather than
	// waiting for IdleTimeout (5s).
	br := bufio.NewReader(st)
	_ = st.SetReadDeadline(time.Now().Add(2 * time.Second))
	res, err := http.ReadResponse(br, nil)
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("response: %v %v", res, err)
	}
	if _, err := io.ReadAll(res.Body); err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	_ = st.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
	_, err = io.Copy(io.Discard, br)
	if err != nil && !errors.Is(err, io.EOF) && isTimeout(err) {
		t.Fatalf("stream stayed open past BodyTimeout: %v", err)
	}
}
