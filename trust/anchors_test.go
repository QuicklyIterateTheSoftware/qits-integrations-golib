package trust

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestMain takes the system roots away: SSL_CERT_FILE names a directory, so
// x509.SystemCertPool fails, and the pools must still hold the anchors.
func TestMain(m *testing.M) {
	os.Setenv("SSL_CERT_FILE", os.TempDir())
	os.Setenv("SSL_CERT_DIR", "/nonexistent-qits-cert-dir")
	os.Exit(m.Run())
}

type failingTokens struct{}

func (failingTokens) Token(context.Context) (string, error) { return "", errors.New("idp down") }

// syncBuffer is a log sink the Run goroutine and the test share.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestAnchorsURLOrderAndNewAnchorsDefault(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.test")
	t.Setenv("QITS_TRUST_ANCHORS_URL", " https://anchors.internal/a ")
	if got := AnchorsURL(); got != "https://anchors.internal/a" {
		t.Fatalf("AnchorsURL = %q", got)
	}
	if got := NewAnchors("", nil).url; got != "https://anchors.internal/a" {
		t.Fatalf("NewAnchors took %q", got)
	}
	t.Setenv("QITS_TRUST_ANCHORS_URL", "")
	t.Setenv("QITS_DOMAIN", "")
	if got := AnchorsURL(); got != "" {
		t.Fatalf("AnchorsURL without anything = %q", got)
	}
	err := NewAnchors("", nil).Poll(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no anchors URL") {
		t.Fatalf("Poll without a URL: %v", err)
	}
}

func TestPoolWithoutSystemRootsHoldsTheAnchors(t *testing.T) {
	if _, err := x509.SystemCertPool(); err == nil {
		t.Fatal("TestMain did not take the system roots away")
	}
	ca := newCA(t)
	a := NewAnchors("https://unused.invalid", nil)
	a.pem = ca.pem
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	block, _ := pem.Decode(ca.sign(t, &leafKey.PublicKey, false))
	leaf, _ := x509.ParseCertificate(block.Bytes)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: a.Pool(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		t.Fatalf("pool does not trust the anchors: %v", err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: EnvPool(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err == nil {
		t.Fatal("EnvPool trusts a CA nobody handed it")
	}
}

func TestCheckBundleSkipsOtherBlocksAndRefusesBrokenCertificates(t *testing.T) {
	ca := newCA(t)
	key := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte{1, 2, 3}})
	if err := CheckBundle(append(key, ca.pem...)); err != nil {
		t.Fatalf("a bundle with a key block before the CA: %v", err)
	}
	if err := CheckBundle(key); err == nil || !strings.Contains(err.Error(), "no PEM certificate") {
		t.Fatalf("a key alone: %v", err)
	}
	broken := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("garbage")})
	if err := CheckBundle(broken); err == nil || !strings.Contains(err.Error(), "does not parse") {
		t.Fatalf("a broken certificate: %v", err)
	}
}

func TestAnchorsFetchFailures(t *testing.T) {
	ctx := context.Background()

	t.Run("address that does not parse", func(t *testing.T) {
		err := NewAnchors("http://user:secret@[::1", nil).Poll(ctx)
		if err == nil || !strings.Contains(err.Error(), "(an address that does not parse)") || strings.Contains(err.Error(), "secret") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("no bearer", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		defer srv.Close()
		a := NewAnchors(srv.URL, failingTokens{})
		a.AllowedHosts = []string{srv.URL}
		if err := a.Poll(ctx); err == nil || !strings.Contains(err.Error(), "no bearer: idp down") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("server gone, password not printed", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close()
		u := strings.Replace(srv.URL, "http://", "http://user:secret@", 1)
		err := NewAnchors(u, nil).Poll(ctx)
		if err == nil || !strings.Contains(err.Error(), "GET http://user:xxxxx@") || strings.Contains(err.Error(), "secret") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("304 with nothing held", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotModified)
		}))
		defer srv.Close()
		a := NewAnchors(srv.URL, nil)
		if err := a.Poll(ctx); err == nil || !strings.Contains(err.Error(), "304 while no bundle is held") {
			t.Fatalf("err = %v", err)
		}
		if a.PEM() != nil {
			t.Fatal("a bundle appeared")
		}
	})

	t.Run("other status", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer srv.Close()
		if err := NewAnchors(srv.URL, nil).Poll(ctx); err == nil || !strings.Contains(err.Error(), "answered 502") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("body cut short", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write([]byte("-----BEGIN"))
		}))
		defer srv.Close()
		a := NewAnchors(srv.URL, nil)
		if err := a.Poll(ctx); err == nil || !strings.HasPrefix(err.Error(), "trust: ") {
			t.Fatalf("err = %v", err)
		}
		if a.PEM() != nil {
			t.Fatal("a cut body was taken")
		}
	})

	t.Run("401 without an invalidator is not retried", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()
		a := NewAnchors(srv.URL, plainTokens{})
		a.AllowedHosts = []string{srv.URL}
		if err := a.Poll(ctx); err == nil || calls.Load() != 1 {
			t.Fatalf("err %v, calls %d", err, calls.Load())
		}
	})
}

type plainTokens struct{}

func (plainTokens) Token(context.Context) (string, error) { return "t", nil }

func TestAnchorsRunRetriesThenPollsAndLogsOncePerOutage(t *testing.T) {
	ca := newCA(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n := calls.Add(1); n <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(ca.pem)
	}))
	defer srv.Close()

	logs := &syncBuffer{}
	a := NewAnchors("http://user:secret@"+strings.TrimPrefix(srv.URL, "http://"), nil)
	a.log = slog.New(slog.NewTextHandler(logs, nil))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		a.Run(ctx, time.Hour, time.Millisecond)
		close(done)
	}()
	deadline := time.After(10 * time.Second)
	for a.PEM() == nil {
		select {
		case <-deadline:
			t.Fatal("Run took no bundle")
		case <-time.After(time.Millisecond):
		}
	}
	// Run now waits an hour; the bundle came on the third call.
	cancel()
	<-done
	if calls.Load() != 3 {
		t.Fatalf("calls = %d", calls.Load())
	}
	out := logs.String()
	if strings.Count(out, "could not be fetched") != 1 || strings.Count(out, "reachable again") != 1 {
		t.Fatalf("logs:\n%s", out)
	}
	if strings.Contains(out, "secret") {
		t.Fatalf("a log line holds the password:\n%s", out)
	}
}

func TestAnchorsRunDefaultsAndStopsOnCancel(t *testing.T) {
	logs := &syncBuffer{}
	a := NewAnchors("https://anchors.invalid", nil)
	a.log = slog.New(slog.NewTextHandler(logs, nil))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	a.Run(ctx, 0, 0)
	if time.Since(start) > 5*time.Second {
		t.Fatal("Run did not stop on a cancelled context")
	}
	if !strings.Contains(logs.String(), "held=false") {
		t.Fatalf("logs:\n%s", logs.String())
	}
}
