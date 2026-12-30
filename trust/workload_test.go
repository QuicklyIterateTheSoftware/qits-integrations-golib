package trust

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWorkloadURLOrder(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.test")
	t.Setenv("QITS_WORKLOAD_CERTIFICATE_URL", " https://wl.internal/x ")
	if got := WorkloadURL(); got != "https://wl.internal/x" {
		t.Fatalf("WorkloadURL = %q", got)
	}
	t.Setenv("QITS_WORKLOAD_CERTIFICATE_URL", "")
	t.Setenv("QITS_DOMAIN", "")
	if got := WorkloadURL(); got != "" {
		t.Fatalf("WorkloadURL without anything = %q", got)
	}
}

// issuer answers a CSR the way qits-certificates does; answer may change it.
func issuer(t *testing.T, ca *testCA, answer func(w http.ResponseWriter, csr *x509.CertificateRequest)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ CSR string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		block, _ := pem.Decode([]byte(body.CSR))
		if block == nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		csr, err := x509.ParseCertificateRequest(block.Bytes)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		answer(w, csr)
	}))
}

func TestIssueWorkloadFailures(t *testing.T) {
	ctx := context.Background()
	ca := newCA(t)

	if _, err := IssueWorkload(ctx, nil, "", &tokens{}); err == nil || !strings.Contains(err.Error(), "no workload certificate URL") {
		t.Fatalf("no URL: %v", err)
	}
	if _, err := IssueWorkload(ctx, nil, "https://x.invalid", nil); err == nil || !strings.Contains(err.Error(), "needs the service's bearer") {
		t.Fatalf("no tokens: %v", err)
	}
	if _, err := IssueWorkload(ctx, nil, "http://user:secret@[::1", &tokens{}); err == nil ||
		!strings.Contains(err.Error(), "(an address that does not parse)") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("bad URL: %v", err)
	}

	srv := issuer(t, ca, func(w http.ResponseWriter, csr *x509.CertificateRequest) {
		_ = json.NewEncoder(w).Encode(map[string]string{"certificate": string(ca.sign(t, csr.PublicKey, false))})
	})
	defer srv.Close()
	if _, err := IssueWorkload(ctx, nil, srv.URL, failingTokens{}, srv.URL); err == nil || !strings.Contains(err.Error(), "no bearer: idp down") {
		t.Fatalf("token failure: %v", err)
	}

	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	if _, err := IssueWorkload(ctx, nil, gone.URL, &tokens{}, gone.URL); err == nil || !strings.Contains(err.Error(), "trust: POST "+gone.URL) {
		t.Fatalf("server gone: %v", err)
	}

	cases := map[string]func(w http.ResponseWriter, csr *x509.CertificateRequest){
		"answered 403": func(w http.ResponseWriter, _ *x509.CertificateRequest) { w.WriteHeader(http.StatusForbidden) },
		"holds no certificate": func(w http.ResponseWriter, _ *x509.CertificateRequest) {
			_, _ = w.Write([]byte(`{"chain":"x"}`))
		},
		"does not match the key": func(w http.ResponseWriter, _ *x509.CertificateRequest) {
			other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			_ = json.NewEncoder(w).Encode(map[string]string{"certificate": string(ca.sign(t, &other.PublicKey, false))})
		},
	}
	for want, answer := range cases {
		s := issuer(t, ca, answer)
		_, err := IssueWorkload(ctx, nil, s.URL, &tokens{}, s.URL)
		s.Close()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
}

func TestIssueWorkloadKeepsTheCallersRedirectRuleAndSkipsAChainHoldingTheLeaf(t *testing.T) {
	ca := newCA(t)
	srv := issuer(t, ca, func(w http.ResponseWriter, csr *x509.CertificateRequest) {
		leaf := string(ca.sign(t, csr.PublicKey, false))
		_ = json.NewEncoder(w).Encode(map[string]string{"certificate": leaf, "chain": leaf + string(ca.pem)})
	})
	defer srv.Close()
	ruleCalled := false
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { ruleCalled = true; return nil }}
	cert, err := IssueWorkload(context.Background(), client, srv.URL, &tokens{}, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if len(cert.Certificate) != 1 {
		t.Fatalf("a chain that repeats the leaf was appended: %d certificates", len(cert.Certificate))
	}
	if ruleCalled {
		t.Fatal("no redirect happened, yet the rule ran")
	}
}

func TestWorkloadGetClientCertificateRenewAndRun(t *testing.T) {
	wl := &Workload{URL: "https://wl.invalid", Tokens: &tokens{}, AllowedHosts: []string{"https://wl.invalid"}}
	got, err := wl.GetClientCertificate(nil)
	if err != nil || got == nil || len(got.Certificate) != 0 {
		t.Fatalf("without a certificate: %+v, %v", got, err)
	}

	ca := newCA(t)
	srv := issuer(t, ca, func(w http.ResponseWriter, csr *x509.CertificateRequest) {
		_ = json.NewEncoder(w).Encode(map[string]string{"certificate": string(ca.sign(t, csr.PublicKey, false))})
	})
	defer srv.Close()

	// A failing renewal keeps nothing.
	wl.URL = "http://user:secret@[::1"
	if err := wl.Renew(context.Background()); err == nil || wl.Current() != nil {
		t.Fatalf("renewal against a broken URL: %v", err)
	}

	// Run with a cancelled context tries once and stops.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	wl.URL, wl.AllowedHosts = srv.URL, []string{srv.URL}
	wl.Run(cancelled)
	if wl.Current() != nil {
		t.Fatal("a cancelled Run got a certificate")
	}

	// Run issues a certificate, then waits for its renewal time.
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		wl.Run(ctx)
		close(done)
	}()
	deadline := time.After(10 * time.Second)
	for wl.Current() == nil {
		select {
		case <-deadline:
			t.Fatal("Run issued no certificate")
		case <-time.After(time.Millisecond):
		}
	}
	stop()
	<-done
	got, err = wl.GetClientCertificate(&tls.CertificateRequestInfo{})
	if err != nil || got != wl.Current() || got.Leaf.Subject.CommonName != "workload" {
		t.Fatalf("GetClientCertificate: %+v, %v", got, err)
	}
}

func TestRenewAfterWithoutALeaf(t *testing.T) {
	if d := renewAfter(nil, time.Now()); d != 30*time.Second {
		t.Fatalf("nil: %v", d)
	}
	if d := renewAfter(&tls.Certificate{}, time.Now()); d != 30*time.Second {
		t.Fatalf("no leaf: %v", d)
	}
	ca := newCA(t)
	block, _ := pem.Decode(ca.pem)
	leaf, _ := x509.ParseCertificate(block.Bytes)
	// Past two thirds of its life the floor of 30 s holds.
	if d := renewAfter(&tls.Certificate{Leaf: leaf}, leaf.NotAfter); d != 30*time.Second {
		t.Fatalf("late: %v", d)
	}
}

func TestPactIssueWorkload(t *testing.T) {
	ctx := context.Background()
	const fixtureCSR = "-----BEGIN CERTIFICATE REQUEST-----\nfixture\n-----END CERTIFICATE REQUEST-----\n"

	var gotCSR, gotCT, gotAccept, gotAuth string
	status := http.StatusCreated
	respBody := `{"certificate":"-----BEGIN CERTIFICATE-----\nfixture\n-----END CERTIFICATE-----\n","chain":"chain"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CSR string `json:"csr"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotCSR = body.CSR
		gotCT = r.Header.Get("Content-Type")
		gotAccept = r.Header.Get("Accept")
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(respBody))
	}))
	defer srv.Close()

	if err := PactIssueWorkload(ctx, srv.Client(), srv.URL+"/certificates/api/workload-certificates", fixtureCSR); err != nil {
		t.Fatalf("201 issued: %v", err)
	}
	if gotCSR != fixtureCSR || gotCT != "application/json" || gotAccept != "application/json" || !strings.HasPrefix(gotAuth, "Bearer ") {
		t.Fatalf("request = csr:%q ct:%q accept:%q auth:%q", gotCSR, gotCT, gotAccept, gotAuth)
	}

	status = http.StatusOK
	if err := PactIssueWorkload(ctx, srv.Client(), srv.URL, fixtureCSR); err != nil {
		t.Fatalf("200 issued: %v", err)
	}

	status = http.StatusForbidden
	respBody = `{"error":"a person's token"}`
	if err := PactIssueWorkload(ctx, srv.Client(), srv.URL, fixtureCSR); err == nil || !strings.Contains(err.Error(), "answered 403") {
		t.Fatalf("403 refused: %v", err)
	}

	status = http.StatusCreated
	respBody = `{"chain":"only-chain"}`
	if err := PactIssueWorkload(ctx, srv.Client(), srv.URL, fixtureCSR); err == nil || !strings.Contains(err.Error(), "holds no certificate") {
		t.Fatalf("missing certificate: %v", err)
	}

	if err := PactIssueWorkload(ctx, nil, "", fixtureCSR); err == nil || !strings.Contains(err.Error(), "no workload certificate URL") {
		t.Fatalf("empty URL: %v", err)
	}
	if err := PactIssueWorkload(ctx, nil, "http://user:secret@[::1", fixtureCSR); err == nil || !strings.Contains(err.Error(), "not usable") {
		t.Fatalf("bad URL: %v", err)
	}
}
