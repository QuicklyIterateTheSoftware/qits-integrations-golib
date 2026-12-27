package publicclaim

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ingressName is the public host of the project qits in these tests.
const ingressName = "qits.public.example.test"

func endpointEnv(t *testing.T, host, port string) {
	t.Helper()
	t.Setenv(EnvEndpointHost, host)
	t.Setenv(EnvEndpointPort, port)
}

// Without the deployer's variables the new client does nothing, whatever else
// is set; with half of them, or nonsense, it says so.
func TestServeIngressNeedsTheDeployersVariables(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.test")
	dials := atomic.Int32{}
	opts := Options{Prefixes: []string{"/a"}, Handler: answer("x", 0), Workload: countingWorkload{&dials}, Address: "127.0.0.1:1"}
	for _, tc := range []struct {
		host, port string
		ok         bool
	}{
		{"", "", true},
		{" ", "", true},
		{ingressName, "", false},
		{"", "8443", false},
		{ingressName, "0", false},
		{ingressName, "65536", false},
		{ingressName, "https", false},
		{ingressName + ":8443", "8443", false},
		{"https://" + ingressName, "8443", false},
		{"localhost", "8443", false},
	} {
		endpointEnv(t, tc.host, tc.port)
		if err := ServeIngress(context.Background(), opts); (err == nil) != tc.ok {
			t.Errorf("host %q port %q: %v", tc.host, tc.port, err)
		}
	}
	if n := dials.Load(); n != 0 {
		t.Errorf("it asked %d times for the certificate", n)
	}
}

type countingWorkload struct{ n *atomic.Int32 }

func (w countingWorkload) GetClientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	w.n.Add(1)
	return &tls.Certificate{}, nil
}

func TestTheDefaultsAtTheIngress(t *testing.T) {
	base := Options{Prefixes: []string{"/a"}, Handler: answer("x", 0), Workload: workload{}}
	for _, tc := range []struct{ port, address, publicHost string }{
		{"8443", ingressName + ":8443", ingressName + ":8443"},
		// A browser leaves out 443, and the ingress may move there (qits-4988).
		{"443", ingressName + ":443", ingressName},
	} {
		c, err := newClaimerAt(publicIngress, atEndpoint(base, ingressName, tc.port))
		if err != nil {
			t.Fatal(err)
		}
		if c.opts.Address != tc.address || c.opts.ServerName != ingressName || c.opts.PublicHost != tc.publicHost || c.opts.Roots != nil {
			t.Errorf("port %s: %q %q %q", tc.port, c.opts.Address, c.opts.ServerName, c.opts.PublicHost)
		}
	}
	// The deployer's variables change nothing for the client of qits-public.
	endpointEnv(t, ingressName, "8443")
	t.Setenv("QITS_DOMAIN", "example.test")
	c, err := newClaimer(base)
	if err != nil {
		t.Fatal(err)
	}
	if c.to.alpn != "qits-public/1" || c.opts.Address != publicName+":443" || c.opts.ServerName != publicName || c.opts.PublicHost != publicName {
		t.Errorf("the client of qits-public: %+v", c.opts)
	}
}

// both runs the two clients in one process, as a service does, until the test
// ends: to old at qits-public and to new at the ingress.
func both(t *testing.T, p *pki, old, new string, h http.Handler, log *slog.Logger) {
	t.Helper()
	_, port, _ := net.SplitHostPort(new)
	endpointEnv(t, ingressName, port)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 2)
	opts := Options{Prefixes: []string{"/svc/api/public"}, Handler: h, Workload: workload{p.leaf(t, nil, "application:svc")},
		Roots: p.pool, Log: log, ReleaseGrace: 50 * time.Millisecond, DrainTimeout: 5 * time.Second}
	at := func(addr, name string) Options { o := opts; o.Address, o.ServerName = addr, name; return o }
	go func() { done <- Serve(ctx, at(old, publicName)) }()
	go func() { done <- ServeIngress(ctx, at(new, "")) }()
	t.Cleanup(func() {
		cancel()
		for range 2 {
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("a client did not end")
			}
		}
	})
}

func ask(t *testing.T, f *fakePublic) (int, string) {
	t.Helper()
	res, err := http.Get(f.front.URL + "/svc/api/public/x")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(raw)
}

// Both hosts at once, and the handler sees the host each request came for.
func TestBothClientsServeAndTheHandlerSeesItsHost(t *testing.T) {
	p := newPKI(t)
	old := newFakePublic(t, p, "127.0.0.1", "0")
	new := newFakeAt(t, p, "127.0.0.1", "0", IngressALPN, ingressName)
	both(t, p, old.addr, new.addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Host+" "+r.Header.Get("X-Forwarded-Host"))
	}), nil)
	eventually(t, "both claims", func() bool { return old.live() == 1 && new.live() == 1 })
	_, port, _ := net.SplitHostPort(new.addr)
	for f, want := range map[*fakePublic]string{old: publicName, new: ingressName + ":" + port} {
		if code, body := ask(t, f); code != 200 || body != want+" "+want {
			t.Errorf("%d %q, want %q twice", code, body, want)
		}
	}
}

// Whatever goes wrong at one of the two, the other holds its one session and
// answers.
func TestTroubleAtOneLeavesTheOther(t *testing.T) {
	trouble := map[string]func(*testing.T, *pki, string, string) string{
		"nobody listens": func(t *testing.T, _ *pki, _, _ string) string {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			_ = ln.Close()
			return ln.Addr().String()
		},
		"accepts and says nothing": func(t *testing.T, _ *pki, _, _ string) string {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ln.Close() })
			return ln.Addr().String()
		},
		"speaks the other protocol": func(t *testing.T, p *pki, alpn, name string) string {
			other := map[string]string{ALPN: IngressALPN, IngressALPN: ALPN}[alpn]
			return newFakeAt(t, p, "127.0.0.1", "0", other, name).addr
		},
		"refuses": func(t *testing.T, p *pki, alpn, name string) string {
			f := newFakeAt(t, p, "127.0.0.1", "0", alpn, name)
			f.refuse.Store(true)
			return f.addr
		},
		"says goaway to every claim": func(t *testing.T, p *pki, alpn, name string) string {
			f := newFakeAt(t, p, "127.0.0.1", "0", alpn, name)
			f.goawayOnClaim.Store(true)
			return f.addr
		},
	}
	for what, broken := range trouble {
		for _, tc := range []struct{ healthy, name, alpn, brokenName, brokenALPN string }{
			{"qits-public", publicName, ALPN, ingressName, IngressALPN},
			{"public-ingress", ingressName, IngressALPN, publicName, ALPN},
		} {
			t.Run(what+", healthy "+tc.healthy, func(t *testing.T) {
				p := newPKI(t)
				healthy := newFakeAt(t, p, "127.0.0.1", "0", tc.alpn, tc.name)
				bad := broken(t, p, tc.brokenALPN, tc.brokenName)
				old, new := healthy.addr, bad
				if tc.alpn == IngressALPN {
					old, new = bad, healthy.addr
				}
				both(t, p, old, new, answer("svc", 0), slog.New(slog.NewTextHandler(io.Discard, nil)))
				eventually(t, "the healthy claim", func() bool { return healthy.live() == 1 })
				// Long enough for the other to fail and dial again.
				for end := time.Now().Add(1200 * time.Millisecond); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
					if code, body := ask(t, healthy); code != 200 {
						t.Fatalf("%d %s", code, body)
					}
				}
				if n := healthy.claims.Load(); n != 1 {
					t.Errorf("%d claims at the healthy one, want 1", n)
				}
			})
		}
	}
}

// The log and the errors name the ingress they are about.
func TestTheLogNamesTheIngress(t *testing.T) {
	p := newPKI(t)
	f := newFakeAt(t, p, "127.0.0.1", "0", IngressALPN, ingressName)
	f.refuse.Store(true)
	_, port, _ := net.SplitHostPort(f.addr)
	endpointEnv(t, ingressName, port)
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	if err := ServeIngress(ctx, Options{Prefixes: []string{"/svc"}, Handler: answer("x", 0), Roots: p.pool, Address: f.addr,
		Workload: workload{p.leaf(t, nil, "application:svc")}, Log: slog.New(slog.NewTextHandler(&out, nil))}); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); !strings.Contains(s, "no claim on public-ingress") ||
		!strings.Contains(s, "public-ingress refused the claim of /svc: not-declared") || strings.Contains(s, "qits-public") {
		t.Errorf("log: %s", s)
	}
}

// oldName is the alias of ingressName.
const oldName = "public.qits.example.test"

func TestOnlyThePublicHostOfQitsHasAnAlias(t *testing.T) {
	for host, want := range map[string]string{
		ingressName:                  oldName,
		"nodes.public.example.test":  "",
		"qits.public.test":           "public.qits.test",
		"qits.public":                "",
		"public.example.test":        "",
		"a.qits.public.example.test": "",
		"qits.publicity.example":     "",
		"qits.example.test":          "",
	} {
		if got := aliasOf(host); got != want {
			t.Errorf("%s: %q, want %q", host, got, want)
		}
		if n, want := len(ingressHosts(host)), map[bool]int{true: 3, false: 6}[want == ""]; n != want {
			t.Errorf("%s: %d values pass, want %d", host, n, want)
		}
	}
}

// seenHosts is a handler that keeps the requests it got.
type seenHosts chan *http.Request

func (s seenHosts) ServeHTTP(_ http.ResponseWriter, r *http.Request) { s <- r }

// sees sends a raw request over f's session and returns the Host the handler
// saw, or "" when none came. The other forwarded headers must agree with it.
func (s seenHosts) sees(t *testing.T, f *fakePublic, raw string) string {
	t.Helper()
	code := status((&hostileHost{ys: f.pick().ys}).send(t, raw))
	select {
	case r := <-s:
		if got := r.Header.Values("X-Forwarded-Host"); len(got) != 1 || got[0] != r.Host {
			t.Errorf("X-Forwarded-Host %q beside Host %q", got, r.Host)
		}
		for _, n := range []string{"X-Forwarded-Port", "Forwarded"} {
			if v := r.Header.Values(n); len(v) != 0 {
				t.Errorf("%s: %q reached the handler", n, v)
			}
		}
		return r.Host
	default:
		if code != http.StatusBadRequest {
			t.Errorf("no request reached the handler, answered %d", code)
		}
		return ""
	}
}

// from is a request with these header lines, and forwarded headers that name
// another host.
func from(lines string) string {
	return "GET /svc/api/public/x HTTP/1.1\r\n" + lines +
		"X-Forwarded-Host: evil.example\r\nX-Forwarded-Port: 1\r\nForwarded: host=evil.example\r\n\r\n"
}

// passing are the Host values on the list, with what the handler sees.
var passing = map[string]string{
	ingressName:           ingressName,
	ingressName + ":443":  ingressName,
	ingressName + ":8443": ingressName + ":8443",
	oldName:               oldName,
	oldName + ":443":      oldName,
	oldName + ":8443":     oldName + ":8443",
}

// Through real sessions at both: the ingress passes on the host the client
// named if it is on the list, and qits-public never does.
func TestTheHandlerSeesTheHostTheClientNamed(t *testing.T) {
	p := newPKI(t)
	old := newFakePublic(t, p, "127.0.0.1", "0")
	new := newFakeAt(t, p, "127.0.0.1", "0", IngressALPN, ingressName)
	seen := make(seenHosts, 1)
	both(t, p, old.addr, new.addr, seen, nil)
	eventually(t, "both claims", func() bool { return old.live() == 1 && new.live() == 1 })
	_, port, _ := net.SplitHostPort(new.addr)
	fixed := ingressName + ":" + port

	for host, want := range passing {
		if got := seen.sees(t, new, from("Host: "+host+"\r\n")); got != want {
			t.Errorf("Host %q: the handler saw %q, want %q", host, got, want)
		}
		if got := seen.sees(t, old, from("Host: "+host+"\r\n")); got != publicName {
			t.Errorf("Host %q at qits-public: the handler saw %q", host, got)
		}
	}
	for _, host := range []string{
		"",
		"evil.example",
		"evil.example:8443",
		"nodes.public.example.test",
		"public.nodes.example.test",
		"public.example.test",
		"a." + ingressName,
		ingressName + ".evil.example",
		ingressName + ".",
		strings.ToUpper(ingressName),
		"Public.qits.example.test",
		ingressName + ":",
		ingressName + ":80",
		ingressName + ":0443",
		ingressName + ":8443:8443",
		ingressName + ":https",
		":8443",
		ingressName + "," + oldName,
		"[" + ingressName + "]:8443",
	} {
		if got := seen.sees(t, new, from("Host: "+host+"\r\n")); got != fixed {
			t.Errorf("Host %q: the handler saw %q, want %q", host, got, fixed)
		}
	}
	if got := seen.sees(t, new, "GET /svc/api/public/x HTTP/1.0\r\n\r\n"); got != fixed {
		t.Errorf("no Host: the handler saw %q, want %q", got, fixed)
	}
	// These end with a 400 before the handler, as at qits-public.
	for what, raw := range map[string]string{
		"two Host lines":  from("Host: " + ingressName + "\r\nHost: " + oldName + "\r\n"),
		"absolute target": "GET https://" + oldName + "/svc/api/public/x HTTP/1.1\r\nHost: " + ingressName + "\r\n\r\n",
		"no Host in 1.1":  from(""),
		"no host name":    from("Host: x@" + ingressName + "\r\n"),
	} {
		if got := seen.sees(t, new, raw); got != "" {
			t.Errorf("%s: the handler saw %q", what, got)
		}
	}
}

// PublicHost of the caller holds for every request, also at the ingress.
func TestThePublicHostOfTheCallerWins(t *testing.T) {
	p := newPKI(t)
	f := newFakeAt(t, p, "127.0.0.1", "0", IngressALPN, ingressName)
	endpointEnv(t, ingressName, "8443")
	seen := make(seenHosts, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- ServeIngress(ctx, Options{Prefixes: []string{"/svc/api/public"}, Handler: seen, Roots: p.pool, Address: f.addr,
			Workload: workload{p.leaf(t, nil, "application:svc")}, PublicHost: "own.example", ReleaseGrace: 10 * time.Millisecond})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	eventually(t, "the claim", func() bool { return f.live() == 1 })
	for host := range passing {
		if got := seen.sees(t, f, from("Host: "+host+"\r\n")); got != "own.example" {
			t.Errorf("Host %q: the handler saw %q", host, got)
		}
	}
}
