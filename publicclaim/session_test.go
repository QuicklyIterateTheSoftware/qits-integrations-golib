package publicclaim

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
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

// lockedBuffer is a log sink a test reads while the claimer writes to it.
type lockedBuffer struct {
	mu    sync.Mutex
	b     bytes.Buffer
	waits []wait
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	kept := l.waits[:0]
	for _, w := range l.waits {
		if bytes.Contains(p, []byte(w.text)) {
			close(w.ch)
		} else {
			kept = append(kept, w)
		}
	}
	l.waits = kept
	return l.b.Write(p)
}

// signalOn returns a channel closed once a write to l contains text.
func (l *lockedBuffer) signalOn(text string) <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	ch := make(chan struct{})
	l.waits = append(l.waits, wait{text, ch})
	return ch
}

type wait struct {
	text string
	ch   chan struct{}
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// scriptedTask is one qits-public task that plays script on the first
// session: it gets the session and the control stream, with the claim
// already read. It returns the port.
func scriptedTask(t *testing.T, p *pki, alpn bool, script func(ys *yamux.Session, ctl net.Conn, lines *bufio.Scanner)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{p.leaf(t, []string{ingressName}, "")}}
	if alpn {
		cfg.NextProtos = []string{IngressALPN}
	}
	go func() {
		raw, err := ln.Accept()
		if err != nil {
			return
		}
		tc := tls.Server(raw, cfg)
		defer tc.Close()
		if tc.Handshake() != nil || !alpn {
			return
		}
		ycfg := yamux.DefaultConfig()
		ycfg.LogOutput = io.Discard
		ys, err := yamux.Server(tc, ycfg)
		if err != nil {
			return
		}
		defer ys.Close()
		ctl, err := ys.AcceptStream()
		if err != nil {
			return
		}
		lines := bufio.NewScanner(ctl)
		if !lines.Scan() || !strings.Contains(lines.Text(), `"op":"claim"`) {
			t.Errorf("first line %q", lines.Text())
			return
		}
		script(ys, ctl, lines)
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return port
}

func scriptedClaimer(t *testing.T, p *pki, port string, handler http.Handler, logged io.Writer) *claimer {
	t.Helper()
	if handler == nil {
		handler = answer("svc", 0)
	}
	c, err := newClaimer(Options{Prefixes: []string{"/svc/api/public"}, Handler: handler,
		Workload: workload{p.leaf(t, nil, "application:svc")}, Roots: p.pool,
		Address: "127.0.0.1:" + port, ServerName: ingressName, ReleaseGrace: 10 * time.Millisecond, DrainTimeout: time.Millisecond,
		Log: slog.New(slog.NewTextHandler(logged, nil))})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestATaskWithoutTheProtocolGetsNoClaim(t *testing.T) {
	p := newPKI(t)
	port := scriptedTask(t, p, false, nil)
	c := scriptedClaimer(t, p, port, nil, io.Discard)
	claimed, err := c.session(context.Background(), c.log, noGoaway(t))
	if claimed || err == nil || !strings.Contains(err.Error(), "does not speak") {
		t.Fatalf("claimed %v err %v", claimed, err)
	}
}

func TestASessionThatEndsBeforeTheAnswerIsAnError(t *testing.T) {
	for name, script := range map[string]func(*yamux.Session, net.Conn, *bufio.Scanner){
		"closed": func(ys *yamux.Session, _ net.Conn, _ *bufio.Scanner) { _ = ys.Close() },
		"not JSON": func(_ *yamux.Session, ctl net.Conn, lines *bufio.Scanner) {
			_, _ = io.WriteString(ctl, "not json\n")
			lines.Scan()
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPKI(t)
			c := scriptedClaimer(t, p, scriptedTask(t, p, true, script), nil, io.Discard)
			claimed, err := c.session(context.Background(), c.log, noGoaway(t))
			if claimed || err == nil || !strings.Contains(err.Error(), "before an answer") {
				t.Fatalf("claimed %v err %v", claimed, err)
			}
		})
	}
}

func TestAnEndBeforeTheAnswerStillReleases(t *testing.T) {
	p := newPKI(t)
	gotClaim, released := make(chan struct{}), make(chan string, 1)
	port := scriptedTask(t, p, true, func(_ *yamux.Session, _ net.Conn, lines *bufio.Scanner) {
		close(gotClaim)
		if lines.Scan() {
			released <- lines.Text()
		}
		close(released)
	})
	c := scriptedClaimer(t, p, port, nil, io.Discard)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-gotClaim; cancel() }()
	claimed, err := c.session(ctx, c.log, noGoaway(t))
	if claimed || err != nil {
		t.Fatalf("claimed %v err %v", claimed, err)
	}
	if line := <-released; !strings.Contains(line, `"op":"release"`) {
		t.Fatalf("after the end the task read %q", line)
	}
}

func TestARevocationIsLoggedAndALostSessionEndsTheClaim(t *testing.T) {
	p := newPKI(t)
	logged := &lockedBuffer{}
	port := scriptedTask(t, p, true, func(ys *yamux.Session, ctl net.Conn, _ *bufio.Scanner) {
		_, _ = io.WriteString(ctl, `{"op":"claimed","prefixes":["/svc/api/public"],"task":"t1"}`+"\n")
		_, _ = io.WriteString(ctl, `{"op":"revoked","prefixes":["/svc/api/public"]}`+"\n")
		_, _ = io.WriteString(ctl, `{"op":"something-new"}`+"\n")
		// A session closed at once may be gone before the claimer read the lines.
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && !strings.Contains(logged.String(), "revoked public prefixes"); {
			time.Sleep(time.Millisecond)
		}
		_ = ys.Close()
	})
	c := scriptedClaimer(t, p, port, nil, logged)
	claimed, err := c.session(context.Background(), c.log, noGoaway(t))
	if !claimed || err == nil || !strings.Contains(err.Error(), "the session ended") {
		t.Fatalf("claimed %v err %v", claimed, err)
	}
	if !strings.Contains(logged.String(), "revoked public prefixes") || !strings.Contains(logged.String(), "revoked=/svc/api/public") {
		t.Fatalf("log %q", logged.String())
	}
}

func TestARequestPastTheDrainIsCutAndSaid(t *testing.T) {
	p := newPKI(t)
	entered, release := make(chan struct{}), make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
	})
	port := scriptedTask(t, p, true, func(ys *yamux.Session, ctl net.Conn, lines *bufio.Scanner) {
		_, _ = io.WriteString(ctl, `{"op":"claimed","prefixes":["/svc/api/public"],"task":"t1"}`+"\n")
		st, err := ys.OpenStream()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = io.WriteString(st, "GET /svc/api/public/slow HTTP/1.1\r\nHost: svc\r\n\r\n")
		for lines.Scan() { // the release, then the end of the session
		}
	})
	logged := &lockedBuffer{}
	// End only once the claim is read and the request runs: the claimed
	// answer and the request race each other into the session, and an end
	// before the answer is read is a release without a claim.
	granted := logged.signalOn("claimed public prefixes")
	c := scriptedClaimer(t, p, port, handler, logged)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-entered; <-granted; cancel() }()
	claimed, err := c.session(ctx, c.log, noGoaway(t))
	close(release)
	if !claimed || err != nil {
		t.Fatalf("claimed %v err %v", claimed, err)
	}
	if !strings.Contains(logged.String(), "were cut") {
		t.Fatalf("log %q", logged.String())
	}
}

func TestTheListenerAddressIsTheSessions(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	ys, err := yamux.Client(a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ys.Close()
	l := newListener(ys, newGate(1, slog.Default()), Options{IdleTimeout: time.Second, WriteTimeout: time.Minute, MaxRequestDuration: time.Minute}, nil)
	defer l.Close()
	if l.Addr() != ys.Addr() {
		t.Fatalf("%v != %v", l.Addr(), ys.Addr())
	}
}

func noGoaway(t *testing.T) func() {
	return func() { t.Error("goaway reported, but the task sent none") }
}

// goaway is reported once, and the session keeps serving: a request the
// task sends after its goaway is still answered, until the task ends the
// session.
func TestAGoawayIsReportedOnceAndTheSessionServesOn(t *testing.T) {
	p := newPKI(t)
	answered := make(chan string, 1)
	port := scriptedTask(t, p, true, func(ys *yamux.Session, ctl net.Conn, _ *bufio.Scanner) {
		_, _ = io.WriteString(ctl, `{"op":"claimed","prefixes":["/svc/api/public"],"task":"t1"}`+"\n")
		_, _ = io.WriteString(ctl, `{"op":"goaway"}`+"\n")
		_, _ = io.WriteString(ctl, `{"op":"goaway"}`+"\n")
		st, err := ys.OpenStream()
		if err != nil {
			answered <- err.Error()
			return
		}
		_, _ = io.WriteString(st, "GET /svc/api/public/after HTTP/1.1\r\nHost: svc\r\n\r\n")
		res, err := http.ReadResponse(bufio.NewReader(st), nil)
		if err != nil {
			answered <- err.Error()
			return
		}
		body, _ := io.ReadAll(res.Body)
		answered <- string(body)
		_ = ys.Close()
	})
	c := scriptedClaimer(t, p, port, nil, io.Discard)
	var goaways atomic.Int32
	claimed, err := c.session(context.Background(), c.log, func() { goaways.Add(1) })
	if !claimed || err == nil || !strings.Contains(err.Error(), "the session ended") {
		t.Fatalf("claimed %v err %v", claimed, err)
	}
	if got := <-answered; got != "svc /svc/api/public/after" {
		t.Fatalf("after the goaway: %q", got)
	}
	if goaways.Load() != 1 {
		t.Fatalf("goaway reported %d times", goaways.Load())
	}
}

// A goaway that comes before the answer is kept and reported once the claim
// is granted, and a second one is not reported again.
func TestAGoawayBeforeTheGrantIsReportedOnce(t *testing.T) {
	p := newPKI(t)
	reported := make(chan struct{}, 2)
	port := scriptedTask(t, p, true, func(ys *yamux.Session, ctl net.Conn, _ *bufio.Scanner) {
		_, _ = io.WriteString(ctl, `{"op":"goaway"}`+"\n")
		_, _ = io.WriteString(ctl, `{"op":"claimed","prefixes":["/svc/api/public"],"task":"t1"}`+"\n")
		// The early goaway itself is reported, before the task sends another.
		select {
		case <-reported:
		case <-time.After(5 * time.Second):
			t.Error("the goaway before the grant was not reported")
		}
		_, _ = io.WriteString(ctl, `{"op":"goaway"}`+"\n")
		// A session closed at once may drop lines: end the control stream
		// and let the claimer close the session.
		_ = ctl.Close()
		<-ys.CloseChan()
	})
	c := scriptedClaimer(t, p, port, nil, io.Discard)
	var goaways atomic.Int32
	claimed, err := c.session(context.Background(), c.log, func() {
		if goaways.Add(1) == 1 {
			reported <- struct{}{}
		}
	})
	if !claimed || err == nil || !strings.Contains(err.Error(), "the session ended") {
		t.Fatalf("claimed %v err %v", claimed, err)
	}
	if goaways.Load() != 1 {
		t.Fatalf("goaway reported %d times", goaways.Load())
	}
}

// A goaway before a refusal is not reported: the refusal is what the session
// returns.
func TestAGoawayBeforeARefusalIsNotReported(t *testing.T) {
	p := newPKI(t)
	port := scriptedTask(t, p, true, func(ys *yamux.Session, ctl net.Conn, _ *bufio.Scanner) {
		_, _ = io.WriteString(ctl, `{"op":"goaway"}`+"\n")
		_, _ = io.WriteString(ctl, `{"op":"refused","reason":"draining"}`+"\n")
		<-ys.CloseChan() // the claimer closes on the refusal
	})
	c := scriptedClaimer(t, p, port, nil, io.Discard)
	claimed, err := c.session(context.Background(), c.log, noGoaway(t))
	var refused *RefusedError
	if claimed || !errors.As(err, &refused) || refused.Reason != "draining" {
		t.Fatalf("claimed %v err %v", claimed, err)
	}
}
