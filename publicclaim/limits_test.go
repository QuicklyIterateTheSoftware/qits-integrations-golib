package publicclaim

// One test per bound listed at the top of framelimit.go.

import (
	"bufio"
	"encoding/binary"
	"errors"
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

func r5frame(typ byte, flags uint16, id, length uint32, data []byte) []byte {
	h := make([]byte, 12, 12+len(data))
	h[1] = typ
	binary.BigEndian.PutUint16(h[2:], flags)
	binary.BigEndian.PutUint32(h[4:], id)
	binary.BigEndian.PutUint32(h[8:], length)
	return append(h, data...)
}

// rig: the real client composition (limiter with the gate, yamux with the
// session's config, listener, the guarded http.Server) over loopback TCP;
// the host side is raw.
type r5rig struct {
	lc   *limited
	ys   *yamux.Session
	host net.Conn
}

func newR5Rig(t *testing.T, writeTimeout time.Duration) *r5rig {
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
	_ = cc.(*net.TCPConn).SetWriteBuffer(4096)
	_ = hc.(*net.TCPConn).SetReadBuffer(4096)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	c, err := newClaimer(Options{Prefixes: []string{"/svc"}, Handler: http.NotFoundHandler(),
		Workload: workload{}, Address: "x:1", Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.StreamCloseTimeout = streamCloseTimeout
	cfg.AcceptBacklog = c.opts.MaxStreams
	lc := newLimited(cc, Limits{WriteTimeout: writeTimeout, MaxOpen: maxOpenStreams(c.opts.MaxStreams),
		Admit: c.gate.admit, Release: c.gate.done})
	ys, err := yamux.Client(lc, cfg)
	if err != nil {
		t.Fatal(err)
	}
	l := newListener(ys, c.gate, c.opts.IdleTimeout, lc)
	srv := c.server(quiet)
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close(); _ = ys.Close(); _ = hc.Close() })
	return &r5rig{lc: lc, ys: ys, host: hc}
}

func (r *r5rig) state() (tracked, queued int) {
	r.lc.mu.Lock()
	defer r.lc.mu.Unlock()
	return len(r.lc.streams), len(r.lc.resets)
}

// limiterPipe is a limiter alone: the test writes the host's frames to
// host and reads what yamux would get from out.
type limiterPipe struct {
	lc       *limited
	host     net.Conn
	out      chan []byte // frames passed to yamux
	fromHere *lockedBuffer
}

func newLimiterPipe(t *testing.T, l Limits) *limiterPipe {
	cc, hc := net.Pipe()
	lp := &limiterPipe{lc: newLimited(cc, l), host: hc, out: make(chan []byte, 1024), fromHere: &lockedBuffer{}}
	go func() {
		buf := make([]byte, 64<<10)
		for {
			n, err := lp.lc.Read(buf)
			if n > 0 {
				lp.out <- append([]byte(nil), buf[:n]...)
			}
			if err != nil {
				close(lp.out)
				return
			}
		}
	}()
	go func() { _, _ = io.Copy(lp.fromHere, hc) }()
	t.Cleanup(func() { _ = lp.lc.Close(); _ = hc.Close() })
	return lp
}

// passed collects what reached yamux within a moment.
func (lp *limiterPipe) passed() []byte {
	var all []byte
	for {
		select {
		case b, ok := <-lp.out:
			if !ok {
				return all
			}
			all = append(all, b...)
		case <-time.After(100 * time.Millisecond):
			return all
		}
	}
}

func resetsIn(b []byte) int {
	n := 0
	for i := 0; i+12 <= len(b); {
		flags := binary.BigEndian.Uint16(b[i+2:])
		if b[i+1] == yamuxTypeWindowUpd && flags&yamuxFlagRST != 0 {
			n++
		}
		l := 0
		if b[i+1] == yamuxTypeData {
			l = int(binary.BigEndian.Uint32(b[i+8:]))
		}
		i += 12 + l
	}
	return n
}

// Bound 2: a stream that is not admitted is reset at once. Its frames never
// reach yamux, it is not tracked, and qits-public gets exactly one RST.
func TestAStreamNotAdmittedIsResetAndHoldsNothing(t *testing.T) {
	lp := newLimiterPipe(t, Limits{Admit: func() bool { return false }})
	body := make([]byte, yamuxWindow)
	_, _ = lp.host.Write(r5frame(yamuxTypeData, yamuxFlagSYN, 2, uint32(len(body)), body))
	for range 3 {
		_, _ = lp.host.Write(r5frame(yamuxTypeData, 0, 2, uint32(len(body)), body))
	}
	_, _ = lp.host.Write(r5frame(yamuxTypeData, yamuxFlagFIN, 2, 10, body[:10]))
	if got := lp.passed(); len(got) != 0 {
		t.Fatalf("%d bytes of a refused stream reached yamux", len(got))
	}
	eventually(t, "one reset sent", func() bool { return resetsIn([]byte(lp.fromHere.String())) == 1 })
	time.Sleep(50 * time.Millisecond)
	if n := resetsIn([]byte(lp.fromHere.String())); n != 1 {
		t.Fatalf("%d resets for one stream", n)
	}
	lp.lc.mu.Lock()
	n := len(lp.lc.streams)
	lp.lc.mu.Unlock()
	if n != 0 || lp.lc.Refused() != 1 {
		t.Fatalf("tracked %d, refused %d", n, lp.lc.Refused())
	}
}

// Bound 4: a stream past MaxOpen ends the session at once.
func TestAStreamPastMaxOpenEndsTheSession(t *testing.T) {
	lp := newLimiterPipe(t, Limits{MaxOpen: 3})
	for id := uint32(2); id <= 6; id += 2 {
		_, _ = lp.host.Write(r5frame(yamuxTypeWindowUpd, yamuxFlagSYN, id, 0, nil))
	}
	if lp.lc.Err() != nil {
		t.Fatalf("3 streams: %v", lp.lc.Err())
	}
	// One ends (RST), so a new one fits.
	_, _ = lp.host.Write(r5frame(yamuxTypeWindowUpd, yamuxFlagRST, 2, 0, nil))
	_, _ = lp.host.Write(r5frame(yamuxTypeWindowUpd, yamuxFlagSYN, 8, 0, nil))
	if lp.lc.Err() != nil {
		t.Fatalf("after one ended: %v", lp.lc.Err())
	}
	_, _ = lp.host.Write(r5frame(yamuxTypeWindowUpd, yamuxFlagSYN, 10, 0, nil))
	eventually(t, "the session ended", func() bool { return errors.Is(lp.lc.Err(), ErrTooManyStreams) })
}

// Bound 4: a frame for a stream not tracked (never opened, or ended) is
// dropped.
func TestAFrameForAnUntrackedStreamIsDropped(t *testing.T) {
	lp := newLimiterPipe(t, Limits{})
	_, _ = lp.host.Write(r5frame(yamuxTypeData, 0, 4, 5, []byte("hello")))
	_, _ = lp.host.Write(r5frame(yamuxTypeWindowUpd, yamuxFlagSYN, 2, 0, nil))
	_, _ = lp.host.Write(r5frame(yamuxTypeWindowUpd, yamuxFlagRST, 2, 0, nil))
	_, _ = lp.host.Write(r5frame(yamuxTypeData, 0, 2, 5, []byte("hello")))
	if got := lp.passed(); len(got) != 24 {
		t.Fatalf("%d bytes reached yamux, want the SYN and the RST (24)", len(got))
	}
}

// Bound 2: the slot of a stream admitted but never handed on comes back
// when the connection closes.
func TestSlotsOfStreamsNeverHandedOnAreReleased(t *testing.T) {
	var admitted, released atomic.Int64
	lp := newLimiterPipe(t, Limits{Admit: func() bool { admitted.Add(1); return true },
		Release: func() { released.Add(1) }})
	_, _ = lp.host.Write(r5frame(yamuxTypeWindowUpd, yamuxFlagSYN, 2, 0, nil))
	_, _ = lp.host.Write(r5frame(yamuxTypeWindowUpd, yamuxFlagSYN, 4, 0, nil))
	_ = lp.passed()
	if !lp.lc.Handed(2) {
		t.Fatal("stream 2 was not held")
	}
	_ = lp.lc.Close()
	if admitted.Load() != 2 || released.Load() != 1 || lp.lc.Handed(4) {
		t.Fatalf("admitted %d released %d", admitted.Load(), released.Load())
	}
}

// Bound 4, review note: a burst of anonymous requests far over the cap,
// through a correct qits-public that reads each answer and closes each
// stream, never ends the session: only the surplus is refused (reset).
func TestABurstThroughACorrectHostNeverEndsTheSession(t *testing.T) {
	for _, n := range []int{10 * 2, 400} {
		h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(50 * time.Millisecond)
			_, _ = io.WriteString(w, "ok")
		}), func(o *Options) { o.MaxStreams = 2 })
		var ok, reset atomic.Int64
		var wg sync.WaitGroup
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				st, err := h.ys.OpenStream()
				if err != nil {
					t.Errorf("open: %v", err)
					return
				}
				defer st.Close()
				_ = st.SetDeadline(time.Now().Add(5 * time.Second))
				_, _ = io.WriteString(st, rawGet("/svc/api/public/x"))
				res, err := http.ReadResponse(bufio.NewReader(st), nil)
				switch {
				case err == nil && res.StatusCode == 200:
					ok.Add(1)
				case err != nil && errors.Is(err, yamux.ErrConnectionReset):
					reset.Add(1)
				default:
					t.Errorf("stream: %v %v", res, err)
				}
			}()
		}
		wg.Wait()
		t.Logf("burst of %d: 200=%d reset=%d", n, ok.Load(), reset.Load())
		if h.ys.IsClosed() || strings.Contains(h.logged.String(), "session error") {
			t.Fatalf("a burst of %d ended the session: %s", n, h.logged.String())
		}
		if ok.Load() < 2 {
			t.Fatalf("only %d served", ok.Load())
		}
		if s := status(h.send(t, rawGet("/svc/api/public/x"))); s != 200 {
			t.Fatalf("after the burst: %d", s)
		}
	}
}

// Bounds 5 and 6: a host that stops reading and floods SYN frames on fresh
// ids. Each is reset; at most 256 resets wait for the one flusher, no
// goroutine starts per frame, and the session ends only on the write
// deadline.
func TestAResetFloodFromAHostThatDoesNotReadIsBounded(t *testing.T) {
	r := newR5Rig(t, time.Second)
	id := uint32(2)
	// 64 streams hold every slot with an unfinished request head.
	head := []byte("GET /svc/x HTTP/1.1\r\n")
	for range 64 {
		_, _ = r.host.Write(r5frame(yamuxTypeData, yamuxFlagSYN, id, uint32(len(head)), head))
		id += 2
	}
	time.Sleep(200 * time.Millisecond)
	g0 := runtime.NumGoroutine()
	var ms0 runtime.MemStats
	runtime.ReadMemStats(&ms0)
	const batch = 4096
	buf := make([]byte, 0, batch*13)
	start := time.Now()
	sent := 0
	for time.Since(start) < 3*time.Second {
		buf = buf[:0]
		for range batch {
			buf = append(buf, r5frame(yamuxTypeData, yamuxFlagSYN, id, 1, []byte{'x'})...)
			id += 2
		}
		if _, err := r.host.Write(buf); err != nil {
			break
		}
		sent += batch
	}
	time.Sleep(300 * time.Millisecond)
	var ms1 runtime.MemStats
	runtime.ReadMemStats(&ms1)
	n, q := r.state()
	t.Logf("flood frames sent=%d; goroutines %d -> %d; queued resets=%d; refused=%d; heap %d MiB -> %d MiB; tracked=%d",
		sent, g0, runtime.NumGoroutine(), q, r.lc.Refused(), ms0.HeapAlloc>>20, ms1.HeapAlloc>>20, n)
	if g := runtime.NumGoroutine(); g > g0+50 {
		t.Fatalf("goroutines %d -> %d", g0, g)
	}
	if q > maxWaitingResets {
		t.Fatalf("%d resets wait, more than %d", q, maxWaitingResets)
	}
	if int64(ms1.HeapAlloc)-int64(ms0.HeapAlloc) > 64<<20 {
		t.Fatalf("heap %d MiB -> %d MiB", ms0.HeapAlloc>>20, ms1.HeapAlloc>>20)
	}
	eventually(t, "the session ended", r.ys.IsClosed)
	if !errors.Is(r.lc.Err(), ErrPeerNotReading) {
		t.Fatalf("the session ended on %v", r.lc.Err())
	}
}

// Bound 5, review note: many refused streams at once while the host only
// pauses (less than the write timeout) must not end the session: past the
// queue, resets are dropped.
func TestManyResetsAtOnceForAPausedHostKeepTheSession(t *testing.T) {
	r := newR5Rig(t, 10*time.Second)
	id := uint32(2)
	head := []byte("GET /svc/x HTTP/1.1\r\n")
	for range 64 {
		_, _ = r.host.Write(r5frame(yamuxTypeData, yamuxFlagSYN, id, uint32(len(head)), head))
		id += 2
	}
	time.Sleep(200 * time.Millisecond)
	buf := make([]byte, 0, 4096*13)
	for range 4096 {
		buf = append(buf, r5frame(yamuxTypeData, yamuxFlagSYN, id, 1, []byte{'x'})...)
		id += 2
	}
	_ = r.host.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, _ = r.host.Write(buf)
	time.Sleep(time.Second)
	if r.ys.IsClosed() {
		t.Fatalf("the session ended for a host that paused: %v", r.lc.Err())
	}
	if _, q := r.state(); q > maxWaitingResets {
		t.Fatalf("%d resets wait", q)
	}
	go func() { _, _ = io.Copy(io.Discard, r.host) }()
	time.Sleep(500 * time.Millisecond)
	if r.ys.IsClosed() {
		t.Fatalf("the session ended: %v", r.lc.Err())
	}
}
