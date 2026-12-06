package publicclaim

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

// pki is a test CA with qits-public's server certificate and workload
// certificates.
type pki struct {
	ca     *x509.Certificate
	caKey  *ecdsa.PrivateKey
	pool   *x509.CertPool
	serial atomic.Int64
}

func newPKI(t *testing.T) *pki {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test anchors"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(der)
	p := &pki{ca: ca, caKey: key, pool: x509.NewCertPool()}
	p.pool.AddCert(ca)
	p.serial.Store(1)
	return p
}

func (p *pki) leaf(t *testing.T, dns []string, principal string) tls.Certificate {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(p.serial.Add(1)), Subject: pkix.Name{CommonName: "leaf"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: dns,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	if principal != "" {
		tmpl.URIs = []*url.URL{{Scheme: "urn", Opaque: "qits:principal:" + principal}}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.ca, &key.PublicKey, p.caKey)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

type workload struct{ c tls.Certificate }

func (w workload) GetClientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	return &w.c, nil
}

type anchors struct{ p *x509.CertPool }

func (a anchors) Pool() *x509.CertPool { return a.p }

// fakePublic is a qits-public task: the registration listener (C3) and a
// front that routes a request round-robin to the sessions holding a claim,
// with a 503 and Retry-After when none does.
type fakePublic struct {
	t        *testing.T
	addr     string
	front    *httptest.Server
	grant    string // the one prefix it grants
	refuse   atomic.Bool
	mu       sync.Mutex
	sessions []*fakeSession
	next     int
	claims   atomic.Int32
	releases atomic.Int32
}

type fakeSession struct {
	ys       *yamux.Session
	control  net.Conn
	released bool
}

func newFakePublic(t *testing.T, p *pki, host string, port string) *fakePublic {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil {
		t.Skipf("cannot listen on %s:%s: %v", host, port, err)
	}
	f := &fakePublic{t: t, addr: ln.Addr().String(), grant: "/svc/api/public"}
	srvCert := p.leaf(t, []string{"dev-qits-public"}, "application:qits-public")
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{ALPN},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: p.pool, Certificates: []tls.Certificate{srvCert}}
	go func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			go f.handle(tls.Server(raw, cfg))
		}
	}()
	f.front = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(func() {
		_ = ln.Close()
		f.front.Close()
		f.mu.Lock()
		for _, s := range f.sessions {
			_ = s.ys.Close()
		}
		f.mu.Unlock()
	})
	return f
}

func (f *fakePublic) handle(tc *tls.Conn) {
	if err := tc.Handshake(); err != nil || tc.ConnectionState().NegotiatedProtocol != ALPN {
		_ = tc.Close()
		return
	}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	ys, err := yamux.Server(tc, cfg)
	if err != nil {
		return
	}
	control, err := ys.AcceptStream()
	if err != nil {
		return
	}
	s := &fakeSession{ys: ys, control: control}
	sc := bufio.NewScanner(control)
	for sc.Scan() {
		var m Message
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			return
		}
		switch m.Op {
		case "claim":
			f.claims.Add(1)
			if f.refuse.Load() || len(m.Prefixes) != 1 || m.Prefixes[0] != f.grant {
				write(control, Message{Op: "refused", Reason: NotDeclared, Prefix: m.Prefixes[0]})
				continue
			}
			f.mu.Lock()
			f.sessions = append(f.sessions, s)
			f.mu.Unlock()
			write(control, Message{Op: "claimed", Prefixes: m.Prefixes, Task: "task-" + f.addr})
		case "release":
			f.releases.Add(1)
			f.mu.Lock()
			s.released = true
			f.mu.Unlock()
		}
	}
	f.mu.Lock()
	for i, x := range f.sessions {
		if x == s {
			f.sessions = append(f.sessions[:i], f.sessions[i+1:]...)
			break
		}
	}
	f.mu.Unlock()
}

func write(c net.Conn, m Message) {
	raw, _ := json.Marshal(m)
	_, _ = c.Write(append(raw, '\n'))
}

func (f *fakePublic) pick() *fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	var live []*fakeSession
	for _, s := range f.sessions {
		if !s.released && !s.ys.IsClosed() {
			live = append(live, s)
		}
	}
	if len(live) == 0 {
		return nil
	}
	f.next++
	return live[f.next%len(live)]
}

func (f *fakePublic) serve(w http.ResponseWriter, r *http.Request) {
	s := f.pick()
	if s == nil {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "the service of this path is not connected", http.StatusServiceUnavailable)
		return
	}
	stream, err := s.ys.OpenStream()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	tr := &http.Transport{DisableKeepAlives: true,
		DialContext: func(context.Context, string, string) (net.Conn, error) { return stream, nil }}
	out, _ := http.NewRequestWithContext(r.Context(), r.Method, "http://service"+r.URL.RequestURI(), r.Body)
	res, err := tr.RoundTrip(out)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer res.Body.Close()
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, res.Body)
}

func (f *fakePublic) live() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, s := range f.sessions {
		if !s.released && !s.ys.IsClosed() {
			n++
		}
	}
	return n
}

type client struct {
	cancel context.CancelFunc
	done   chan error
}

func startClient(t *testing.T, p *pki, port string, name string, resolve func(context.Context, string) ([]string, error), handler http.Handler, principal string) *client {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	c := &client{cancel: cancel, done: make(chan error, 1)}
	go func() {
		c.done <- Serve(ctx, Options{
			Prefixes: []string{"/svc/api/public"}, Handler: handler,
			Workload: workload{p.leaf(t, nil, principal)}, Anchors: anchors{p.pool},
			Address: "tasks.dev-qits-public:" + port, Service: name, Version: "1",
			ResolveEvery: 20 * time.Millisecond, ReleaseGrace: 50 * time.Millisecond, DrainTimeout: 5 * time.Second,
			Resolve: resolve,
		})
	}()
	t.Cleanup(func() { c.stop(t) })
	return c
}

func (c *client) stop(t *testing.T) {
	c.cancel()
	select {
	case err := <-c.done:
		if err != nil {
			t.Errorf("Serve: %v", err)
		}
		c.done <- nil
	case <-time.After(10 * time.Second):
		t.Error("Serve did not return after release and drain")
	}
}

func answer(name string, delay time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		_, _ = io.WriteString(w, name+" "+r.URL.Path)
	})
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func fixed(addrs ...string) func(context.Context, string) ([]string, error) {
	return func(_ context.Context, host string) ([]string, error) {
		if host != "tasks.dev-qits-public" {
			return nil, fmt.Errorf("unexpected host %s", host)
		}
		return addrs, nil
	}
}

func get(url string) (int, string, error) {
	res, err := http.Get(url)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b), nil
}

func TestAHandOverBetweenTwoClientsFailsNoRequest(t *testing.T) {
	p := newPKI(t)
	f := newFakePublic(t, p, "127.0.0.1", "0")
	_, port, _ := net.SplitHostPort(f.addr)
	// Requests take 100 ms, so some are running when the old client releases.
	old := startClient(t, p, port, "old", fixed("127.0.0.1"), answer("old", 100*time.Millisecond), "application:svc")
	eventually(t, "the old claim", func() bool { return f.live() == 1 })

	var failed, served atomic.Int32
	var seenNew atomic.Bool
	stopLoad := make(chan struct{})
	var load sync.WaitGroup
	for range 8 {
		load.Add(1)
		go func() {
			defer load.Done()
			for {
				select {
				case <-stopLoad:
					return
				default:
				}
				code, body, err := get(f.front.URL + "/svc/api/public/x")
				if err != nil || code != 200 {
					failed.Add(1)
					t.Errorf("a request failed: %d %q %v", code, body, err)
					continue
				}
				served.Add(1)
				if strings.HasPrefix(body, "new ") {
					seenNew.Store(true)
				}
			}
		}()
	}
	time.Sleep(200 * time.Millisecond)
	startClient(t, p, port, "new", fixed("127.0.0.1"), answer("new", 100*time.Millisecond), "application:svc")
	eventually(t, "the new claim", func() bool { return f.live() == 2 })
	time.Sleep(200 * time.Millisecond)
	old.stop(t) // release, drain, close
	eventually(t, "only the new client answers", seenNew.Load)
	time.Sleep(200 * time.Millisecond)
	close(stopLoad)
	load.Wait()
	if failed.Load() != 0 || served.Load() == 0 {
		t.Fatalf("served %d, failed %d", served.Load(), failed.Load())
	}
	if f.releases.Load() != 1 {
		t.Fatalf("releases %d", f.releases.Load())
	}
}

func TestOneSessionPerTask(t *testing.T) {
	p := newPKI(t)
	a := newFakePublic(t, p, "127.0.0.1", "0")
	_, port, _ := net.SplitHostPort(a.addr)
	b := newFakePublic(t, p, "127.0.0.2", port)
	var mu sync.Mutex
	tasks := []string{"127.0.0.1"}
	resolve := func(context.Context, string) ([]string, error) {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), tasks...), nil
	}
	startClient(t, p, port, "svc", resolve, answer("svc", 0), "application:svc")
	eventually(t, "a session to the first task", func() bool { return a.live() == 1 })
	mu.Lock()
	tasks = []string{"127.0.0.1", "127.0.0.2"}
	mu.Unlock()
	eventually(t, "a session to the new task", func() bool { return b.live() == 1 })
	time.Sleep(100 * time.Millisecond)
	if a.live() != 1 || b.live() != 1 || a.claims.Load() != 1 {
		t.Fatalf("sessions %d/%d, claims on the first %d", a.live(), b.live(), a.claims.Load())
	}
	for _, f := range []*fakePublic{a, b} {
		if code, body, err := get(f.front.URL + "/svc/api/public/x"); err != nil || code != 200 || body != "svc /svc/api/public/x" {
			t.Fatalf("%d %q %v", code, body, err)
		}
	}
}

func TestALostSessionIsDialledAgain(t *testing.T) {
	p := newPKI(t)
	f := newFakePublic(t, p, "127.0.0.1", "0")
	_, port, _ := net.SplitHostPort(f.addr)
	startClient(t, p, port, "svc", fixed("127.0.0.1"), answer("svc", 0), "application:svc")
	eventually(t, "the claim", func() bool { return f.live() == 1 })
	f.mu.Lock()
	_ = f.sessions[0].ys.Close()
	f.mu.Unlock()
	eventually(t, "a second claim", func() bool { return f.claims.Load() == 2 && f.live() == 1 })
}

func TestARefusedClaimIsTriedAgain(t *testing.T) {
	p := newPKI(t)
	f := newFakePublic(t, p, "127.0.0.1", "0")
	f.refuse.Store(true)
	_, port, _ := net.SplitHostPort(f.addr)
	startClient(t, p, port, "svc", fixed("127.0.0.1"), answer("svc", 0), "application:svc")
	eventually(t, "a second try", func() bool { return f.claims.Load() >= 2 })
	if code, _, _ := get(f.front.URL + "/svc/api/public/x"); code != 503 {
		t.Fatalf("%d", code)
	}
	f.refuse.Store(false) // the next deploy declares it
	eventually(t, "the claim", func() bool { return f.live() == 1 })
}

func TestAServerOutsideTheAnchorsGetsNoClaim(t *testing.T) {
	p := newPKI(t)
	f := newFakePublic(t, p, "127.0.0.1", "0")
	_, port, _ := net.SplitHostPort(f.addr)
	other := newPKI(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, Options{Prefixes: []string{"/svc/api/public"}, Handler: answer("x", 0),
			Workload: workload{p.leaf(t, nil, "application:svc")}, Anchors: anchors{other.pool},
			Address: "127.0.0.1:" + port, ResolveEvery: 20 * time.Millisecond})
	}()
	time.Sleep(300 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if f.claims.Load() != 0 {
		t.Fatal("claimed through a server the anchors do not vouch for")
	}
}

func TestOptionsAreChecked(t *testing.T) {
	p := newPKI(t)
	base := Options{Prefixes: []string{"/a"}, Handler: answer("x", 0), Workload: workload{p.leaf(t, nil, "application:a")}, Anchors: anchors{p.pool}}
	for name, mutate := range map[string]func(*Options){
		"no prefixes":     func(o *Options) { o.Prefixes = nil },
		"relative prefix": func(o *Options) { o.Prefixes = []string{"a"} },
		"no handler":      func(o *Options) { o.Handler = nil },
		"no workload":     func(o *Options) { o.Workload = nil },
		"no anchors":      func(o *Options) { o.Anchors = nil },
		"bad address":     func(o *Options) { o.Address = "nohostport" },
	} {
		o := base
		mutate(&o)
		if err := Serve(context.Background(), o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDefaults(t *testing.T) {
	t.Setenv("QITS_ENVIRONMENT", "")
	if DefaultAddress() != "tasks.dev-qits-public:9443" {
		t.Fatal(DefaultAddress())
	}
	t.Setenv("QITS_ENVIRONMENT", "prod")
	c, err := newClaimer(Options{Prefixes: []string{"/a"}, Handler: answer("x", 0), Workload: workload{}, Anchors: anchors{}})
	if err != nil {
		t.Fatal(err)
	}
	if c.opts.Address != "tasks.prod-qits-public:9443" || c.opts.ServerName != "prod-qits-public" {
		t.Fatalf("%s %s", c.opts.Address, c.opts.ServerName)
	}
}

func TestRefusedErrorNamesThePrefix(t *testing.T) {
	var err error = &RefusedError{Reason: HeldByOther, Prefix: "/a"}
	var r *RefusedError
	if !errors.As(err, &r) || !strings.Contains(err.Error(), "/a") {
		t.Fatal(err)
	}
}
