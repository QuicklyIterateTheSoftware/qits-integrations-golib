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
