package publicclaim

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

// Review note: a refused stream's bytes leave the shared bound when it is
// refused, and a FIN or RST carried on its data frames still ends its
// tracking entry.
func TestARefusedStreamsFlagsAreStillHandled(t *testing.T) {
	cc, hc := net.Pipe()
	defer hc.Close()
	lc := newLimited(cc, Limits{})
	defer lc.Close()
	go func() { _, _ = io.Copy(io.Discard, lc) }()
	go func() { _, _ = io.Copy(io.Discard, hc) }()
	state := func() (int64, int) {
		lc.mu.Lock()
		defer lc.mu.Unlock()
		return lc.buffered, len(lc.streams)
	}
	body := make([]byte, 100)
	for _, id := range []uint32{2, 4} {
		_, _ = hc.Write(r5frame(yamuxTypeData, yamuxFlagSYN, id, uint32(len(body)), body))
	}
	eventually(t, "both counted", func() bool { b, n := state(); return b == 200 && n == 2 })
	lc.Refuse(2)
	lc.Refuse(4)
	if b, _ := state(); b != 0 {
		t.Fatalf("refused streams still count %d bytes", b)
	}
	// Stream 2: data with FIN from the host, then this side's FIN.
	_, _ = hc.Write(r5frame(yamuxTypeData, yamuxFlagFIN, 2, 50, body[:50]))
	_, _ = lc.Write(r5frame(yamuxTypeWindowUpd, yamuxFlagFIN, 2, 0, nil))
	// Stream 4: data with RST from the host.
	_, _ = hc.Write(r5frame(yamuxTypeData, yamuxFlagRST, 4, 50, body[:50]))
	eventually(t, "both entries ended", func() bool { b, n := state(); return b == 0 && n == 0 })
}

// Review note: a burst of anonymous requests far over the cap, through a
// correct qits-public that reads each answer and closes each stream,
// never ends the session: only the surplus streams are refused (503, or
// reset by yamux past the backlog).
func TestABurstThroughACorrectHostNeverEndsTheSession(t *testing.T) {
	for _, n := range []int{10 * 2, 400} {
		h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(50 * time.Millisecond)
			_, _ = io.WriteString(w, "ok")
		}), func(o *Options) { o.MaxStreams = 2 })
		var ok, busy, reset atomic.Int64
		var wg sync.WaitGroup
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				st, err := h.ys.OpenStream()
				if err != nil {
					reset.Add(1)
					return
				}
				defer st.Close()
				_ = st.SetDeadline(time.Now().Add(5 * time.Second))
				if _, err := io.WriteString(st, rawGet("/svc/api/public/x")); err != nil {
					reset.Add(1)
					return
				}
				res, err := http.ReadResponse(bufio.NewReader(st), nil)
				switch {
				case err != nil:
					if !errors.Is(err, yamux.ErrConnectionReset) && !strings.Contains(err.Error(), "reset") {
						t.Errorf("stream: %v", err)
					}
					reset.Add(1)
				case res.StatusCode == 200:
					ok.Add(1)
				case res.StatusCode == 503:
					busy.Add(1)
				default:
					t.Errorf("status %d", res.StatusCode)
				}
			}()
		}
		wg.Wait()
		t.Logf("burst of %d: 200=%d 503=%d reset=%d", n, ok.Load(), busy.Load(), reset.Load())
		if h.ys.IsClosed() || strings.Contains(h.logged.String(), "session is closed") {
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

// A hostile qits-public that keeps refused streams open past the grace
// still gets its session closed.
func TestRefusedStreamsKeptOpenEndTheSession(t *testing.T) {
	h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(10 * time.Second)
	}), func(o *Options) { o.MaxStreams = 1 })
	limit := 16 * maxOpenStreams(1)
	opened := 0
	for i := 0; opened < limit+maxOpenStreams(1)+50 && i < 4*limit; i++ {
		st, err := h.ys.OpenStream()
		if err != nil {
			break
		}
		if _, err := io.WriteString(st, rawGet("/svc/api/public/x")); err == nil {
			opened++
		}
		if i%16 == 15 {
			time.Sleep(5 * time.Millisecond) // let the accept loop take them
		}
	}
	time.Sleep(refuseGrace + 200*time.Millisecond)
	for range 3 {
		if st, err := h.ys.OpenStream(); err == nil {
			_, _ = io.WriteString(st, rawGet("/svc/api/public/x"))
		}
		time.Sleep(50 * time.Millisecond)
	}
	eventually(t, "the session closed", func() bool {
		return strings.Contains(h.logged.String(), "keeps far too many refused streams open")
	})
}
