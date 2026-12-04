package trust

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newCA(t *testing.T) *testCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "qits test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return &testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func (ca *testCA) sign(t *testing.T, pub any, isCA bool) []byte {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "workload"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		IsCA: isCA, BasicConstraintsValid: true, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, pub, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

type tokens struct {
	n           atomic.Int32
	invalidated atomic.Int32
}

func (k *tokens) Token(context.Context) (string, error) {
	if k.invalidated.Load() > 0 {
		return "fresh", nil
	}
	return "stale", nil
}
func (k *tokens) Invalidate() { k.invalidated.Add(1) }

func TestCheckBundle(t *testing.T) {
	ca := newCA(t)
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err := CheckBundle(ca.pem); err != nil {
		t.Fatalf("CA refused: %v", err)
	}
	if err := CheckBundle(append(append([]byte{}, ca.pem...), ca.sign(t, &leafKey.PublicKey, false)...)); err == nil {
		t.Fatal("a bundle with a leaf was accepted")
	}
	if err := CheckBundle([]byte("<html>oops</html>")); err == nil {
		t.Fatal("an HTML page was accepted")
	}
}

func TestAnchorsFetchRevalidateAndRefreshBearer(t *testing.T) {
	ca := newCA(t)
	var calls, notModified atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer fresh" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Accept") != PEMType {
			t.Errorf("Accept = %q", r.Header.Get("Accept"))
		}
		if r.Header.Get("If-None-Match") == `"v1"` {
			notModified.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write(ca.pem)
	}))
	defer srv.Close()

	a := NewAnchors(srv.URL+"/certificates/api/anchors", &tokens{})
	a.AllowedHosts = []string{srv.URL}
	ctx := context.Background()
	if err := a.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if string(a.PEM()) != string(ca.pem) || calls.Load() != 2 {
		t.Fatalf("bundle not taken after the bearer refresh (calls %d)", calls.Load())
	}
	if err := a.Poll(ctx); err != nil || notModified.Load() != 1 {
		t.Fatalf("no 304 revalidation: %v, %d", err, notModified.Load())
	}

	// The pool trusts a server certificate issued by the platform CA.
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	block, _ := pem.Decode(ca.sign(t, &leafKey.PublicKey, false))
	leaf, _ := x509.ParseCertificate(block.Bytes)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: a.Pool(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		t.Fatalf("pool does not trust the platform CA: %v", err)
	}
}

func TestAnchorsKeepTheBundleOnFailure(t *testing.T) {
	ca := newCA(t)
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			_, _ = w.Write([]byte("<html>maintenance</html>"))
			return
		}
		_, _ = w.Write(ca.pem)
	}))
	defer srv.Close()
	a := NewAnchors(srv.URL, nil)
	if err := a.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	fail = true
	if err := a.Poll(context.Background()); err == nil {
		t.Fatal("a bad body was accepted")
	}
	if string(a.PEM()) != string(ca.pem) {
		t.Fatal("the held bundle was dropped")
	}
}

func TestURLsFromTheDomain(t *testing.T) {
	t.Setenv("QITS_TRUST_ANCHORS_URL", "")
	t.Setenv("QITS_WORKLOAD_CERTIFICATE_URL", "")
	t.Setenv("QITS_DOMAIN", "example.test")
	if got := AnchorsURL(); got != "https://certificates.qits.example.test/certificates/api/anchors" {
		t.Fatal(got)
	}
	if got := WorkloadURL(); got != "https://certificates.qits.example.test/certificates/api/workload-certificates" {
		t.Fatal(got)
	}
}

func TestEnvPoolReadsQitsTrustAnchors(t *testing.T) {
	ca := newCA(t)
	t.Setenv("QITS_TRUST_ANCHORS", string(ca.pem))
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	block, _ := pem.Decode(ca.sign(t, &leafKey.PublicKey, false))
	leaf, _ := x509.ParseCertificate(block.Bytes)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: EnvPool(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		t.Fatal(err)
	}
}

func TestWorkloadCertificate(t *testing.T) {
	ca := newCA(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer stale" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body struct{ CSR string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		block, _ := pem.Decode([]byte(body.CSR))
		csr, err := x509.ParseCertificateRequest(block.Bytes)
		if err != nil || csr.CheckSignature() != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(csr.Subject.Names) != 0 {
			t.Errorf("CSR subject is not empty: %v", csr.Subject)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"certificate": string(ca.sign(t, csr.PublicKey, false)),
			"chain":       string(ca.pem),
			"principal":   "dev-qits-go",
		})
	}))
	defer srv.Close()

	wl := &Workload{URL: srv.URL, Tokens: &tokens{}, AllowedHosts: []string{srv.URL}}
	if err := wl.Renew(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := wl.Current()
	if c == nil || c.Leaf == nil || c.Leaf.Subject.CommonName != "workload" || len(c.Certificate) != 2 {
		t.Fatalf("certificate: %+v", c)
	}
	if d := renewAfter(c, time.Now()); d < 30*time.Minute || d > 41*time.Minute {
		t.Fatalf("renewal in %v, want about two thirds of an hour", d)
	}
}

func TestNoBearerOutsideThePlatform(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.org")
	ca := newCA(t)
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_, _ = w.Write(ca.pem)
	}))
	defer srv.Close()
	if err := NewAnchors(srv.URL, &tokens{}).Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if auth != "" {
		t.Fatalf("anchors outside the platform got %q", auth)
	}
	if _, err := IssueWorkload(context.Background(), nil, srv.URL, &tokens{}); err == nil {
		t.Fatal("a workload certificate was requested from outside the platform")
	}
	if auth != "" {
		t.Fatalf("the workload request carried %q", auth)
	}
}

func TestAnchorsRedirectToAnotherHostCarriesNoBearer(t *testing.T) {
	ca := newCA(t)
	var outside string
	hit := false
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		outside = r.Header.Get("Authorization")
		_, _ = w.Write(ca.pem)
	}))
	defer other.Close()
	// Same scheme and IP, another host: localhost vs 127.0.0.1.
	otherURL := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	platform := httptest.NewServer(http.RedirectHandler(otherURL, http.StatusFound))
	defer platform.Close()
	a := NewAnchors(platform.URL, &tokens{})
	a.AllowedHosts = []string{platform.URL, otherURL}
	_ = a.Poll(context.Background())
	if !hit {
		t.Fatal("the redirect was not followed")
	}
	if outside != "" {
		t.Fatalf("the redirect target got %q", outside)
	}
}
