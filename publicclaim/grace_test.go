package publicclaim

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

type logEntry struct {
	level slog.Level
	msg   string
}

type recordHandler struct {
	mu      sync.Mutex
	entries []logEntry
}

func (h *recordHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.entries = append(h.entries, logEntry{level: r.Level, msg: r.Message})
	h.mu.Unlock()
	return nil
}

func (h *recordHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordHandler) WithGroup(string) slog.Handler      { return h }

func (h *recordHandler) count(level slog.Level, substr string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, e := range h.entries {
		if e.level == level && strings.Contains(e.msg, substr) {
			n++
		}
	}
	return n
}

func (h *recordHandler) dump() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var b strings.Builder
	for _, e := range h.entries {
		fmt.Fprintf(&b, "%s %s\n", e.level, e.msg)
	}
	return b.String()
}

// A dropped claimed session is logged at INFO, not WARN: a peer restart drops
// the session transiently, while prolonged inability to reclaim is escalated by
// the 90s grace gate.
func TestDroppedSessionLogsAtInfo(t *testing.T) {
	p := newPKI(t)
	f := newFakePublic(t, p, "127.0.0.1", "0")
	logs := &recordHandler{}
	c, err := newClaimer(Options{
		Prefixes:     []string{"/svc/api/public"},
		Handler:      answer("svc", 0),
		Workload:     workload{p.leaf(t, nil, "application:svc")},
		Roots:        p.pool,
		Address:      f.addr,
		ServerName:   publicName,
		ReleaseGrace: 10 * time.Millisecond,
		DrainTimeout: time.Second,
		Log:          slog.New(logs),
	})
	if err != nil {
		t.Fatal(err)
	}
	c.firstBackoff = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	eventually(t, "initial claim", func() bool {
		return f.live() == 1 && logs.count(slog.LevelInfo, "claimed public prefixes") == 1
	})
	f.mu.Lock()
	_ = f.sessions[0].ys.Close()
	f.mu.Unlock()
	eventually(t, "reclaimed after drop", func() bool { return f.claims.Load() >= 2 && f.live() == 1 })
	eventually(t, "session ended INFO logged", func() bool {
		return logs.count(slog.LevelInfo, "the session with qits-public ended; dialling again with backoff") == 1
	})
	if n := logs.count(slog.LevelWarn, ""); n != 0 {
		t.Fatalf("expected 0 WARNs on transient session drop, got %d:\n%s", n, logs.dump())
	}
}

// Failed claim attempts log INFO once during the 90s restart grace, escalate
// once to an actionable WARN at >= 90s, and reset the grace timer once a claim
// succeeds again.
func TestNoClaimGraceEscalatesAfter90sAndResetsOnRecovery(t *testing.T) {
	p := newPKI(t)
	f := newFakeAt(t, p, "127.0.0.1", "0", IngressALPN, ingressName)
	f.refuse.Store(true)

	logs := &recordHandler{}
	var mu sync.Mutex
	clock := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	advance := func(d time.Duration) {
		mu.Lock()
		clock = clock.Add(d)
		mu.Unlock()
	}

	c, err := newClaimerAt(publicIngress, Options{
		Prefixes:     []string{"/svc/api/public"},
		Handler:      answer("svc", 0),
		Workload:     workload{p.leaf(t, nil, "application:svc")},
		Roots:        p.pool,
		Address:      f.addr,
		ServerName:   ingressName,
		ReleaseGrace: 10 * time.Millisecond,
		DrainTimeout: time.Second,
		Log:          slog.New(logs),
	})
	if err != nil {
		t.Fatal(err)
	}
	c.firstBackoff = 10 * time.Millisecond
	c.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clock
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	const (
		infoMsg = "no claim on public-ingress; dialling again with backoff. Said once until a claim succeeds."
		warnMsg = "still no claim on public-ingress; check that public-ingress is up and declares this service's prefixes in public.yml"
	)

	// First failure: INFO logged once, no WARN.
	eventually(t, "first failed claim logged at INFO", func() bool {
		return logs.count(slog.LevelInfo, infoMsg) == 1
	})
	if n := logs.count(slog.LevelWarn, ""); n != 0 {
		t.Fatalf("expected 0 WARNs at t=0, got %d:\n%s", n, logs.dump())
	}

	// Still inside the 90s grace (89s elapsed): further failures stay quiet and log no WARN.
	advance(89 * time.Second)
	before89 := f.claims.Load()
	eventually(t, "retry at 89s", func() bool { return f.claims.Load() >= before89+1 })
	if n := logs.count(slog.LevelInfo, infoMsg); n != 1 {
		t.Fatalf("expected INFO once within outage, got %d:\n%s", n, logs.dump())
	}
	if n := logs.count(slog.LevelWarn, ""); n != 0 {
		t.Fatalf("expected 0 WARNs at 89s, got %d:\n%s", n, logs.dump())
	}

	// At >= 90s elapsed: escalates once to actionable WARN.
	advance(time.Second)
	eventually(t, "WARN after 90s grace", func() bool {
		return logs.count(slog.LevelWarn, warnMsg) == 1
	})

	// Further failures in the same outage do not spam WARN.
	afterWarn := f.claims.Load()
	eventually(t, "another retry after WARN", func() bool { return f.claims.Load() >= afterWarn+1 })
	if n := logs.count(slog.LevelWarn, warnMsg); n != 1 {
		t.Fatalf("expected exactly 1 WARN per outage, got %d:\n%s", n, logs.dump())
	}

	// Recovery resets both the backoff (once session lasts >= maxBackoff) and the grace timer.
	f.refuse.Store(false)
	eventually(t, "recovered claim", func() bool {
		return f.live() == 1 && logs.count(slog.LevelInfo, "claimed public prefixes") == 1
	})

	// Advance past maxBackoff so the backoff resets to firstBackoff when the session ends.
	advance(maxBackoff + time.Second)

	// Trigger a second outage: drop the session and start refusing again.
	f.refuse.Store(true)
	f.mu.Lock()
	_ = f.sessions[0].ys.Close()
	f.mu.Unlock()

	eventually(t, "session ended at INFO and second outage INFO logged", func() bool {
		return logs.count(slog.LevelInfo, "the session with public-ingress ended; dialling again with backoff") == 1 &&
			logs.count(slog.LevelInfo, infoMsg) == 2
	})
	if n := logs.count(slog.LevelWarn, warnMsg); n != 1 {
		t.Fatalf("expected WARN count to stay 1 at start of second outage, got %d:\n%s", n, logs.dump())
	}

	// 89s into the second outage: still no second WARN (timer was reset).
	advance(89 * time.Second)
	beforeSecondWarn := f.claims.Load()
	eventually(t, "retry at 89s of second outage", func() bool { return f.claims.Load() >= beforeSecondWarn+1 })
	if n := logs.count(slog.LevelWarn, warnMsg); n != 1 {
		t.Fatalf("expected WARN count to stay 1 at 89s of second outage, got %d:\n%s", n, logs.dump())
	}

	// >= 90s into the second outage: escalates a second time.
	advance(time.Second)
	eventually(t, "second WARN after 90s of second outage", func() bool {
		return logs.count(slog.LevelWarn, warnMsg) == 2
	})
}
