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
	"os"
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

// publicName is the name qits-public's certificate carries in these tests.
const publicName = "public.qits.example.test"

// fakePublic is a qits-public task: the public port with the registration
// protocol (C3) and a front that routes a request round-robin to the sessions
// holding a claim, with a 503 and Retry-After when none does.
type fakePublic struct {
	t        *testing.T
	addr     string
	ln       net.Listener
	front    *httptest.Server
	alpn     string
	grant    string // the one prefix it grants
	refuse   atomic.Bool
	draining atomic.Bool
	// goawayOnClaim answers every granted claim with goaway at once.
	goawayOnClaim atomic.Bool
	mu            sync.Mutex
	sessions      []*fakeSession
	next          int
	claims        atomic.Int32
	releases      atomic.Int32
	// lines is every control line the clients sent, in order, each session's
	// marked with its number.
	lines   []string
	session int
}

type fakeSession struct {
	ys       *yamux.Session
	control  net.Conn
	released bool
}

func newFakePublic(t *testing.T, p *pki, host string, port string) *fakePublic {
	t.Helper()
	return newFakeAt(t, p, host, port, ALPN, publicName)
}

// newFakeAt is a fakePublic with the protocol name alpn and a certificate for
// name.
func newFakeAt(t *testing.T, p *pki, host, port, alpn, name string) *fakePublic {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil {
		t.Fatalf("cannot listen on %s:%s: %v", host, port, err)
	}
	f := &fakePublic{t: t, addr: ln.Addr().String(), ln: ln, alpn: alpn, grant: "/svc/api/public"}
	srvCert := p.leaf(t, []string{name}, "")
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{alpn},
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
		f.stop()
		f.front.Close()
	})
	return f
}

// stop ends the task: its port and every session, as a stopped container.
func (f *fakePublic) stop() {
	_ = f.ln.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sessions {
		_ = s.ys.Close()
	}
}

// goawayKeepGranting sends goaway on every session but grants new claims.
func (f *fakePublic) goawayKeepGranting() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sessions {
		write(s.control, Message{Op: "goaway"})
	}
}

// granted is every session holding a claim now, oldest first.
func (f *fakePublic) granted() []*fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*fakeSession(nil), f.sessions...)
}

// goaway says to every session that the task stops, and refuses new claims.
func (f *fakePublic) goaway() {
	f.draining.Store(true)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sessions {
		write(s.control, Message{Op: "goaway"})
	}
}

func (f *fakePublic) handle(tc *tls.Conn) {
	if err := tc.Handshake(); err != nil || tc.ConnectionState().NegotiatedProtocol != f.alpn {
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
	f.mu.Lock()
	f.session++
	n := f.session
	f.mu.Unlock()
	sc := bufio.NewScanner(control)
	sc.Buffer(make([]byte, 4096), 64<<10)
	for sc.Scan() {
		f.mu.Lock()
		f.lines = append(f.lines, fmt.Sprintf("%d %s", n, sc.Text()))
		f.mu.Unlock()
		var m Message
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			return
		}
		switch m.Op {
		case "claim":
			f.claims.Add(1)
			if host, _ := os.Hostname(); m.Instance != host {
				f.t.Errorf("the claim names instance %q, not the host name %q", m.Instance, host)
			}
			if f.draining.Load() {
				write(control, Message{Op: "refused", Reason: Draining})
				continue
			}
			if f.refuse.Load() || len(m.Prefixes) != 1 || m.Prefixes[0] != f.grant {
				write(control, Message{Op: "refused", Reason: NotDeclared, Prefix: m.Prefixes[0]})
				continue
			}
			f.mu.Lock()
			f.sessions = append(f.sessions, s)
			f.mu.Unlock()
			write(control, Message{Op: "claimed", Prefixes: m.Prefixes, Task: "task-" + f.addr})
			if f.goawayOnClaim.Load() {
				write(control, Message{Op: "goaway"})
			}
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

func startClient(t *testing.T, p *pki, addr string, name string, handler http.Handler, principal string) *client {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	c := &client{cancel: cancel, done: make(chan error, 1)}
	go func() {
		c.done <- Serve(ctx, Options{
			Prefixes: []string{"/svc/api/public"}, Handler: handler,
			Workload: workload{p.leaf(t, nil, principal)}, Roots: p.pool,
			Address: addr, ServerName: publicName, Service: name, Version: "1",
			ReleaseGrace: 50 * time.Millisecond, DrainTimeout: 5 * time.Second,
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

func get(url string) (int, string, error) {
	res, err := http.Get(url)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b), nil
}

// mesh stands in for swarm's routing mesh: one address, and each new
// connection goes to the task it points at now.
type mesh struct {
	addr   string
	mu     sync.Mutex
	target string
}

func newMesh(t *testing.T, target string) *mesh {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := &mesh{addr: ln.Addr().String(), target: target}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			m.mu.Lock()
			target := m.target
			m.mu.Unlock()
			go func() {
				out, err := net.Dial("tcp", target)
				if err != nil {
					_ = in.Close()
					return
				}
				go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
				_, _ = io.Copy(in, out)
				_ = in.Close()
			}()
		}
	}()
	return m
}

func (m *mesh) point(target string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.target = target
}

func TestAHandOverBetweenTwoClientsFailsNoRequest(t *testing.T) {
	p := newPKI(t)
	f := newFakePublic(t, p, "127.0.0.1", "0")
	// Requests take 100 ms, so some are running when the old client releases.
	old := startClient(t, p, f.addr, "old", answer("old", 100*time.Millisecond), "application:svc")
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
	startClient(t, p, f.addr, "new", answer("new", 100*time.Millisecond), "application:svc")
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

// A qits-public redeploy: the old task says goaway; the client dials the
// public name again at once, the mesh sends it to the new task (the first
// try still lands on the old one and is refused as draining), and the old
// session keeps serving the request it runs until the old task ends it.
func TestAGoawayMovesTheClaimToTheNextTaskAndFailsNoRequest(t *testing.T) {
	p := newPKI(t)
	oldTask := newFakePublic(t, p, "127.0.0.1", "0")
	newTask := newFakePublic(t, p, "127.0.0.1", "0")
	m := newMesh(t, oldTask.addr)
	entered, finish := make(chan struct{}, 1), make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/svc/api/public/slow" {
			entered <- struct{}{}
			<-finish
		}
		_, _ = io.WriteString(w, "svc "+r.URL.Path)
	})
	startClient(t, p, m.addr, "svc", handler, "application:svc")
	eventually(t, "the claim on the old task", func() bool { return oldTask.live() == 1 })

	slow := make(chan string, 1)
	go func() {
		code, body, err := get(oldTask.front.URL + "/svc/api/public/slow")
		slow <- fmt.Sprintf("%d %s %v", code, body, err)
	}()
	<-entered

	oldTask.goaway()
	eventually(t, "a refused try on the stopping task", func() bool { return oldTask.claims.Load() >= 2 })
	m.point(newTask.addr)
	eventually(t, "the claim on the new task", func() bool { return newTask.live() == 1 })
	if code, body, err := get(newTask.front.URL + "/svc/api/public/x"); err != nil || code != 200 || body != "svc /svc/api/public/x" {
		t.Fatalf("the new task: %d %q %v", code, body, err)
	}
	if oldTask.live() != 1 {
		t.Fatal("the client closed the old session itself; only the old task may end it")
	}
	close(finish)
	if got := <-slow; got != "200 svc /svc/api/public/slow <nil>" {
		t.Fatalf("the request running on the old task: %s", got)
	}
	oldTask.stop()
	time.Sleep(100 * time.Millisecond)
	if newTask.live() != 1 || newTask.claims.Load() != 1 {
		t.Fatalf("the old task's end disturbed the new session: live %d claims %d", newTask.live(), newTask.claims.Load())
	}
}

// qits-public restarts on the same address (a crash, or a stop-first
// update): the client claims again on the new process.
func TestTheClaimReturnsAfterQitsPublicRestarts(t *testing.T) {
	p := newPKI(t)
	first := newFakePublic(t, p, "127.0.0.1", "0")
	host, port, _ := net.SplitHostPort(first.addr)
	startClient(t, p, first.addr, "svc", answer("svc", 0), "application:svc")
	eventually(t, "the claim", func() bool { return first.live() == 1 })
	first.stop()
	time.Sleep(50 * time.Millisecond)
	second := newFakePublic(t, p, host, port)
	eventually(t, "the claim after the restart", func() bool { return second.live() == 1 })
	if code, body, err := get(second.front.URL + "/svc/api/public/x"); err != nil || code != 200 || body != "svc /svc/api/public/x" {
		t.Fatalf("%d %q %v", code, body, err)
	}
}

func TestALostSessionIsDialledAgain(t *testing.T) {
	p := newPKI(t)
	f := newFakePublic(t, p, "127.0.0.1", "0")
	startClient(t, p, f.addr, "svc", answer("svc", 0), "application:svc")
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
	startClient(t, p, f.addr, "svc", answer("svc", 0), "application:svc")
	eventually(t, "a second try", func() bool { return f.claims.Load() >= 2 })
	if code, _, _ := get(f.front.URL + "/svc/api/public/x"); code != 503 {
		t.Fatalf("%d", code)
	}
	f.refuse.Store(false) // the next deploy declares it
	eventually(t, "the claim", func() bool { return f.live() == 1 })
}

// The public name is checked like any public site: a server the roots do not
// vouch for, or one whose certificate does not name the public name, gets no
// claim.
func TestAServerOutsideTheRootsGetsNoClaim(t *testing.T) {
	p := newPKI(t)
	f := newFakePublic(t, p, "127.0.0.1", "0")
	other := newPKI(t)
	for name, o := range map[string]Options{
		"other roots": {Roots: other.pool, ServerName: publicName},
		"other name":  {Roots: p.pool, ServerName: "elsewhere.example.test"},
	} {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		o.Prefixes, o.Handler, o.Workload, o.Address = []string{"/svc/api/public"}, answer("x", 0), workload{p.leaf(t, nil, "application:svc")}, f.addr
		go func() { done <- Serve(ctx, o) }()
		time.Sleep(300 * time.Millisecond)
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if f.claims.Load() != 0 {
			t.Fatalf("%s: claimed through a server it must not trust", name)
		}
	}
}

func TestOptionsAreChecked(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "")
	p := newPKI(t)
	base := Options{Prefixes: []string{"/a"}, Handler: answer("x", 0), Workload: workload{p.leaf(t, nil, "application:a")}, Address: "public.qits.example.test:443"}
	for name, mutate := range map[string]func(*Options){
		"no prefixes":     func(o *Options) { o.Prefixes = nil },
		"relative prefix": func(o *Options) { o.Prefixes = []string{"a"} },
		"no handler":      func(o *Options) { o.Handler = nil },
		"no workload":     func(o *Options) { o.Workload = nil },
		"no address":      func(o *Options) { o.Address = "" },
		"bad address":     func(o *Options) { o.Address = "nohostport" },
	} {
		o := base
		mutate(&o)
		if err := Serve(context.Background(), o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The default is the public name, through the internet: no internal address.
func TestDefaults(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "")
	if DefaultAddress() != "" {
		t.Fatal(DefaultAddress())
	}
	t.Setenv("QITS_DOMAIN", "example.test")
	c, err := newClaimer(Options{Prefixes: []string{"/a"}, Handler: answer("x", 0), Workload: workload{}})
	if err != nil {
		t.Fatal(err)
	}
	if c.opts.Address != "public.qits.example.test:443" || c.opts.ServerName != "public.qits.example.test" || c.opts.Roots != nil {
		t.Fatalf("%s %s %v", c.opts.Address, c.opts.ServerName, c.opts.Roots)
	}
}

// The internal registration address (qits-3523, criterion 5) is gone: no
// tasks.<env>-qits-public name and no port 9443 in the package.
func TestNoInternalRegistrationAddressRemains(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		raw, err := os.ReadFile(e.Name())
		if err != nil {
			t.Fatal(err)
		}
		for _, banned := range []string{"tasks.", "9443", "-qits-public:"} {
			if strings.Contains(string(raw), banned) {
				t.Errorf("%s still holds %q", e.Name(), banned)
			}
		}
	}
}

func TestRefusedErrorNamesThePrefix(t *testing.T) {
	var err error = &RefusedError{Reason: HeldByOther, Prefix: "/a"}
	var r *RefusedError
	if !errors.As(err, &r) || !strings.Contains(err.Error(), "/a") {
		t.Fatal(err)
	}
}
