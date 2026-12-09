package publicclaim

import (
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// Sixth review (the reviewer's reproduction, with an assertion): a host that
// ends each session while handlers that ignore their context still run
// gets no fresh slots. A handed stream keeps its slot until its handler
// returns, so at most MaxStreams handlers run at once.
func TestSessionChurnKeepsTheStreamCap(t *testing.T) {
	p := newPKI(t)
	f := newFakePublic(t, p, "127.0.0.1", "0")
	var calls atomic.Int32
	startShared(t, f, p, 2, &calls) // MaxStreams 2; the handler ignores its context
	for round := 1; round <= 4; round++ {
		eventually(t, "a granted session", func() bool { return len(f.granted()) >= 1 })
		s := f.granted()
		last := s[len(s)-1]
		for range 2 {
			st, err := last.ys.OpenStream()
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.WriteString(st, rawGet("/svc/api/public/x"))
		}
		time.Sleep(300 * time.Millisecond)
		if n := calls.Load(); n > 2 {
			t.Fatalf("round %d: %d handlers running at once over MaxStreams 2", round, n)
		}
		_ = last.ys.Close() // the host ends the session
		eventually(t, "the session gone", func() bool {
			for _, g := range f.granted() {
				if g == last {
					return false
				}
			}
			return true
		})
	}
}

// Sixth review: the write deadline is idle, not absolute. An answer that
// keeps moving (an event stream) outlives WriteTimeout, and ends at
// MaxRequestDuration after its stream opened.
func TestAStreamedAnswerRunsUntilTheMaxRequestDuration(t *testing.T) {
	ended := make(chan time.Duration, 1)
	h := startHostile(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		for {
			if _, err := io.WriteString(w, "data: tick\n\n"); err != nil {
				ended <- time.Since(start)
				return
			}
			_ = http.NewResponseController(w).Flush()
			time.Sleep(50 * time.Millisecond)
		}
	}), func(o *Options) {
		o.WriteTimeout = 200 * time.Millisecond
		o.IdleTimeout = time.Minute
		o.MaxRequestDuration = 1500 * time.Millisecond
	})
	st, _ := h.ys.OpenStream()
	defer st.Close()
	_, _ = io.WriteString(st, rawGet("/svc/api/public/x"))
	go func() { _, _ = io.Copy(io.Discard, st) }()
	select {
	case d := <-ended:
		if d < time.Second || d > 2500*time.Millisecond {
			t.Fatalf("the answer ended after %v; want about 1.5 s", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the answer outlived MaxRequestDuration")
	}
}
