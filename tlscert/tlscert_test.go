package tlscert

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type issued struct {
	serial          int64
	names           []string
	notAfter        time.Time
	chainPEM, keyPE string
}

func issue(t *testing.T, serial int64, notAfter time.Time, names ...string) issued {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalPKCS8PrivateKey(key)
	return issued{serial, names, notAfter,
		string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}))}
}

func (c issued) hex() string { return big.NewInt(c.serial).Text(16) }

// fakeCertificates is API A1: it answers the current certificate to a
// bearer, 304 to its serial, 503 while it holds none.
type fakeCertificates struct {
	srv     *httptest.Server
	mu      sync.Mutex
	current *issued
	calls   atomic.Int32
	asked   []string
}

func newFake(t *testing.T) *fakeCertificates {
	f := &fakeCertificates{}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.asked = append(f.asked, r.Header.Get("If-None-Match"))
		if r.URL.Path != "/certificates/api/public-certificate" || r.Header.Get("Authorization") != "Bearer svc-token" {
			http.Error(w, "no", 403)
			return
		}
		if f.current == nil {
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{"error":"no certificate yet"}`))
			return
		}
		c := f.current
		if r.Header.Get("If-None-Match") == `"`+c.hex()+`"` {
			w.WriteHeader(304)
			return
		}
		w.Header().Set("ETag", `"`+c.hex()+`"`)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"kind": "public", "serial": c.hex(), "names": c.names, "notAfter": c.notAfter,
			"certificate": c.chainPEM, "chain": c.chainPEM, "key": c.keyPE, "staging": false,
		})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeCertificates) set(c issued) {
	f.mu.Lock()
	f.current = &c
	f.mu.Unlock()
}

type pool struct{ p *x509.CertPool }

func (p pool) Pool() *x509.CertPool { return p.p }

type token struct{}

func (token) Token(context.Context) (string, error) { return "svc-token", nil }

func (f *fakeCertificates) holder(t *testing.T, served ...string) *Holder {
	t.Helper()
	p := x509.NewCertPool()
	p.AddCert(f.srv.Certificate())
	if served == nil {
		served = []string{}
	}
	h, err := New(Options{StartWithoutFiles: true,
		URL: f.srv.URL + "/certificates/api/public-certificate", Tokens: token{}, Anchors: pool{p},
		ServedHosts: served, AllowedHosts: []string{f.srv.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func serialOf(t *testing.T, h *Holder) string {
	t.Helper()
	c, err := h.GetCertificate(&tls.ClientHelloInfo{ServerName: "ci.qits.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	return c.Leaf.SerialNumber.Text(16)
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

func run(t *testing.T, h *Holder) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.Run(ctx)
}

func clearEnv(t *testing.T) {
	t.Setenv(EnvCertFile, "")
	t.Setenv(EnvKeyFile, "")
	t.Setenv(EnvSerial, "")
	t.Setenv(EnvURL, "")
	t.Setenv(EnvAllowedHosts, "")
	t.Setenv("QITS_DOMAIN", "example.test")
}

// handOver writes c as the deployer's files and names them in the
// environment, as `tls: wildcard` does.
func handOver(t *testing.T, chainPEM, keyPEM, serial string) {
	t.Helper()
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "qits-tls.crt"), filepath.Join(dir, "qits-tls.key")
	if err := os.WriteFile(cert, []byte(chainPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte(keyPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvCertFile, cert)
	t.Setenv(EnvKeyFile, key)
	t.Setenv(EnvSerial, serial)
}

func TestABootWithNothingHoldsAPlaceholderUntilAFetch(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	h := f.holder(t, "ci.qits.example.test")
	if h.Ready() || h.Serial() != "" {
		t.Fatal("ready on a placeholder")
	}
	c, _ := h.GetCertificate(nil)
	if c == nil || c.Leaf.DNSNames[0] != "ci.qits.example.test" {
		t.Fatal("no placeholder to bind with")
	}
	run(t, h)
	time.Sleep(50 * time.Millisecond) // 503 for a while
	if h.Ready() {
		t.Fatal("ready while qits-certificates holds nothing")
	}
	f.set(issue(t, 0xa1, time.Now().Add(60*24*time.Hour), "*.qits.example.test"))
	eventually(t, "the fetched certificate", h.Ready)
	if serialOf(t, h) != "a1" || h.Serial() != "a1" {
		t.Fatalf("serial %s", serialOf(t, h))
	}
}

func TestTheDeployersCertificateIsServedFirst(t *testing.T) {
	c := issue(t, 0xd1, time.Now().Add(60*24*time.Hour), "*.qits.example.test")
	handOver(t, c.chainPEM, c.keyPE, "D1")
	f := newFake(t)
	h := f.holder(t)
	if !h.Ready() || serialOf(t, h) != "d1" {
		t.Fatalf("ready=%v", h.Ready())
	}
	// The first fetch asks with the serial held and keeps it on 304.
	f.set(c)
	if err := h.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.asked[len(f.asked)-1] != `"d1"` || serialOf(t, h) != "d1" {
		t.Fatalf("asked %v", f.asked)
	}
}

func TestAReloadNeedsNoRestart(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	f.set(issue(t, 1, time.Now().Add(60*24*time.Hour), "*.qits.example.test"))
	h := f.holder(t)
	run(t, h)
	eventually(t, "first", func() bool { return h.Serial() == "1" })
	f.set(issue(t, 2, time.Now().Add(90*24*time.Hour), "*.qits.example.test"))
	h.Refresh()
	eventually(t, "second", func() bool { return serialOf(t, h) == "2" })
}

func TestACoveredIssuedEventIsIgnored(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	f.set(issue(t, 1, time.Now().Add(60*24*time.Hour), "example.test", "*.qits.example.test"))
	h := f.holder(t, "ci.qits.example.test")
	if err := h.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	run(t, h)
	eventually(t, "the start fetch", func() bool { return f.calls.Load() >= 2 })
	before := f.calls.Load()
	f.set(issue(t, 2, time.Now().Add(90*24*time.Hour), "example.test", "*.qits.example.test", "*.newproject.example.test"))
	e := `{"kind":"public","serial":"2","previousSerial":"1","names":["example.test","*.qits.example.test","*.newproject.example.test"],"addedNames":["*.newproject.example.test"],"removedNames":[],"staging":false,"source":"ORDERED"}`
	if err := h.HandleEvent(EventIssued, []byte(e)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if f.calls.Load() != before || h.Serial() != "1" {
		t.Fatalf("fetched on a covered event: calls %d→%d serial %s", before, f.calls.Load(), h.Serial())
	}
}

func TestAnIssuedEventThatAddsAServedNameIsTaken(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	f.set(issue(t, 1, time.Now().Add(60*24*time.Hour), "*.qits.example.test"))
	h := f.holder(t, "app.newproject.example.test")
	run(t, h)
	eventually(t, "first", func() bool { return h.Serial() == "1" })
	f.set(issue(t, 2, time.Now().Add(90*24*time.Hour), "*.qits.example.test", "*.newproject.example.test"))
	if err := h.HandleEvent(EventIssued, []byte(`{"kind":"public","serial":"2","names":["*.qits.example.test","*.newproject.example.test"]}`)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "second", func() bool { return h.Serial() == "2" })
}

func TestWithoutServedNamesEveryIssuedCertificateIsTaken(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	f.set(issue(t, 1, time.Now().Add(60*24*time.Hour), "*.qits.example.test"))
	h := f.holder(t)
	run(t, h)
	eventually(t, "first", func() bool { return h.Serial() == "1" })
	f.set(issue(t, 2, time.Now().Add(90*24*time.Hour), "*.qits.example.test"))
	_ = h.HandleEvent(EventIssued, []byte(`{"kind":"public","serial":"2","names":["*.qits.example.test"]}`))
	eventually(t, "second", func() bool { return h.Serial() == "2" })
}

func TestAnExpiringEventForTheHeldSerialReloads(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	// qits-certificates warns a holder from notAfter − 7 days.
	f.set(issue(t, 1, time.Now().Add(6*24*time.Hour), "*.qits.example.test"))
	h := f.holder(t, "ci.qits.example.test")
	run(t, h)
	eventually(t, "first", func() bool { return h.Serial() == "1" })
	// Run acknowledges the swap with one more fetch; let it land first.
	eventually(t, "acknowledged", func() bool { return f.calls.Load() >= 2 })
	f.set(issue(t, 2, time.Now().Add(90*24*time.Hour), "*.qits.example.test"))
	before := f.calls.Load()
	// Another holder's serial, or no newer serial: nothing to do.
	_ = h.HandleEvent(EventExpiring, []byte(`{"kind":"public","holder":"application:x","serial":"9","currentSerial":"2"}`))
	_ = h.HandleEvent(EventExpiring, []byte(`{"kind":"public","holder":"application:x","serial":"1","currentSerial":"1"}`))
	time.Sleep(50 * time.Millisecond)
	if f.calls.Load() != before {
		t.Fatal("fetched for an expiring event that is not ours")
	}
	_ = h.HandleEvent(EventExpiring, []byte(`{"kind":"public","holder":"application:x","serial":"1","currentSerial":"2"}`))
	eventually(t, "second", func() bool { return h.Serial() == "2" })
}

func TestTheDeadlineFetchesWithoutAnEvent(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	// Inside RenewBefore by a hair: the deadline is about a second away (notAfter has whole seconds).
	f.set(issue(t, 1, time.Now().Add(RenewBefore+1500*time.Millisecond), "*.qits.example.test"))
	h := f.holder(t)
	run(t, h)
	eventually(t, "first", func() bool { return h.Serial() == "1" })
	f.set(issue(t, 2, time.Now().Add(90*24*time.Hour), "*.qits.example.test"))
	eventually(t, "the deadline fetch", func() bool { return h.Serial() == "2" })
}

func TestAnOlderCertificateIsNotTaken(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	f.set(issue(t, 5, time.Now().Add(60*24*time.Hour), "*.qits.example.test"))
	h := f.holder(t)
	_ = h.Fetch(context.Background())
	f.set(issue(t, 4, time.Now().Add(30*24*time.Hour), "*.qits.example.test"))
	_ = h.Fetch(context.Background())
	if h.Serial() != "5" {
		t.Fatalf("serial %s", h.Serial())
	}
}

func TestAServerOutsideTheAnchorsIsRefused(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	f.set(issue(t, 1, time.Now().Add(60*24*time.Hour), "*.qits.example.test"))
	h, _ := New(Options{StartWithoutFiles: true, URL: f.srv.URL + "/certificates/api/public-certificate", Tokens: token{},
		Anchors: pool{x509.NewCertPool()}, AllowedHosts: []string{f.srv.URL}, ServedHosts: []string{}})
	if err := h.Fetch(context.Background()); err == nil {
		t.Fatal("fetched from a server the anchors do not vouch for")
	}
}

func TestTheBearerGoesOnlyToThePlatform(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	h, _ := New(Options{StartWithoutFiles: true, URL: f.srv.URL + "/certificates/api/public-certificate", Tokens: token{}, ServedHosts: []string{}})
	if err := h.Fetch(context.Background()); err == nil || !strings.Contains(err.Error(), "not a platform host") {
		t.Fatalf("err = %v", err)
	}
	if f.calls.Load() != 0 {
		t.Fatal("the bearer was sent")
	}
	if _, err := New(Options{StartWithoutFiles: true, URL: "http://certificates.qits.example.test/x", Tokens: token{}}); err == nil {
		t.Fatal("plain http accepted")
	}
}

// qits-3607: the service host name on the one TLS port, never the 8443 alias.
func TestDefaultURL(t *testing.T) {
	t.Setenv("QITS_ENVIRONMENT", "prod")
	t.Setenv("QITS_DOMAIN", "example.test.")
	if DefaultURL() != "https://certificates.qits.example.test/certificates/api/public-certificate" {
		t.Fatal(DefaultURL())
	}
	t.Setenv("QITS_DOMAIN", "")
	if DefaultURL() != "" {
		t.Fatal(DefaultURL())
	}
}

func TestNewWithoutDomainOrURLFails(t *testing.T) {
	clearEnv(t)
	t.Setenv("QITS_DOMAIN", "")
	if _, err := New(Options{StartWithoutFiles: true, Tokens: token{}}); err == nil || !strings.Contains(err.Error(), "QITS_DOMAIN") {
		t.Fatalf("err = %v", err)
	}
}

// qits-3992: without QITS_DOMAIN or a URL, the deployer's files still decide.
// A pair that does not load names the file; one that loads is served, and
// nothing is fetched.
func TestNewWithoutURLStillTakesTheFiles(t *testing.T) {
	clearEnv(t)
	t.Setenv("QITS_DOMAIN", "")
	missing := filepath.Join(t.TempDir(), "none")
	if _, err := New(Options{CertFile: missing, KeyFile: missing, Tokens: token{}}); err == nil || strings.Contains(err.Error(), "QITS_DOMAIN") {
		t.Fatalf("err = %v, want the file's error", err)
	}
	c := issue(t, 0xf2, time.Now().Add(60*24*time.Hour), "*.qits.example.test")
	handOver(t, c.chainPEM, c.keyPE, "")
	crt, key := filepath.Clean(getenv(t, EnvCertFile)), filepath.Clean(getenv(t, EnvKeyFile))
	clearEnv(t)
	t.Setenv("QITS_DOMAIN", "")
	h, err := New(Options{CertFile: crt, KeyFile: key, Tokens: token{}, ServedHosts: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if !h.Ready() {
		t.Fatal("the deployment's certificate is not served")
	}
	if err := h.Fetch(context.Background()); err == nil || !strings.Contains(err.Error(), "QITS_DOMAIN") {
		t.Fatalf("Fetch = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.Run(ctx); close(done) }()
	cancel()
	<-done
}

func TestCovers(t *testing.T) {
	names := []string{"example.test", "*.qits.example.test"}
	for host, want := range map[string]bool{
		"example.test": true, "ci.qits.example.test": true, "CI.qits.example.test.": true,
		"a.b.qits.example.test": false, "qits.example.test": false, "x.example.test": false,
	} {
		if Covers(names, host) != want {
			t.Errorf("%s: %v", host, !want)
		}
	}
}

func TestOtherEventsAreIgnoredAndBadOnesReported(t *testing.T) {
	clearEnv(t)
	h := newFake(t).holder(t)
	if err := h.HandleEvent("BuildSuccessful", []byte("not json")); err != nil {
		t.Fatal(err)
	}
	if err := h.HandleEvent(EventIssued, []byte("not json")); err == nil {
		t.Fatal("a broken payload passed")
	}
}

func TestPactFetchMakesTheHoldersCall(t *testing.T) {
	f := newFake(t)
	url := f.srv.URL + "/certificates/api/public-certificate"
	c := f.srv.Client()
	if err := PactFetch(context.Background(), c, url, "Bearer svc-token", ""); err == nil {
		t.Fatal("503 passed")
	}
	f.set(issue(t, 0x1b, time.Now().Add(time.Hour), "*.qits.example.test"))
	if err := PactFetch(context.Background(), c, url, "Bearer svc-token", ""); err != nil {
		t.Fatal(err)
	}
	if err := PactFetch(context.Background(), c, url, "Bearer svc-token", "1b"); err != nil {
		t.Fatal(err)
	}
	if f.asked[len(f.asked)-1] != `"1b"` {
		t.Fatalf("asked %v", f.asked)
	}
}
