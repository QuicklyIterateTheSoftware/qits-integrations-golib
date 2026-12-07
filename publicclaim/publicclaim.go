// Package publicclaim lets a service answer paths of the public origin
// https://public.qits.<domain>/ without the edge (qits-3262, contracts C3
// and C5). The service dials qits-public; nothing dials the service.
//
// Serve keeps one session to every qits-public task. It resolves
// tasks.<env>-qits-public every 2 s and dials each task it does not hold,
// redialling with backoff (0.5 s doubling to 30 s) while the task is still
// listed. A session is TLS 1.3 with the workload certificate as the client
// certificate, the server checked against the platform anchors only, ALPN
// qits-public/1, then yamux with the service as the yamux client:
//
//   - The first stream the service opens is the control stream, JSON lines:
//     the service sends claim and, on shutdown, release; qits-public answers
//     claimed or refused, and sends revoked when a claim table change takes a
//     prefix away.
//   - Every stream qits-public opens is one public request, served by
//     Options.Handler.
//
// When ctx ends, every session sends release, keeps accepting streams for
// ReleaseGrace (requests qits-public sent before it saw the release), lets
// the running requests finish (at most DrainTimeout), and only then closes:
// closing a yamux session resets every stream on it. Serve returns after that.
//
// A refused claim (not declared in public.yml, held by another application,
// a reserved prefix, or a certificate that names no application) closes the
// session; it is dialled again with backoff, so a claim the next deploy
// declares is taken without a restart.
package publicclaim

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

// ALPN is the registration protocol (C3).
const ALPN = "qits-public/1"

// Defaults.
const (
	DefaultPort         = "9443"
	DefaultResolveEvery = 2 * time.Second
	DefaultReleaseGrace = time.Second
	DefaultDrainTimeout = 20 * time.Second
	firstBackoff        = 500 * time.Millisecond
	maxBackoff          = 30 * time.Second
	answerTimeout       = 15 * time.Second
)

// The refusal reasons of C3.
const (
	NotDeclared = "not-declared"
	HeldByOther = "held-by-other"
	BadIdentity = "bad-identity"
	Reserved    = "reserved"
)

// Workload gives the client certificate. *trust.Workload is one.
type Workload interface {
	GetClientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error)
}

// AnchorPool gives the pool qits-public's server certificate is checked
// against. *trust.Anchors is one.
type AnchorPool interface {
	Pool() *x509.CertPool
}

// Options configure Serve.
type Options struct {
	// Prefixes to claim, as declared in public.yml. Required.
	Prefixes []string
	// Handler answers the public requests. Required.
	Handler http.Handler
	// Workload gives the workload certificate. Required.
	Workload Workload
	// Anchors checks qits-public's certificate, and only it. Required.
	Anchors AnchorPool
	// Address is host:port of qits-public's tasks; default
	// tasks.<QITS_ENVIRONMENT, else dev>-qits-public:9443. Every address the
	// host resolves to is one task.
	Address string
	// ServerName is the name qits-public's certificate must carry; default
	// <QITS_ENVIRONMENT, else dev>-qits-public.
	ServerName string
	// Service and Version are sent in the claim, for qits-public's log.
	// Service defaults to OTEL_SERVICE_NAME.
	Service, Version string
	// ResolveEvery is how often the task list is resolved; default 2 s.
	ResolveEvery time.Duration
	// ReleaseGrace is how long a session keeps accepting streams after it
	// sent release; default 1 s.
	ReleaseGrace time.Duration
	// DrainTimeout bounds the wait for running requests; default 20 s.
	DrainTimeout time.Duration
	// Resolve replaces the DNS lookup of Address's host (tests).
	Resolve func(ctx context.Context, host string) ([]string, error)
	// Log defaults to slog.Default().
	Log *slog.Logger
}

func environment() string {
	env := strings.TrimSpace(os.Getenv("QITS_ENVIRONMENT"))
	if env == "" || env == "platform" {
		env = "dev"
	}
	return env
}

// DefaultAddress is tasks.<env>-qits-public:9443.
func DefaultAddress() string { return "tasks." + environment() + "-qits-public:" + DefaultPort }

// Serve claims the prefixes on every qits-public task and serves the
// requests until ctx ends; then it releases, drains and returns nil. It
// returns an error at once only when the options are not usable.
func Serve(ctx context.Context, opts Options) error {
	c, err := newClaimer(opts)
	if err != nil {
		return err
	}
	c.run(ctx)
	return nil
}

type claimer struct {
	opts      Options
	host      string
	port      string
	log       *slog.Logger
	mu        sync.Mutex
	listed    map[string]bool // the task addresses resolved last
	running   map[string]bool // the addresses with a running keeper
	wg        sync.WaitGroup
	resolveOK bool
}

func newClaimer(opts Options) (*claimer, error) {
	if len(opts.Prefixes) == 0 {
		return nil, errors.New("publicclaim: no prefixes to claim (Options.Prefixes)")
	}
	for _, p := range opts.Prefixes {
		if !strings.HasPrefix(p, "/") {
			return nil, fmt.Errorf("publicclaim: the prefix %q does not start with /", p)
		}
	}
	if opts.Handler == nil || opts.Workload == nil || opts.Anchors == nil {
		return nil, errors.New("publicclaim: Handler, Workload and Anchors are required")
	}
	if opts.Address == "" {
		opts.Address = DefaultAddress()
	}
	host, port, err := net.SplitHostPort(opts.Address)
	if err != nil || host == "" {
		return nil, fmt.Errorf("publicclaim: the address %q is not host:port", opts.Address)
	}
	if opts.ServerName == "" {
		opts.ServerName = environment() + "-qits-public"
	}
	if opts.Service == "" {
		opts.Service = os.Getenv("OTEL_SERVICE_NAME")
	}
	if opts.ResolveEvery <= 0 {
		opts.ResolveEvery = DefaultResolveEvery
	}
	if opts.ReleaseGrace <= 0 {
		opts.ReleaseGrace = DefaultReleaseGrace
	}
	if opts.DrainTimeout <= 0 {
		opts.DrainTimeout = DefaultDrainTimeout
	}
	if opts.Resolve == nil {
		opts.Resolve = func(ctx context.Context, host string) ([]string, error) {
			if net.ParseIP(host) != nil {
				return []string{host}, nil
			}
			return net.DefaultResolver.LookupHost(ctx, host)
		}
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	log = log.With("prefixes", strings.Join(opts.Prefixes, ","))
	return &claimer{opts: opts, host: host, port: port, log: log,
		listed: map[string]bool{}, running: map[string]bool{}, resolveOK: true}, nil
}

func (c *claimer) run(ctx context.Context) {
	tick := time.NewTicker(c.opts.ResolveEvery)
	defer tick.Stop()
	for {
		c.resolve(ctx)
		select {
		case <-ctx.Done():
			c.wg.Wait()
			return
		case <-tick.C:
		}
	}
}

// resolve lists the tasks and starts a keeper for each new one. A failed
// lookup keeps the last list: the tasks held are still there.
func (c *claimer) resolve(ctx context.Context) {
	lookup, cancel := context.WithTimeout(ctx, 5*time.Second)
	addrs, err := c.opts.Resolve(lookup, c.host)
	cancel()
	if ctx.Err() != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		if c.resolveOK {
			c.log.Warn("the qits-public tasks could not be resolved; keeping the sessions held. Said once until it resolves.",
				"host", c.host, "error", err)
		}
		c.resolveOK = false
		return
	}
	if !c.resolveOK {
		c.log.Info("the qits-public tasks resolve again", "host", c.host)
	}
	c.resolveOK = true
	sort.Strings(addrs)
	c.listed = map[string]bool{}
	for _, a := range addrs {
		c.listed[a] = true
		if !c.running[a] {
			c.running[a] = true
			c.wg.Add(1)
			go c.keep(ctx, a)
		}
	}
}

func (c *claimer) stillListed(addr string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.listed[addr] {
		return true
	}
	delete(c.running, addr)
	return false
}

// keep holds a session to one task, dialling again with backoff while the
// task is listed.
func (c *claimer) keep(ctx context.Context, addr string) {
	defer c.wg.Done()
	log := c.log.With("task", addr)
	backoff := firstBackoff
	failing := false
	for {
		claimed, err := c.session(ctx, addr, log)
		if ctx.Err() != nil {
			return
		}
		if claimed {
			backoff, failing = firstBackoff, false
		}
		if !c.stillListed(addr) {
			log.Info("the qits-public task is no longer listed; not dialling it again")
			return
		}
		if err != nil && !failing {
			failing = true
			log.Warn("no claim on a qits-public task; dialling again with backoff. Said once until a claim succeeds.", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// Message is one control-stream line, either way (C3).
type Message struct {
	Op       string   `json:"op"`
	Prefixes []string `json:"prefixes,omitempty"`
	Service  string   `json:"service,omitempty"`
	Version  string   `json:"version,omitempty"`
	Task     string   `json:"task,omitempty"`
	Reason   string   `json:"reason,omitempty"`
	Prefix   string   `json:"prefix,omitempty"`
}

// RefusedError is a refused claim.
type RefusedError struct{ Reason, Prefix string }

func (e *RefusedError) Error() string {
	return fmt.Sprintf("publicclaim: qits-public refused the claim of %s: %s", e.Prefix, e.Reason)
}

type control struct {
	mu     sync.Mutex
	stream net.Conn
}

func (c *control) send(m Message) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.stream.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err = c.stream.Write(append(raw, '\n'))
	return err
}

// session runs one session to addr until it ends or ctx ends (then it
// releases and drains). claimed reports whether the claim was granted.
func (c *claimer) session(ctx context.Context, addr string, log *slog.Logger) (claimed bool, err error) {
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 10 * time.Second},
		Config: &tls.Config{
			MinVersion:           tls.VersionTLS13,
			ServerName:           c.opts.ServerName,
			RootCAs:              c.opts.Anchors.Pool(),
			GetClientCertificate: c.opts.Workload.GetClientCertificate,
			NextProtos:           []string{ALPN},
		},
	}
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	raw, err := dialer.DialContext(dialCtx, "tcp", net.JoinHostPort(addr, c.port))
	cancel()
	if err != nil {
		return false, fmt.Errorf("publicclaim: dial: %w", err)
	}
	conn := raw.(*tls.Conn)
	if p := conn.ConnectionState().NegotiatedProtocol; p != ALPN {
		_ = conn.Close()
		return false, fmt.Errorf("publicclaim: the task does not speak %s", ALPN)
	}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	ys, err := yamux.Client(conn, cfg)
	if err != nil {
		_ = conn.Close()
		return false, err
	}
	defer ys.Close()
	stream, err := ys.OpenStream()
	if err != nil {
		return false, fmt.Errorf("publicclaim: the control stream did not open: %w", err)
	}
	ctl := &control{stream: stream}
	replies := make(chan Message, 8)
	go func() {
		defer close(replies)
		s := bufio.NewScanner(stream)
		s.Buffer(make([]byte, 4096), 64<<10)
		for s.Scan() {
			var m Message
			if json.Unmarshal(s.Bytes(), &m) != nil {
				return
			}
			replies <- m
		}
	}()
	if err := ctl.send(Message{Op: "claim", Prefixes: c.opts.Prefixes, Service: c.opts.Service, Version: c.opts.Version}); err != nil {
		// yamux reports a session that shuts down while the write waits for
		// its confirmation as ErrSessionShutdown even when the claim was
		// written; either way the session ended before an answer (qits-3444).
		if errors.Is(err, yamux.ErrSessionShutdown) {
			return false, fmt.Errorf("publicclaim: the session ended before an answer to the claim: %w", err)
		}
		return false, fmt.Errorf("publicclaim: the claim was not sent: %w", err)
	}

	// The listener serves streams from now on: qits-public may route to
	// the session as soon as it has granted the claim, before we read it.
	ln := newListener(ys)
	srv := &http.Server{Handler: c.opts.Handler, ReadHeaderTimeout: 30 * time.Second,
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelDebug)}
	served := make(chan struct{})
	go func() {
		_ = srv.Serve(ln)
		close(served)
	}()
	stop := func() {
		_ = srv.Close()
		<-served
	}

	timeout := time.NewTimer(answerTimeout)
	defer timeout.Stop()
	for !claimed {
		select {
		case <-ctx.Done():
			// Nothing granted yet, so nothing to drain but what already runs.
			c.drain(ctl, ys, srv, served, log)
			return false, nil
		case <-timeout.C:
			stop()
			return false, errors.New("publicclaim: no answer to the claim")
		case m, ok := <-replies:
			if !ok {
				stop()
				return false, errors.New("publicclaim: the session ended before an answer to the claim")
			}
			switch m.Op {
			case "claimed":
				claimed = true
				log.Info("claimed public prefixes", "qitsPublicTask", m.Task)
			case "refused":
				stop()
				return false, &RefusedError{Reason: m.Reason, Prefix: m.Prefix}
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			c.drain(ctl, ys, srv, served, log)
			return true, nil
		case m, ok := <-replies:
			if !ok {
				stop()
				return true, errors.New("publicclaim: the session ended")
			}
			if m.Op == "revoked" {
				log.Warn("qits-public revoked public prefixes after a claim table change", "revoked", strings.Join(m.Prefixes, ","))
			}
		}
	}
}

// drain releases, keeps accepting for ReleaseGrace, lets the running
// requests finish, and only then lets the session close.
func (c *claimer) drain(ctl *control, ys *yamux.Session, srv *http.Server, served chan struct{}, log *slog.Logger) {
	if err := ctl.send(Message{Op: "release"}); err != nil {
		log.Warn("the release was not sent; the running requests still finish", "error", err)
	}
	select {
	case <-time.After(c.opts.ReleaseGrace):
	case <-ys.CloseChan():
	}
	srv.SetKeepAlivesEnabled(false)
	stop, cancel := context.WithTimeout(context.Background(), c.opts.DrainTimeout)
	defer cancel()
	if err := srv.Shutdown(stop); err != nil {
		log.Warn("public requests still running at the end of the drain were cut", "error", err)
		_ = srv.Close()
	}
	<-served
	log.Info("released public prefixes and drained")
}

// listener hands the session's streams to http.Server. Its Close stops
// accepting and leaves the session open, so Shutdown drains the running
// requests before the session closes.
type listener struct {
	sess    *yamux.Session
	streams chan net.Conn
	done    chan struct{}
	once    sync.Once
}

func newListener(sess *yamux.Session) *listener {
	l := &listener{sess: sess, streams: make(chan net.Conn), done: make(chan struct{})}
	go func() {
		for {
			st, err := sess.AcceptStream()
			if err != nil {
				_ = l.Close()
				return
			}
			select {
			case l.streams <- st:
			case <-l.done:
				_ = st.Close()
				return
			}
		}
	}()
	return l
}

func (l *listener) Accept() (net.Conn, error) {
	select {
	case st := <-l.streams:
		return st, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *listener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *listener) Addr() net.Addr { return l.sess.Addr() }
