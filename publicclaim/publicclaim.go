// Package publicclaim lets a service answer paths of the public origin
// https://public.qits.<domain>/ (qits-3262, qits-3523; contracts C3 and C5).
// The service dials qits-public at its public name, through the internet,
// like any outside client; nothing dials the service, and qits-public shares
// no network with it.
//
// Serve holds one session to qits-public at public.qits.<QITS_DOMAIN>:443.
// A session is TLS 1.3 with ALPN qits-public/1 on the public port, the server
// checked as any public site is (the system roots, or Options.Roots), the
// workload certificate as the client certificate, then yamux with the service
// as the yamux client:
//
//   - The first stream the service opens is the control stream, JSON lines:
//     the service sends claim and, on shutdown, release; qits-public answers
//     claimed or refused, and sends goaway when its task stops. An issuer of
//     download keys (Options.Issuer) also sends ended and issuer-keys after
//     the claim is granted (issuer.go).
//   - Every stream qits-public opens is one public request. The client
//     treats qits-public as hostile: it parses the request, checks it and
//     hands Options.Handler only a request inside a claimed prefix, with the
//     headers qits-public could forge replaced, within bounds (guard.go).
//
// goaway means: this task is stopping. Serve dials a new session after the
// backoff, which the routing mesh sends to the task that replaces it, and
// keeps the old session serving until qits-public ends it. At most
// MaxSessions live; a newer one closes the oldest. A lost session is dialled
// again with backoff (0.5 s doubling to 30 s).
//
// When ctx ends, every session sends release, keeps accepting streams for
// ReleaseGrace (requests qits-public sent before it saw the release), lets
// the running requests finish (at most DrainTimeout), and only then closes:
// closing a yamux session resets every stream on it. Serve returns after that.
//
// A refused claim (not declared in public.yml, held by another application,
// a reserved prefix, a certificate that names no application, or a task that
// is stopping) closes the session; it is dialled again with backoff, so a
// claim the next deploy declares is taken without a restart.
//
// ServeIngress does the same at the public ingress, on the public host of the
// service's project (ingress.go). Both can run in one process. What is said
// here of qits-public holds for the public ingress too.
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
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

// ALPN is the registration protocol (C3). qits-public serves it on its public
// port beside h2 and http/1.1.
const ALPN = "qits-public/1"

// Defaults.
const (
	DefaultPort         = "443"
	DefaultReleaseGrace = time.Second
	DefaultDrainTimeout = 20 * time.Second
	firstBackoff        = 500 * time.Millisecond
	maxBackoff          = 30 * time.Second
	answerTimeout       = 15 * time.Second
	streamCloseTimeout  = 5 * time.Second
	noClaimWarnGrace    = 90 * time.Second
)

// The refusal reasons of C3.
const (
	NotDeclared = "not-declared"
	HeldByOther = "held-by-other"
	BadIdentity = "bad-identity"
	Reserved    = "reserved"
	// Draining: the task is stopping; another task takes the claim.
	Draining = "draining"
)

// Workload gives the client certificate. *trust.Workload is one.
type Workload interface {
	GetClientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error)
}

// Options configure Serve.
type Options struct {
	// Prefixes to claim, as declared in public.yml. Required.
	Prefixes []string
	// Handler answers the public requests. Required. It receives only
	// requests whose path lies inside a claimed prefix, after the checks of
	// guard.go; still give it only the public routes, never the service's
	// whole mux.
	Handler http.Handler
	// Workload gives the workload certificate. Required.
	Workload Workload
	// Address is host:port of qits-public's public name; default
	// public.qits.<QITS_DOMAIN>:443. Serve refuses to start without one.
	Address string
	// ServerName is the name qits-public's certificate must carry; default
	// the host of Address.
	ServerName string
	// Roots check qits-public's certificate; nil means the system roots, as
	// for any public site.
	Roots *x509.CertPool
	// Service and Version are sent in the claim, for qits-public's log.
	// Service defaults to OTEL_SERVICE_NAME.
	Service, Version string
	// ReleaseGrace is how long a session keeps accepting streams after it
	// sent release; default 1 s.
	ReleaseGrace time.Duration
	// DrainTimeout bounds the wait for running requests; default 20 s.
	DrainTimeout time.Duration
	// Log defaults to slog.Default().
	Log *slog.Logger

	// PublicHost is the Host and X-Forwarded-Host the Handler sees. If it is
	// set, that holds for every request, whatever host the client named.
	// Default for Serve: ServerName, for every request. Default for
	// ServeIngress: the public host and port of the deployer, for a request
	// whose Host is not one that ServeIngress passes on.
	PublicHost string
	// The bounds on what qits-public sends (guard.go). 0 means the default;
	// a negative value refuses to start: no value turns a bound off.
	MaxHeaderBytes int
	MaxBodyBytes   int64
	HeaderTimeout  time.Duration
	BodyTimeout    time.Duration
	IdleTimeout    time.Duration
	WriteTimeout   time.Duration
	// MaxRequestDuration ends every request this long after it came, the
	// answer included (event streams too); default 5 minutes, as
	// qits-public's QITS_PUBLIC_MAX_REQUEST_DURATION.
	MaxRequestDuration time.Duration
	MaxStreams         int
	// ExtraHeaders names request headers, exactly, that reach Handler on
	// top of the allowlist (guard.go). Never a wildcard, a name with '_',
	// X-Qits-*, X-Forwarded-*, Forwarded, Host or a hop-by-hop header.
	ExtraHeaders []string
	// PlatformCookies names more cookies that are credentials of this
	// service, dropped from every public request like qits-session and
	// qits-device (matched without case, '_' read as '-'). A service whose
	// auth.SessionGate sets CookieName must name it here: Handler would
	// otherwise receive a session cookie the gate trusts.
	PlatformCookies []string

	// Issuer makes the service an issuer of download keys (issuer.go): each
	// session sends its ended key ids and public keys to the entry after the
	// claim is granted. nil, the default, sends neither.
	Issuer *Issuer
}

// publicHostLabel is the label of the hosts that serve the public internet:
// public.<domain> and every name under it (qits-5005), and qits-public's
// public.qits.<domain> (qits-3523). They may be hostile. The same line is in
// every file that decides whether a host is the platform's (publicHostRule in
// the root test holds them equal).
const publicHostLabel = "public"

// DefaultAddress is public.qits.<QITS_DOMAIN>:443, or "" without QITS_DOMAIN.
func DefaultAddress() string {
	d := strings.TrimSpace(os.Getenv("QITS_DOMAIN"))
	if d == "" {
		return ""
	}
	return publicHostLabel + ".qits." + d + ":" + DefaultPort
}

// Serve claims the prefixes on qits-public and serves the requests until ctx
// ends; then it releases, drains and returns nil. It returns an error at once
// only when the options are not usable.
func Serve(ctx context.Context, opts Options) error {
	c, err := newClaimer(opts)
	if err != nil {
		return err
	}
	c.run(ctx)
	return nil
}

type claimer struct {
	to       target
	opts     Options
	instance string
	addr     string
	log      *slog.Logger
	extra    map[string]bool
	hosts    map[string]string // guard.hosts; nil at qits-public
	wg       sync.WaitGroup
	// gate caps the streams of every session together: a host that sends
	// goaway and makes the client dial again gets no fresh cap.
	gate *gate

	// Tests may override these to verify the no-claim grace without waiting.
	noClaimGrace time.Duration
	firstBackoff time.Duration
	now          func() time.Time

	mu   sync.Mutex
	live []*yamux.Session
}

// MaxSessions is how many sessions live at once: the current one and one
// that serves on after its goaway. A newer one closes the oldest.
const MaxSessions = 2

// track adds a session and closes the oldest beyond MaxSessions; the
// returned func forgets it.
func (c *claimer) track(ys *yamux.Session) func() {
	c.mu.Lock()
	c.live = append(c.live, ys)
	var closing []*yamux.Session
	for len(c.live) > MaxSessions {
		closing = append(closing, c.live[0])
		c.live = c.live[1:]
	}
	c.mu.Unlock()
	for _, old := range closing {
		c.log.Warn("more than two sessions with "+c.to.name+"; the oldest is closed", "maxSessions", MaxSessions)
		_ = old.Close()
	}
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for i, x := range c.live {
			if x == ys {
				c.live = append(c.live[:i], c.live[i+1:]...)
				return
			}
		}
	}
}

func newClaimer(opts Options) (*claimer, error) { return newClaimerAt(qitsPublic, opts) }

func newClaimerAt(to target, opts Options) (*claimer, error) {
	for _, n := range opts.PlatformCookies {
		if !cookieName(n) {
			return nil, fmt.Errorf("publicclaim: PlatformCookies may not name %q: a cookie name is [A-Za-z0-9_-]{1,%d}", n, maxCookieName)
		}
	}
	if len(opts.Prefixes) == 0 {
		return nil, errors.New("publicclaim: no prefixes to claim (Options.Prefixes)")
	}
	for _, p := range opts.Prefixes {
		if !prefixGrammar.MatchString(p) {
			return nil, fmt.Errorf("publicclaim: the prefix %q is not /segment(/segment)*, each segment [a-z0-9][a-z0-9._-]*", p)
		}
	}
	if opts.Handler == nil || opts.Workload == nil {
		return nil, errors.New("publicclaim: Handler and Workload are required")
	}
	if opts.Issuer != nil {
		if err := opts.Issuer.check(); err != nil {
			return nil, err
		}
	}
	if opts.Address == "" {
		opts.Address = DefaultAddress()
	}
	if opts.Address == "" {
		return nil, errors.New("publicclaim: no address: set Options.Address or QITS_DOMAIN")
	}
	host, port, err := net.SplitHostPort(opts.Address)
	if err != nil || host == "" || port == "" {
		return nil, fmt.Errorf("publicclaim: the address %q is not host:port", opts.Address)
	}
	if opts.ServerName == "" {
		opts.ServerName = host
	}
	if opts.Service == "" {
		opts.Service = os.Getenv("OTEL_SERVICE_NAME")
	}
	if err := opts.limits(); err != nil {
		return nil, err
	}
	extra, err := checkExtraHeaders(opts.ExtraHeaders)
	if err != nil {
		return nil, err
	}
	if opts.ReleaseGrace <= 0 {
		opts.ReleaseGrace = DefaultReleaseGrace
	}
	if opts.DrainTimeout <= 0 {
		opts.DrainTimeout = DefaultDrainTimeout
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	log = log.With("prefixes", strings.Join(opts.Prefixes, ","), to.key, opts.Address)
	instance, _ := os.Hostname()
	g := newGate(opts.MaxStreams, log)
	g.peer = to.name
	return &claimer{to: to, opts: opts, instance: instance, addr: opts.Address, log: log, extra: extra, gate: g}, nil
}

// outcome is what a session reports to run: a goaway while it still serves,
// or its end.
type outcome struct {
	goaway  bool
	claimed bool
	err     error
}

// run keeps one session that is not stopping: it dials one, and dials again
// with backoff when that session's task says goaway or the session ends. A
// session that said goaway serves on until qits-public ends it. Every dial
// waits the backoff, firstBackoff at least, so a host that answers each
// claim with goaway cannot make the client spin; it doubles to maxBackoff
// and starts again from firstBackoff only after a session that lasted
// maxBackoff. When ctx ends, run waits for every session's release and
// drain.
func (c *claimer) run(ctx context.Context) {
	defer c.wg.Wait()
	initialBackoff := c.firstBackoff
	if initialBackoff <= 0 {
		initialBackoff = firstBackoff
	}
	grace := c.noClaimGrace
	if grace <= 0 {
		grace = noClaimWarnGrace
	}
	nowFn := c.now
	if nowFn == nil {
		nowFn = time.Now
	}
	backoff := initialBackoff
	var failingSince time.Time
	warned := false
	var lastDrop time.Time
	for {
		events := make(chan outcome, 2)
		started := nowFn()
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			claimed, err := c.session(ctx, c.log, func() { events <- outcome{goaway: true} })
			events <- outcome{claimed: claimed, err: err}
		}()
		var o outcome
		select {
		case <-ctx.Done():
			return
		case o = <-events:
		}
		if ctx.Err() != nil {
			return
		}
		now := nowFn()
		if (o.goaway || o.claimed) && now.Sub(started) >= maxBackoff {
			backoff = initialBackoff
		}
		if o.goaway || o.claimed {
			failingSince = time.Time{}
			warned = false
		}
		if o.goaway {
			c.log.Info("the "+c.to.name+" task is stopping; dialling a new session after the backoff, the old one serves until it ends", "backoff", backoff)
		}
		switch {
		case o.claimed && o.err != nil:
			// A claimed session that dropped: say why, at most once a second.
			if lastDrop.IsZero() || now.Sub(lastDrop) >= time.Second {
				lastDrop = now
				c.log.Info("the session with "+c.to.name+" ended; dialling again with backoff", "reason", o.err, "backoff", backoff)
			}
		case o.err != nil:
			if failingSince.IsZero() {
				failingSince = now
				c.log.Info("no claim on "+c.to.name+"; dialling again with backoff. Said once until a claim succeeds.", "error", o.err)
			} else if !warned && now.Sub(failingSince) >= grace {
				warned = true
				c.log.Warn("still no claim on "+c.to.name+"; check that "+c.to.name+" is up and declares this service's prefixes in public.yml", "error", o.err, "since", failingSince)
			}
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
	// Instance names this task (its host name), so qits-public tells a
	// hand-over between tasks from a second session of one task.
	Instance string `json:"instance,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Prefix   string `json:"prefix,omitempty"`
	// Keys are the issuer's public keys (issuer-keys), base64url.
	Keys []string `json:"keys,omitempty"`
	// Ended are key ids the issuer ended (ended).
	Ended []EndedID `json:"ended,omitempty"`
}

// RefusedError is a refused claim.
type RefusedError struct {
	Reason, Prefix string
	// Server refused it; "" means qits-public.
	Server string
}

func (e *RefusedError) Error() string {
	name := e.Server
	if name == "" {
		name = qitsPublic.name
	}
	return fmt.Sprintf("publicclaim: %s refused the claim of %s: %s", name, e.Prefix, e.Reason)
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

// session runs one session until it ends or ctx ends (then it releases and
// drains). claimed reports whether the claim was granted. goaway is called
// once when the task says it is stopping; the session serves on. A goaway
// before the answer is reported once the claim is granted.
func (c *claimer) session(ctx context.Context, log *slog.Logger, goaway func()) (claimed bool, err error) {
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 10 * time.Second},
		Config: &tls.Config{
			MinVersion:           tls.VersionTLS13,
			ServerName:           c.opts.ServerName,
			RootCAs:              c.opts.Roots,
			GetClientCertificate: c.opts.Workload.GetClientCertificate,
			NextProtos:           []string{c.to.alpn},
		},
	}
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	raw, err := dialer.DialContext(dialCtx, "tcp", c.addr)
	cancel()
	if err != nil {
		return false, fmt.Errorf("publicclaim: dial: %w", err)
	}
	conn := raw.(*tls.Conn)
	if p := conn.ConnectionState().NegotiatedProtocol; p != c.to.alpn {
		_ = conn.Close()
		return false, fmt.Errorf("publicclaim: %s does not speak %s", c.to.name, c.to.alpn)
	}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	// A stream the client closed keeps buffering what the host sends until
	// the host closes it too or this timeout ends it; keep that short.
	cfg.StreamCloseTimeout = streamCloseTimeout
	// The limiter admits a stream only with a free slot of the gate, so
	// yamux never holds more than MaxStreams waiting to be accepted.
	cfg.AcceptBacklog = c.opts.MaxStreams
	lc := newLimited(conn, Limits{WriteTimeout: c.opts.WriteTimeout, MaxOpen: maxOpenStreams(c.opts.MaxStreams),
		Admit: c.gate.admit, Release: c.gate.done})
	ys, err := yamux.Client(lc, cfg)
	if err != nil {
		_ = conn.Close()
		return false, err
	}
	defer ys.Close()
	defer c.track(ys)()
	stream, err := ys.OpenStream()
	if err != nil {
		return false, fmt.Errorf("publicclaim: the control stream did not open: %w", err)
	}
	ctl := &control{stream: stream}
	replies := make(chan Message, 8)
	// The reader ends with the session: nobody reads replies after session
	// returns, and a host that keeps sending lines must not hold it.
	ended := make(chan struct{})
	defer close(ended)
	go func() {
		defer close(replies)
		s := bufio.NewScanner(stream)
		s.Buffer(make([]byte, 4096), 64<<10)
		for s.Scan() {
			var m Message
			if json.Unmarshal(s.Bytes(), &m) != nil {
				return
			}
			select {
			case replies <- m:
			case <-ended:
				return
			}
		}
	}()
	if err := ctl.send(Message{Op: "claim", Prefixes: c.opts.Prefixes, Service: c.opts.Service, Version: c.opts.Version, Instance: c.instance}); err != nil {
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
	ln := newListener(ys, c.gate, c.opts, lc)
	srv := c.server(log)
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
	// A goaway before the answer is kept until the claim is granted: reported
	// now, run() would move on and never log why the claim was then refused.
	early := false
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
			case "goaway":
				early = true
			case "claimed":
				claimed = true
				log.Info("claimed public prefixes", c.to.key+"Task", cut(m.Task))
			case "refused":
				stop()
				return false, &RefusedError{Reason: m.Reason, Prefix: m.Prefix, Server: c.to.name}
			}
		}
	}

	movedOn := early
	if early {
		goaway()
	}
	if c.opts.Issuer != nil {
		// It ends with the session: the session's end cancels it, and a send
		// on a closed control stream fails.
		issuing, stopIssuing := context.WithCancel(ctx)
		defer stopIssuing()
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			c.issue(issuing, ctl, log)
		}()
	}
	revoked := &revokedLog{from: c.to.name}
	for {
		select {
		case <-ctx.Done():
			c.drain(ctl, ys, srv, served, log)
			return true, nil
		case m, ok := <-replies:
			if !ok {
				stop()
				why := lc.Err()
				if why == nil {
					why = errors.New("the connection to " + c.to.name + " closed")
				}
				return true, fmt.Errorf("publicclaim: the session ended: %w (streams refused over the cap: %d)",
					why, lc.Refused())
			}
			switch m.Op {
			case "goaway":
				if !movedOn {
					movedOn = true
					goaway()
				}
			case "revoked":
				revoked.log(log, m.Prefixes)
			}
		}
	}
}

// server serves one request per stream (no keep-alive, so nothing
// pipelined after it is read), within the bounds, through the guard.
func (c *claimer) server(log *slog.Logger) *http.Server {
	srv := &http.Server{
		Handler: &guard{prefixes: c.opts.Prefixes, publicHost: c.opts.PublicHost, hosts: c.hosts,
			maxBody: c.opts.MaxBodyBytes, bodyWait: c.opts.BodyTimeout, extra: c.extra,
			cookies: c.opts.PlatformCookies,
			next:    c.opts.Handler},
		ReadHeaderTimeout: c.opts.HeaderTimeout,
		IdleTimeout:       c.opts.IdleTimeout,
		MaxHeaderBytes:    c.opts.MaxHeaderBytes,
		// A stream's slot comes back once its handler returned: the server
		// reports a connection closed only after that.
		ConnState: func(conn net.Conn, st http.ConnState) {
			if s, ok := conn.(*stream); ok && (st == http.StateClosed || st == http.StateHijacked) {
				s.finished()
			}
		},
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelDebug),
	}
	srv.SetKeepAlivesEnabled(false)
	return srv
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
	gate    *gate
	streams chan net.Conn
	done    chan struct{}
	once    sync.Once
}

// newListener serves the session's streams. Each arrives with its gate
// slot (the limiter admitted it); the stream gives the slot back when it
// closes. Nothing here waits for a slot.
func newListener(sess *yamux.Session, g *gate, o Options, adm admitter) *listener {
	if adm == nil {
		adm = gateAdmitter{g}
	}
	l := &listener{sess: sess, gate: g, streams: make(chan net.Conn), done: make(chan struct{})}
	go func() {
		for {
			st, err := sess.AcceptStream()
			if err != nil {
				_ = l.Close()
				return
			}
			if !adm.Handed(st.StreamID()) {
				_ = st.Close()
				continue
			}
			id := st.StreamID()
			conn := newStream(st, func() { adm.Done(id) }, o.IdleTimeout, o.WriteTimeout, o.MaxRequestDuration)
			select {
			case l.streams <- conn:
			case <-l.done:
				_ = conn.Close()
				conn.finished()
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

// revokedLog logs revoked prefixes at most once a second, at most 10 of
// them, each cut to 200 bytes: qits-public writes these lines, not us.
type revokedLog struct {
	from       string
	last       time.Time
	suppressed int
}

func (r *revokedLog) log(log *slog.Logger, prefixes []string) {
	now := time.Now()
	if now.Sub(r.last) < time.Second {
		r.suppressed++
		return
	}
	shown := make([]string, 0, 10)
	for i, p := range prefixes {
		if i == 10 {
			shown = append(shown, fmt.Sprintf("… %d more", len(prefixes)-10))
			break
		}
		if len(p) > 200 {
			p = p[:200] + "…"
		}
		shown = append(shown, p)
	}
	log.Warn(r.from+" revoked public prefixes", "revoked", strings.Join(shown, ","), "suppressedSinceLast", r.suppressed)
	r.last = now
	r.suppressed = 0
}

// admitter owns the gate slot a stream was admitted with (LimitSession).
type admitter interface {
	Handed(id uint32) bool
	Done(id uint32)
}

// gateAdmitter takes the slot at accept, for a session without a limiter.
type gateAdmitter struct{ g *gate }

func (a gateAdmitter) Handed(uint32) bool { return a.g.admit() }
func (a gateAdmitter) Done(uint32)        { a.g.done() }

// cut shortens text qits-public wrote to 200 bytes for the log.
func cut(s string) string {
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

// maxOpenStreams bounds the streams a session holds open; a stream past it
// is reset. It is above what a correct qits-public holds (32 per session,
// half-closed ones included) for any MaxStreams.
func maxOpenStreams(maxStreams int) int { return 32 + maxStreams + 16 }
