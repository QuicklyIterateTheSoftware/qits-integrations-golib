package publicclaim

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"
)

// EnvSessionHost names the ingresses themselves: a name whose IPv4 addresses
// are those of every ingress that serves now. While the public ingress moves
// to another node there are two, and a service has to be registered at both.
// It is optional: without it ServeIngress keeps one session, dialled by the
// public host name.
//
// Only the address comes from it. The certificate is still checked for the
// public host, so whoever answers this lookup cannot take the place of the
// ingress.
const EnvSessionHost = "QITS_PUBLIC_SESSION_HOST"

const (
	// maxAddresses is how many ingresses ServeIngress registers at.
	maxAddresses = 2
	// maxSessionsInAll bounds the sessions over all addresses.
	maxSessionsInAll = maxAddresses * MaxSessions
	lookupInterval   = 30 * time.Second
	lookupTimeout    = 5 * time.Second
	// outageMemory is how long the outage of an address that is gone is kept.
	outageMemory = 10 * time.Minute
)

// Resolver looks up the IPv4 addresses of QITS_PUBLIC_SESSION_HOST; a
// *net.Resolver is one. It is asked with the network "ip4" and must return
// when ctx ends.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// sessionHostFromEnv is the name to look up, or "" without one. ok is false
// when the value is not a host name.
func sessionHostFromEnv() (name string, ok bool) {
	name = strings.TrimSpace(os.Getenv(EnvSessionHost))
	if name == "" {
		return "", true
	}
	if _, err := netip.ParseAddr(name); err == nil || !endpointHost.MatchString(name) {
		return name, false
	}
	return name, true
}

// lookup is one lookup of the session host: its IPv4 addresses, sorted,
// without duplicates, at least one.
func (c *claimer) lookup(ctx context.Context) ([]netip.Addr, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	found, err := c.resolver.LookupNetIP(ctx, "ip4", c.sessionHost)
	if err != nil {
		return nil, err
	}
	var addrs []netip.Addr
	for _, a := range found {
		if a = a.Unmap(); a.Is4() {
			addrs = append(addrs, a)
		}
	}
	if len(addrs) == 0 {
		return nil, errors.New("the name has no IPv4 address")
	}
	slices.SortFunc(addrs, netip.Addr.Compare)
	return slices.Compact(addrs), nil
}

// supervisor decides where the claimer registers: one loop at each address
// of the session host, or one loop by the public host name while there is no
// address to use. Only its own goroutine touches it.
//
// A loop owns dialling, not sessions. A stopped loop leaves its session
// serving, and a loop that starts takes over a session that is there already
// (claimer.takeOver). That is how a session made by name becomes that of its
// address, and how an address that comes back finds its session again.
type supervisor struct {
	c *claimer
	// loops are the running ones; the zero Addr is the one by name.
	loops map[netip.Addr]*runningLoop
	// failing: the last lookup failed, and that was said.
	failing bool
	// tooMany is the last set of addresses that was more than maxAddresses.
	tooMany []netip.Addr
}

type runningLoop struct {
	stop context.CancelFunc
	done chan struct{}
}

// supervise looks the session host up, now and every lookupInterval, until
// ctx ends.
func (c *claimer) supervise(ctx context.Context) {
	s := &supervisor{c: c, loops: map[netip.Addr]*runningLoop{}}
	tick := time.NewTicker(c.lookupEvery)
	defer tick.Stop()
	for {
		addrs, err := c.lookup(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.lookupFailed(ctx, err)
		} else {
			s.lookupFound(ctx, addrs)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// lookupFailed keeps the addresses of the last lookup. Only when no session
// holds a claim, so that nothing can be lost, it registers by name again.
func (s *supervisor) lookupFailed(ctx context.Context, err error) {
	if !s.failing {
		s.failing = true
		s.c.log.Info("the addresses of the public ingress could not be looked up; the sessions stay as they are, and without any the public host name is dialled. Said once until a lookup succeeds.",
			"sessionHost", s.c.sessionHost, "error", err)
	}
	if _, byName := s.loops[netip.Addr{}]; byName || s.c.holdsClaim() {
		return
	}
	s.register(ctx, []netip.Addr{{}})
}

func (s *supervisor) lookupFound(ctx context.Context, addrs []netip.Addr) {
	s.failing = false
	if len(addrs) > maxAddresses {
		all := addrs
		addrs = s.choose(addrs)
		if !slices.Equal(all, s.tooMany) {
			s.tooMany = all
			s.c.log.Warn("the public ingress has more addresses than this service registers at; the others are not dialled",
				"sessionHost", s.c.sessionHost, "addresses", fmt.Sprint(all), "dialled", fmt.Sprint(addrs))
		}
	}
	s.register(ctx, addrs)
}

// choose takes maxAddresses of the sorted addrs: first those with a loop, then
// those where a session serves, then the lowest.
func (s *supervisor) choose(addrs []netip.Addr) []netip.Addr {
	rank := func(a netip.Addr) int {
		if _, ok := s.loops[a]; ok {
			return 0
		}
		if s.c.servingAt(a) {
			return 1
		}
		return 2
	}
	chosen := slices.Clone(addrs)
	slices.SortStableFunc(chosen, func(a, b netip.Addr) int { return rank(a) - rank(b) })
	return chosen[:maxAddresses]
}

// register makes the loops those of addrs. A loop that is there already is
// not touched.
func (s *supervisor) register(ctx context.Context, addrs []netip.Addr) {
	// First, so that a session that ends from now on is known to be at an
	// address that is gone.
	s.c.setAddresses(addrs)
	var last outage
	for a, l := range s.loops {
		if slices.Contains(addrs, a) {
			continue
		}
		// Waited for: only one loop at a time reads the events of a session.
		l.stop()
		<-l.done
		delete(s.loops, a)
		if o := s.c.pauseOutage(a); o.longerThan(last, s.c.clock()) {
			last = o
		}
		if a.IsValid() {
			s.c.log.Info("the public ingress has left an address; it is not dialled again, and a session there serves until that ingress ends it", "address", a.String())
		}
	}
	if s.c.holdsClaim() || len(s.loops) > 0 {
		last = outage{}
	}
	for _, a := range addrs {
		if _, ok := s.loops[a]; ok {
			continue
		}
		to := target{dial: s.c.addr, log: s.c.log}
		if a.IsValid() {
			to = target{addr: a, dial: net.JoinHostPort(a.String(), s.c.port), log: s.c.log.With("address", a.String())}
			to.log.Info("registering at an address of the public ingress", "sessionHost", s.c.sessionHost)
		}
		dialling, stop := context.WithCancel(ctx)
		s.c.resumeOutage(a, last)
		l := &runningLoop{stop: stop, done: make(chan struct{})}
		s.loops[a] = l
		s.c.wg.Add(1)
		go func() {
			defer s.c.wg.Done()
			defer close(l.done)
			s.c.loop(ctx, dialling, to)
		}()
	}
}

// outage is the time without a claim at one address, and what was said of it.
// It goes on when the address comes back, or when all that changed is how the
// ingress is dialled; else its WARN would never come while the lookups flap.
// The time in which the address was gone does not count.
type outage struct {
	since  time.Time
	left   time.Time // when the address went; zero while it is dialled
	away   time.Duration
	warned bool
}

func (o outage) lasted(now time.Time) time.Duration { return now.Sub(o.since) - o.away }

// longerThan: the zero outage is none, and shorter than any.
func (o outage) longerThan(p outage, now time.Time) bool {
	return !o.since.IsZero() && (p.since.IsZero() || o.lasted(now) > p.lasted(now))
}

// stillOut counts a failure at addr: whether an outage began with it, or its
// WARN is due now, and since when it lasts.
func (c *claimer) stillOut(addr netip.Addr, now time.Time, grace time.Duration) (began, warn bool, since time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	o, goesOn := c.outages[addr]
	if !goesOn {
		o.since = now
	}
	warn = !o.warned && o.lasted(now) >= grace
	o.warned = o.warned || warn
	c.outages[addr] = o
	return !goesOn, warn, o.since
}

func (c *claimer) outageOver(addr netip.Addr) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.outages, addr)
}

// pauseOutage keeps the outage of an address that is not dialled any more, and
// gives it as it was, or the zero one.
func (c *claimer) pauseOutage(addr netip.Addr) outage {
	c.mu.Lock()
	defer c.mu.Unlock()
	o, ok := c.outages[addr]
	if ok {
		paused := o
		paused.left = c.clock()
		c.outages[addr] = paused
	}
	return o
}

// resumeOutage goes on with the outage addr had before it went, or with
// inherited if that is longer. It forgets those that are too old.
func (c *claimer) resumeOutage(addr netip.Addr, inherited outage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock()
	for a, o := range c.outages {
		if !o.left.IsZero() && now.Sub(o.left) > outageMemory {
			delete(c.outages, a)
		}
	}
	o := c.outages[addr]
	if !o.left.IsZero() {
		o.away += now.Sub(o.left)
		o.left = time.Time{}
	}
	if inherited.longerThan(o, now) {
		o = inherited
	}
	if !o.since.IsZero() {
		c.outages[addr] = o
	}
}

// end reports the end of a session: to the loop that watches it, or, at an
// address that is gone, to the log.
func (c *claimer) end(h *held, o outcome) {
	c.mu.Lock()
	h.ended = &o
	unseen := !h.watched && c.gone(h)
	c.mu.Unlock()
	h.events <- o
	if unseen {
		c.logEndWhereGone(h, o)
	}
}

// unwatch is called by a loop that reads no more events of h. If h has ended
// already, end left it to the loop to say so.
func (c *claimer) unwatch(h *held) {
	c.mu.Lock()
	h.watched = false
	o := h.ended
	unseen := o != nil && c.gone(h)
	c.mu.Unlock()
	if unseen {
		c.logEndWhereGone(h, *o)
	}
}

// gone reports whether h is at an address that is gone; mu is held. While the
// ingress is dialled by name, none is.
func (c *claimer) gone(h *held) bool {
	return h.at.IsValid() && !slices.Contains(c.addresses, h.at) && !slices.Contains(c.addresses, netip.Addr{})
}

func (c *claimer) logEndWhereGone(h *held, o outcome) {
	if o.claimed && o.err != nil {
		c.log.Info("the session at an address that the public ingress has left ended; it is not dialled again", "address", h.at.String(), "reason", o.err)
	}
}

func (c *claimer) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// remoteAddr is the IP address at the other end of conn, or the zero Addr.
func remoteAddr(conn net.Conn) netip.Addr {
	if a, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
		return a.AddrPort().Addr().Unmap()
	}
	return netip.Addr{}
}
