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
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{p.leaf(t, []string{"dev-qits-public"}, "application:qits-public")}}
	if alpn {
		cfg.NextProtos = []string{ALPN}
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
	t.Setenv("QITS_ENVIRONMENT", "")
	if handler == nil {
		handler = answer("svc", 0)
	}
	c, err := newClaimer(Options{Prefixes: []string{"/svc/api/public"}, Handler: handler,
		Workload: workload{p.leaf(t, nil, "application:svc")}, Anchors: anchors{p.pool},
		Address: "127.0.0.1:" + port, ReleaseGrace: 10 * time.Millisecond, DrainTimeout: time.Millisecond,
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
	claimed, err := c.session(context.Background(), "127.0.0.1", c.log)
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
			claimed, err := c.session(context.Background(), "127.0.0.1", c.log)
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
	claimed, err := c.session(ctx, "127.0.0.1", c.log)
	if claimed || err != nil {
		t.Fatalf("claimed %v err %v", claimed, err)
	}
	if line := <-released; !strings.Contains(line, `"op":"release"`) {
		t.Fatalf("after the end the task read %q", line)
	}
}

func TestARevocationIsLoggedAndALostSessionEndsTheClaim(t *testing.T) {
	p := newPKI(t)
	port := scriptedTask(t, p, true, func(ys *yamux.Session, ctl net.Conn, _ *bufio.Scanner) {
		_, _ = io.WriteString(ctl, `{"op":"claimed","prefixes":["/svc/api/public"],"task":"t1"}`+"\n")
		_, _ = io.WriteString(ctl, `{"op":"revoked","prefixes":["/svc/api/public"]}`+"\n")
		_, _ = io.WriteString(ctl, `{"op":"something-new"}`+"\n")
		_ = ys.Close()
	})
	logged := &lockedBuffer{}
	c := scriptedClaimer(t, p, port, nil, logged)
	claimed, err := c.session(context.Background(), "127.0.0.1", c.log)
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
	claimed, err := c.session(ctx, "127.0.0.1", c.log)
	close(release)
	if !claimed || err != nil {
		t.Fatalf("claimed %v err %v", claimed, err)
	}
	if !strings.Contains(logged.String(), "were cut") {
		t.Fatalf("log %q", logged.String())
	}
}

func TestAFailedLookupIsSaidOnceAndTheRecoveryToo(t *testing.T) {
	p := newPKI(t)
	logged := &lockedBuffer{}
	c := scriptedClaimer(t, p, "1", nil, logged)
	var fail bool
	c.opts.Resolve = func(context.Context, string) ([]string, error) {
		if fail {
			return nil, errors.New("no such host")
		}
		return nil, nil
	}
	c.listed = map[string]bool{"10.0.0.1": true}
	fail = true
	c.resolve(context.Background())
	c.resolve(context.Background())
	if n := strings.Count(logged.String(), "could not be resolved"); n != 1 || !c.listed["10.0.0.1"] {
		t.Fatalf("warned %d times, listed %v", n, c.listed)
	}
	fail = false
	c.resolve(context.Background())
	if !strings.Contains(logged.String(), "resolve again") || len(c.listed) != 0 {
		t.Fatalf("log %q listed %v", logged.String(), c.listed)
	}
	// A lookup that ends with the context changes nothing.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.listed = map[string]bool{"10.0.0.2": true}
	c.resolve(ctx)
	if !c.listed["10.0.0.2"] {
		t.Fatal("a cancelled lookup changed the list")
	}
}

func TestTheDefaultLookupResolvesNamesAndKeepsAddresses(t *testing.T) {
	c, err := newClaimer(Options{Prefixes: []string{"/a"}, Handler: answer("x", 0), Workload: workload{}, Anchors: anchors{}})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := c.opts.Resolve(context.Background(), "10.1.2.3"); err != nil || len(got) != 1 || got[0] != "10.1.2.3" {
		t.Fatalf("an address: %v %v", got, err)
	}
	got, err := c.opts.Resolve(context.Background(), "localhost")
	if err != nil || len(got) == 0 {
		t.Fatalf("localhost: %v %v", got, err)
	}
}

func TestAKeeperStopsWhenItsTaskIsNoLongerListed(t *testing.T) {
	p := newPKI(t)
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	_, port, _ := net.SplitHostPort(closed.Addr().String())
	closed.Close()
	logged := &lockedBuffer{}
	c := scriptedClaimer(t, p, port, nil, logged)
	c.running["127.0.0.1"] = true // listed nowhere
	c.wg.Add(1)
	c.keep(context.Background(), "127.0.0.1")
	if c.running["127.0.0.1"] || !strings.Contains(logged.String(), "no longer listed") {
		t.Fatalf("running %v log %q", c.running, logged.String())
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
	l := newListener(ys)
	defer l.Close()
	if l.Addr() != ys.Addr() {
		t.Fatalf("%v != %v", l.Addr(), ys.Addr())
	}
}
