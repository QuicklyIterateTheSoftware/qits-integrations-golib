// Package publicclaim lets a service answer paths on the public host of its
// project at the public ingress (public-ingress-goservice, qits-4985,
// qits-5007; contracts C3 and C5). The service dials the public ingress at
// its public name, through the internet, like any outside client; nothing
// dials the service, and the public ingress shares no network with it.
//
// ServeIngress holds a session to the public ingress at
// QITS_PUBLIC_ENDPOINT_HOST:QITS_PUBLIC_ENDPOINT_PORT (ingress.go).
// A session is TLS 1.3 with ALPN public-ingress/1 on the public port, the
// server checked as any public site is (the system roots, or Options.Roots),
// the workload certificate as the client certificate, then yamux with the
// service as the yamux client:
//
//   - The first stream the service opens is the control stream, JSON lines:
//     the service sends claim and, on shutdown, release; the public ingress
//     answers claimed or refused, and sends goaway when its task stops. An
//     issuer of download keys (Options.Issuer) also sends ended and
//     issuer-keys after the claim is granted (issuer.go).
//   - Every stream the public ingress opens is one public request. The client
//     treats the public ingress as hostile: it parses the request, checks it
//     and hands Options.Handler only a request inside a claimed prefix, with
//     the headers the ingress could forge replaced, within bounds (guard.go).
//
// Without QITS_PUBLIC_SESSION_HOST that is one session, dialled by the public
// host name. With it there is one at each IPv4 address of that name, two at
// most, looked up every 30 s: while the public ingress moves to another node,
// two of them serve, and each routes only to the services registered at it.
// The certificate is checked for the public host at every address. An address
// that is gone is not dialled again; its session serves until that ingress
// ends it (sessionhost.go).
//
// goaway means: this task is stopping. ServeIngress dials a new session at the
// same place after the backoff, which the routing mesh sends to the task that
// replaces it, and keeps the old session serving until the ingress ends it. At
// most MaxSessions live at one address; a newer one closes the oldest. A lost
// session is dialled again with backoff (0.5 s doubling to 30 s).
//
// When ctx ends, every session sends release, keeps accepting streams for
// ReleaseGrace (requests the ingress sent before it saw the release), lets
// the running requests finish (at most DrainTimeout), and only then closes:
// closing a yamux session resets every stream on it. ServeIngress returns
// after that.
//
// A refused claim (not declared in endpoints.yml, held by another
// application, a reserved prefix, a certificate that names no application, or
// a task that is stopping) closes the session; it is dialled again with
// backoff, so a claim the next deploy declares is taken without a restart.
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
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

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

// Options configure ServeIngress.
type Options struct {
	// Prefixes to claim, as declared in endpoints.yml. Required.
	Prefixes []string
	// Handler answers the public requests. Required. It receives only
	// requests whose path lies inside a claimed prefix, after the checks of
	// guard.go; still give it only the public routes, never the service's
	// whole mux.
	Handler http.Handler
	// Workload gives the workload certificate. Required.
	Workload Workload
	// Address is host:port of the public ingress; default
	// QITS_PUBLIC_ENDPOINT_HOST:QITS_PUBLIC_ENDPOINT_PORT.
	Address string
	// ServerName is the name the ingress's certificate must carry; default
	// QITS_PUBLIC_ENDPOINT_HOST (or the host of Address).
	ServerName string
	// Roots check the ingress's certificate; nil means the system roots, as
	// for any public site.
	Roots *x509.CertPool
	// Service and Version are sent in the claim, for the ingress's log.
	// Service defaults to OTEL_SERVICE_NAME.
	Service, Version string
	// ReleaseGrace is how long a session keeps accepting streams after it
	// sent release; default 1 s.
	ReleaseGrace time.Duration
	// DrainTimeout bounds the wait for running requests; default 20 s.
	DrainTimeout time.Duration
	// Log defaults to slog.Default().
	Log *slog.Logger
	// Resolver looks up QITS_PUBLIC_SESSION_HOST; nil means
	// net.DefaultResolver. It is not asked without that variable or with
	// Address set.
	Resolver Resolver

	// PublicHost is the Host and X-Forwarded-Host the Handler sees. If it is
	// set, that holds for every request, whatever host the client named.
	// Default: the public host and port of the deployer, for a request whose
	// Host is not one that ServeIngress passes on.
	PublicHost string
	// The bounds on what the ingress sends (guard.go). 0 means the default;
	// a negative value refuses to start: no value turns a bound off.
	MaxHeaderBytes int
	MaxBodyBytes   int64
	HeaderTimeout  time.Duration
	BodyTimeout    time.Duration
	IdleTimeout    time.Duration
	WriteTimeout   time.Duration
	// MaxRequestDuration ends every request this long after it came, the
	// answer included (event streams too); default 5 minutes.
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

const (
	ingressPeerName = "public-ingress"
	ingressLogKey   = "publicIngress"
)

type claimer struct {
	opts     Options
	instance string
	addr     string
	log      *slog.Logger
	extra    map[string]bool
	hosts    map[string]string // guard.hosts
	wg       sync.WaitGroup
	// gate caps the streams of every session together: a host that sends
	// goaway and makes the client dial again gets no fresh cap.
	gate *gate

	// Tests may override these to verify the no-claim grace without waiting.
	noClaimGrace time.Duration
	firstBackoff time.Duration
	now          func() time.Time

	// sessionHost names the addresses to register at; "" keeps one session,
	// dialled at addr. The rest is used only with it (sessionhost.go).
	sessionHost string
	port        string
	resolver    Resolver
	lookupEvery time.Duration

	mu sync.Mutex
	// live are the sessions that are open, the oldest first.
	live []*held
	// addresses are those dialled now; a session elsewhere is at an address
	// that is gone.
	addresses []netip.Addr
	// outages are the times without a claim, by the address dialled; the zero
	// Addr is the one by name (sessionhost.go).
	outages map[netip.Addr]outage
}

// target is where a loop dials.
type target struct {
	addr netip.Addr // zero: by name
	dial string     // host:port
	log  *slog.Logger
}

// held is one session, from its dial on.
type held struct {
	started time.Time
	// events are its goaway and its end; room for both, so that a session no
	// loop watches never waits.
	events chan outcome

	// Guarded by claimer.mu.
	ys *yamux.Session
	// at is the address of its ingress; zero without a session host, so that
	// all sessions count together then.
	at      netip.Addr
	claimed bool
	leaving bool     // it had its goaway
	watched bool     // a loop waits for its events
	ended   *outcome // how it ended, once it did
}

// MaxSessions is how many sessions live at once at one address of the public
// ingress: the current one and one that serves on after its goaway. A newer
// one closes the oldest.
const MaxSessions = 2

// track adds a session and closes the oldest at its address beyond
// MaxSessions, and the oldest of all beyond maxSessionsInAll, one at an
// address that is gone first. It refuses when dialling stopped meanwhile while
// ctx goes on: another loop may be dialling that address already.
func (c *claimer) track(ctx, dialling context.Context, h *held) bool {
	c.mu.Lock()
	if dialling.Err() != nil && ctx.Err() == nil {
		c.mu.Unlock()
		return false
	}
	c.live = append(c.live, h)
	var closing []*held
	closeAt := func(i int) {
		closing = append(closing, c.live[i])
		c.live = slices.Delete(c.live, i, i+1)
	}
	here := func(x *held) bool { return x.at == h.at }
	n := 0
	for _, x := range c.live {
		if here(x) {
			n++
		}
	}
	for ; n > MaxSessions; n-- {
		closeAt(slices.IndexFunc(c.live, here))
	}
	excess := len(closing) // those of one address
	for len(c.live) > maxSessionsInAll {
		closeAt(max(0, slices.IndexFunc(c.live, func(x *held) bool { return !slices.Contains(c.addresses, x.at) })))
	}
	c.mu.Unlock()
	for i, old := range closing {
		log := c.log
		if old.at.IsValid() {
			log = log.With("address", old.at.String())
		}
		if i < excess {
			log.Warn("more than two sessions with "+ingressPeerName+"; the oldest is closed", "maxSessions", MaxSessions)
		} else {
			log.Warn("too many sessions over all addresses of "+ingressPeerName+"; the oldest is closed", "maxSessions", maxSessionsInAll)
		}
		_ = old.ys.Close()
	}
	return true
}

func (c *claimer) untrack(h *held) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i := slices.Index(c.live, h); i >= 0 {
		c.live = slices.Delete(c.live, i, i+1)
	}
}

// takeOver gives a loop the session at addr that serves already, or nil.
func (c *claimer) takeOver(addr netip.Addr) *held {
	c.mu.Lock()
	defer c.mu.Unlock()
	h := c.serving(addr)
	if h != nil {
		h.watched = true
	}
	return h
}

// serving is the newest open session at addr that had no goaway, or nil. By
// name (the zero Addr) any address will do. mu is held.
func (c *claimer) serving(addr netip.Addr) *held {
	for _, h := range slices.Backward(c.live) {
		if !h.leaving && (!addr.IsValid() || h.at == addr) {
			return h
		}
	}
	return nil
}

// servingAt reports whether a session that a loop would take over is at addr.
func (c *claimer) servingAt(addr netip.Addr) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.serving(addr) != nil
}

// holdsClaim reports whether any session holds a claim, also one that had its
// goaway.
func (c *claimer) holdsClaim() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.ContainsFunc(c.live, func(h *held) bool { return h.claimed })
}

func (c *claimer) setAddresses(addrs []netip.Addr) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addresses = addrs
}

func newClaimer(opts Options) (*claimer, error) {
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
		return nil, errors.New("publicclaim: no address: set Options.Address or " + EnvEndpointHost + "/" + EnvEndpointPort)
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
	log = log.With("prefixes", strings.Join(opts.Prefixes, ","), ingressLogKey, opts.Address)
	instance, _ := os.Hostname()
	g := newGate(opts.MaxStreams, log)
	resolver := opts.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	return &claimer{opts: opts, instance: instance, addr: opts.Address, log: log, extra: extra, gate: g,
		resolver: resolver, lookupEvery: lookupInterval, outages: map[netip.Addr]outage{}}, nil
}

// outcome is what a session reports to its loop: a goaway while it still serves,
// or its end.
type outcome struct {
	goaway  bool
	claimed bool
	err     error
}

// run registers until ctx ends, then waits for every session's release and
// drain. They all begin with the end of ctx, so together they take one
// DrainTimeout.
func (c *claimer) run(ctx context.Context) {
	defer c.wg.Wait()
	if c.sessionHost == "" {
		c.loop(ctx, ctx, target{dial: c.addr, log: c.log})
		return
	}
	c.supervise(ctx)
}

// loop keeps one session at one target that is not stopping: it dials one, and
// dials again with backoff when that session's task says goaway or the session
// ends. A session that said goaway serves on until public-ingress ends it.
// Every dial waits the backoff, firstBackoff at least, so a host that answers
// each claim with goaway cannot make the client spin; it doubles to maxBackoff
// and starts again from firstBackoff only after a session that lasted
// maxBackoff.
//
// It begins with a session that is there already, if any. When dialling ends,
// loop returns and stops a dial or a backoff under way; its sessions live
// until ctx ends.
func (c *claimer) loop(ctx, dialling context.Context, to target) {
	initialBackoff := c.firstBackoff
	if initialBackoff <= 0 {
		initialBackoff = firstBackoff
	}
	grace := c.noClaimGrace
	if grace <= 0 {
		grace = noClaimWarnGrace
	}
	backoff := initialBackoff
	var lastDrop time.Time
	h := c.takeOver(to.addr)
	for {
		if h == nil {
			h = &held{started: c.clock(), events: make(chan outcome, 2), watched: true}
			c.wg.Add(1)
			go func(h *held) {
				defer c.wg.Done()
				claimed, err := c.hold(ctx, dialling, to, h, func() { h.events <- outcome{goaway: true} })
				c.end(h, outcome{claimed: claimed, err: err})
			}(h)
		}
		started := h.started
		var o outcome
		select {
		case <-dialling.Done():
			c.unwatch(h)
			return
		case o = <-h.events:
		}
		if dialling.Err() != nil {
			c.unwatch(h)
			return
		}
		if o.goaway {
			c.unwatch(h)
		}
		h = nil
		now := c.clock()
		if (o.goaway || o.claimed) && now.Sub(started) >= maxBackoff {
			backoff = initialBackoff
		}
		if o.goaway || o.claimed {
			c.outageOver(to.addr)
		}
		if o.goaway {
			to.log.Info("the "+ingressPeerName+" task is stopping; dialling a new session after the backoff, the old one serves until it ends", "backoff", backoff)
		}
		switch {
		case o.claimed && o.err != nil:
			// A claimed session that dropped: say why, at most once a second.
			if lastDrop.IsZero() || now.Sub(lastDrop) >= time.Second {
				lastDrop = now
				to.log.Info("the session with "+ingressPeerName+" ended; dialling again with backoff", "reason", o.err, "backoff", backoff)
			}
		case o.err != nil:
			began, warn, since := c.stillOut(to.addr, now, grace)
			if began {
				to.log.Info("no claim on "+ingressPeerName+"; dialling again with backoff. Said once until a claim succeeds.", "error", o.err)
			} else if warn {
				to.log.Warn("still no claim on "+ingressPeerName+"; check that "+ingressPeerName+" is up and declares this service's prefixes in endpoints.yml", "error", o.err, "since", since)
			}
		}
		select {
		case <-dialling.Done():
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
	// Server refused it; "" means public-ingress.
	Server string
}

func (e *RefusedError) Error() string {
	name := e.Server
	if name == "" {
		name = ingressPeerName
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

// hold dials to and runs the session h there until it ends or ctx ends (then
// it releases and drains). The end of dialling stops only the dial. claimed
// reports whether the claim was granted. goaway is called once when the task
// says it is stopping; the session serves on. A goaway before the answer is
// reported once the claim is granted.
func (c *claimer) hold(ctx, dialling context.Context, to target, h *held, goaway func()) (claimed bool, err error) {
	log := to.log
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 10 * time.Second},
		Config: &tls.Config{
			MinVersion:           tls.VersionTLS13,
			ServerName:           c.opts.ServerName,
			RootCAs:              c.opts.Roots,
			GetClientCertificate: c.opts.Workload.GetClientCertificate,
			NextProtos:           []string{IngressALPN},
		},
	}
	dialCtx, cancel := context.WithTimeout(dialling, 15*time.Second)
	raw, err := dialer.DialContext(dialCtx, "tcp", to.dial)
	cancel()
	if err != nil {
		return false, fmt.Errorf("publicclaim: dial: %w", err)
	}
	conn := raw.(*tls.Conn)
	if p := conn.ConnectionState().NegotiatedProtocol; p != IngressALPN {
		_ = conn.Close()
		return false, fmt.Errorf("publicclaim: %s does not speak %s", ingressPeerName, IngressALPN)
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
	h.ys = ys
	if c.sessionHost != "" {
		h.at = remoteAddr(conn)
		if !to.addr.IsValid() {
			log = log.With("address", h.at.String())
		}
	}
	if !c.track(ctx, dialling, h) {
		return false, errors.New("publicclaim: the address is not dialled any more")
	}
	defer c.untrack(h)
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
				c.mu.Lock()
				h.claimed, h.leaving = true, early
				// Here too: no loop may be watching any more. By name any
				// ingress would do, so that outage is over as well.
				delete(c.outages, h.at)
				delete(c.outages, netip.Addr{})
				c.mu.Unlock()
				log.Info("claimed public prefixes", ingressLogKey+"Task", cut(m.Task))
			case "refused":
				stop()
				return false, &RefusedError{Reason: m.Reason, Prefix: m.Prefix, Server: ingressPeerName}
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
	revoked := &revokedLog{from: ingressPeerName}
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
					why = errors.New("the connection to " + ingressPeerName + " closed")
				}
				return true, fmt.Errorf("publicclaim: the session ended: %w (streams refused over the cap: %d)",
					why, lc.Refused())
			}
			switch m.Op {
			case "goaway":
				if !movedOn {
					movedOn = true
					c.mu.Lock()
					h.leaving = true
					c.mu.Unlock()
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
