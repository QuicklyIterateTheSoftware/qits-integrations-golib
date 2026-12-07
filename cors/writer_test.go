package cors

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTheFirstWriteCarriesTheRule(t *testing.T) {
	r := httptest.NewRequest("GET", "/x", nil)
	r.Header.Set("Origin", "https://ci.qits.example.test")
	rec := serve(t, r, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("body"))
		// A header set after the head is written changes nothing.
		w.Header().Set(AllowOrigin, "*")
	})
	if rec.Body.String() != "body" || rec.Result().Header.Get(AllowOrigin) != "https://ci.qits.example.test" {
		t.Fatalf("body %q headers %v", rec.Body.String(), rec.Result().Header)
	}
}

func TestAFlushCarriesTheRuleAndReachesTheClient(t *testing.T) {
	r := httptest.NewRequest("GET", "/events", nil)
	r.Header.Set("Origin", "https://ci.qits.example.test")
	rec := serve(t, r, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
	})
	if !rec.Flushed || rec.Header().Get(AllowOrigin) != "https://ci.qits.example.test" {
		t.Fatalf("flushed %v headers %v", rec.Flushed, rec.Header())
	}
}

func TestAHijackReachesTheConnection(t *testing.T) {
	srv := httptest.NewServer(Middleware(domain)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: test\r\nConnection: Upgrade\r\n\r\nhello")
		_ = buf.Flush()
	})))
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\nOrigin: https://example.test\r\nUpgrade: test\r\nConnection: Upgrade\r\n\r\n")
	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	// After a 101 the connection is the handler's: read what it wrote next.
	body := make([]byte, 5)
	_, _ = io.ReadFull(br, body)
	if res.StatusCode != http.StatusSwitchingProtocols || !strings.HasPrefix(string(body), "hello") {
		t.Fatalf("status %d body %q", res.StatusCode, body)
	}
	// The hijacked answer is the handler's own: no CORS on a WebSocket.
	if res.Header.Get(AllowOrigin) != "" {
		t.Fatalf("headers %v", res.Header)
	}
}

func TestUnwrapGivesTheRealWriter(t *testing.T) {
	rec := httptest.NewRecorder()
	w := &writer{ResponseWriter: rec, apply: func(http.Header) {}}
	if w.Unwrap() != rec {
		t.Fatal("Unwrap does not give the wrapped writer")
	}
}

func TestVaryIsAddedOnce(t *testing.T) {
	for _, existing := range []string{"origin", "Accept, Origin", "*"} {
		h := http.Header{"Vary": {existing}}
		vary(h, "Origin")
		if got := h.Values("Vary"); len(got) != 1 || got[0] != existing {
			t.Errorf("Vary %q became %v", existing, got)
		}
	}
}
