package publicclaim

import (
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

func r5frame(typ byte, flags uint16, id, length uint32, data []byte) []byte {
	h := make([]byte, 12, 12+len(data))
	h[1] = typ
	binary.BigEndian.PutUint16(h[2:], flags)
	binary.BigEndian.PutUint32(h[4:], id)
	binary.BigEndian.PutUint32(h[8:], length)
	return append(h, data...)
}

// rig: the real client composition (limiter, yamux with the session's
// config, listener with the gate, the guarded http.Server) over loopback
// TCP; the host side is raw.
type r5rig struct {
	lc   *limited
	ys   *yamux.Session
	host net.Conn
	srv  *http.Server
}

func newR5Rig(t *testing.T, smallBuffers bool, writeTimeout time.Duration) *r5rig {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	acc := make(chan net.Conn, 1)
	go func() { c, _ := ln.Accept(); acc <- c }()
	cc, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	hc := <-acc
	if smallBuffers {
		_ = cc.(*net.TCPConn).SetWriteBuffer(4096)
		_ = hc.(*net.TCPConn).SetReadBuffer(4096)
	}
	c, err := newClaimer(Options{Prefixes: []string{"/svc"}, Handler: http.NotFoundHandler(),
		Workload: workload{}, Address: "x:1", Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.StreamCloseTimeout = streamCloseTimeout
	cfg.AcceptBacklog = maxOpenStreams(c.opts.MaxStreams)
	lc := newLimited(cc, Limits{WriteTimeout: writeTimeout})
	ys, err := yamux.Client(lc, cfg)
	if err != nil {
		t.Fatal(err)
	}
	l := newListener(ys, c.gate, c.opts.IdleTimeout, maxOpenStreams(c.opts.MaxStreams), lc)
	srv := c.server(slog.New(slog.NewTextHandler(io.Discard, nil)))
	go func() { _ = srv.Serve(l) }()
	r := &r5rig{lc: lc, ys: ys, host: hc, srv: srv}
	t.Cleanup(func() { _ = srv.Close(); _ = ys.Close(); _ = hc.Close() })
	return r
}

func (r *r5rig) state() (int64, int, int) {
	r.lc.mu.Lock()
	defer r.lc.mu.Unlock()
	return r.lc.buffered, len(r.lc.streams), len(r.lc.resets)
}

// Fifth review (the reviewer's reproduction, with assertions): a host that
// stops reading, fills the shared bound once, then sends 13-byte SYN+data
// frames on fresh ids. Each is a reset; they wait in a bounded queue for the
// one flusher, and past the bound the session ends. Before: one goroutine
// and one queue entry per frame, millions of each.
func TestAResetFloodFromAHostThatDoesNotReadIsBounded(t *testing.T) {
	r := newR5Rig(t, true, time.Second)
	id := uint32(2)
	// 64 streams hold the gate with an unfinished request head.
	head := []byte("GET /svc/x HTTP/1.1\r\n")
	for i := 0; i < 64; i++ {
		_, _ = r.host.Write(r5frame(yamuxTypeData, yamuxFlagSYN, id, uint32(len(head)), head))
		id += 2
	}
	time.Sleep(200 * time.Millisecond)
	// 16 more, each a full window in its SYN frame: refused, still counted.
	body := make([]byte, yamuxWindow)
	for i := 0; i < 16; i++ {
		_, _ = r.host.Write(r5frame(yamuxTypeData, yamuxFlagSYN, id, uint32(len(body)), body))
		id += 2
	}
	time.Sleep(200 * time.Millisecond)
	b, n, _ := r.state()
	t.Logf("after fill: buffered=%d (max %d) tracked=%d", b, 16*yamuxWindow, n)
	g0 := runtime.NumGoroutine()
	var ms0 runtime.MemStats
	runtime.ReadMemStats(&ms0)
	// Flood: 1-byte SYN data frames, in batches.
	const batch = 4096
	buf := make([]byte, 0, batch*13)
	start := time.Now()
	sent := 0
	for time.Since(start) < 3*time.Second {
		buf = buf[:0]
		for i := 0; i < batch; i++ {
			buf = append(buf, r5frame(yamuxTypeData, yamuxFlagSYN, id, 1, []byte{'x'})...)
			id += 2
		}
		if _, err := r.host.Write(buf); err != nil {
			t.Logf("host write: %v", err)
			break
		}
		sent += batch
	}
	time.Sleep(300 * time.Millisecond)
	var ms1 runtime.MemStats
	runtime.ReadMemStats(&ms1)
	b, n, q := r.state()
	t.Logf("flood frames sent=%d in %v; goroutines %d -> %d; queued resets=%d; resetN=%d; heap %d MiB -> %d MiB (sys %d MiB); buffered=%d tracked=%d",
		sent, time.Since(start).Round(time.Millisecond), g0, runtime.NumGoroutine(), q, r.lc.ResetsOverBound(),
		ms0.HeapAlloc>>20, ms1.HeapAlloc>>20, ms1.Sys>>20, b, n)
	if g := runtime.NumGoroutine(); g > g0+50 {
		t.Fatalf("goroutines %d -> %d", g0, g)
	}
	if q > maxWaitingResets {
		t.Fatalf("%d resets wait, more than %d", q, maxWaitingResets)
	}
	if int64(ms1.HeapAlloc)-int64(ms0.HeapAlloc) > 64<<20 {
		t.Fatalf("heap %d MiB -> %d MiB", ms0.HeapAlloc>>20, ms1.HeapAlloc>>20)
	}
	// Ended on the proof that the host does not read: a write with no
	// progress for the write timeout.
	eventually(t, "the session ended", r.ys.IsClosed)
	if !errors.Is(r.lc.Err(), ErrPeerNotReading) {
		t.Fatalf("the session ended on %v", r.lc.Err())
	}
}

// Review note: many anonymous streams over the bound at once while the
// host is only slow (it pauses, for less than the write timeout) must not
// end the session: past the queue, resets are dropped (each stream stays
// until its own timeout). Before, 257 waiting resets ended it.
func TestManyResetsAtOnceForASlowHostKeepTheSession(t *testing.T) {
	r := newR5Rig(t, true, 10*time.Second)
	id := uint32(2)
	head := []byte("GET /svc/x HTTP/1.1\r\n")
	for i := 0; i < 64; i++ {
		_, _ = r.host.Write(r5frame(yamuxTypeData, yamuxFlagSYN, id, uint32(len(head)), head))
		id += 2
	}
	time.Sleep(200 * time.Millisecond)
	body := make([]byte, yamuxWindow)
	for i := 0; i < 16; i++ {
		_, _ = r.host.Write(r5frame(yamuxTypeData, yamuxFlagSYN, id, uint32(len(body)), body))
		id += 2
	}
	time.Sleep(200 * time.Millisecond)
	buf := make([]byte, 0, 4096*13)
	for i := 0; i < 4096; i++ {
		buf = append(buf, r5frame(yamuxTypeData, yamuxFlagSYN, id, 1, []byte{'x'})...)
		id += 2
	}
	_ = r.host.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, _ = r.host.Write(buf)
	time.Sleep(time.Second)
	if r.ys.IsClosed() {
		t.Fatalf("the session ended for a host that paused: %v", r.lc.Err())
	}
	_, _, q := r.state()
	if q > maxWaitingResets {
		t.Fatalf("%d resets wait", q)
	}
	// Now the host reads again: the session works on.
	go func() { _, _ = io.Copy(io.Discard, r.host) }()
	time.Sleep(500 * time.Millisecond)
	if r.ys.IsClosed() {
		t.Fatalf("the session ended: %v", r.lc.Err())
	}
}
