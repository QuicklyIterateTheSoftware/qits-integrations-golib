package telemetry

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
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

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
)

type failingTokens struct{}

func (failingTokens) Token(context.Context) (string, error) { return "", errors.New("idp down") }

type closeTracker struct {
	io.Reader
	closed atomic.Bool
}

func (c *closeTracker) Close() error { c.closed.Store(true); return nil }

// countingTransport counts the requests it sends and remembers their bearer.
type countingTransport struct {
	mu    sync.Mutex
	n     int
	auths []string
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.n++
	c.auths = append(c.auths, r.Header.Get("Authorization"))
	c.mu.Unlock()
	return http.DefaultTransport.RoundTrip(r)
}

func TestBearerTransportFailsWithoutAToken(t *testing.T) {
	b := &bearerTransport{tokens: failingTokens{}, allowed: []string{"http://127.0.0.1:1"}}
	body := &closeTracker{Reader: strings.NewReader("x")}
	req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:1/v1/traces", body)
	if _, err := b.RoundTrip(req); err == nil || !strings.Contains(err.Error(), "no bearer for the export: idp down") {
		t.Fatalf("err = %v", err)
	}
	if !body.closed.Load() {
		t.Fatal("the export body was not closed")
	}
	req, _ = http.NewRequest(http.MethodGet, "http://127.0.0.1:1/v1/traces", nil)
	if _, err := b.RoundTrip(req); err == nil {
		t.Fatal("a request without a body went out without a bearer")
	}
}

func TestSetupUsesTheCallersClientWithoutChangingIt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	base := &countingTransport{}
	caller := &http.Client{Transport: base}
	shutdown, err := Setup(context.Background(), Options{
		Endpoint: srv.URL, Tokens: staticTokens("svc"), Client: caller, AllowedHosts: []string{srv.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, span := otel.Tracer("test").Start(context.Background(), "work")
	span.End()
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if caller.Transport != base || caller.CheckRedirect != nil {
		t.Fatal("Setup changed the caller's client")
	}
	base.mu.Lock()
	defer base.mu.Unlock()
	if base.n == 0 {
		t.Fatal("the exports did not go through the caller's transport")
	}
	for _, a := range base.auths {
		if a != "Bearer svc" {
			t.Fatalf("an export carried %q", a)
		}
	}
}

// Timeout ends an export whose receiver never answers, whatever the signal, also
// with a client of the caller's.
func TestAnExportEndsAfterTheTimeout(t *testing.T) {
	for _, path := range []string{"/v1/traces", "/v1/logs", "/v1/metrics"} {
		for name, client := range map[string]*http.Client{"own client": nil, "the caller's client": {Transport: &http.Transport{}}} {
			t.Run(path+" "+name, func(t *testing.T) {
				quietErrors(t)
				release := make(chan struct{})
				var hung atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					if r.URL.Path == path {
						hung.Add(1)
						<-release
					}
				}))
				defer srv.Close()
				defer close(release)
				shutdown, err := Setup(context.Background(), Options{Endpoint: srv.URL, Client: client, Timeout: 200 * time.Millisecond})
				if err != nil {
					t.Fatal(err)
				}
				useAll(context.Background())
				start := time.Now()
				_ = shutdown(context.Background())
				if d := time.Since(start); d < 100*time.Millisecond || d > 5*time.Second {
					t.Errorf("the export took %s", d)
				}
				if hung.Load() == 0 {
					t.Error("nothing was exported to " + path)
				}
			})
		}
	}
}

func TestSetupFailsWithACancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Setup(ctx, Options{Endpoint: "http://127.0.0.1:1"})
	if err == nil || !strings.Contains(err.Error(), "trace exporter") {
		t.Fatalf("err = %v", err)
	}
}

// writeCA writes a self-signed CA in PEM and returns its path.
func writeCA(t *testing.T) string {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// A TLS certificate for a plain http endpoint is refused by each exporter.
func TestSetupReportsEachExporterFailure(t *testing.T) {
	ca := writeCA(t)
	for signal, want := range map[string]string{
		"TRACES":  "trace exporter",
		"METRICS": "metric exporter",
		"LOGS":    "log exporter",
	} {
		t.Run(signal, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_"+signal+"_CERTIFICATE", ca)
			_, err := Setup(context.Background(), Options{Endpoint: "http://127.0.0.1:1"})
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %v, want %q", err, want)
			}
		})
	}
}

func TestSetupStopsWhenTheMetricsCannotStart(t *testing.T) {
	old := startServiceMetrics
	t.Cleanup(func() { startServiceMetrics = old })
	var got metric.MeterProvider
	startServiceMetrics = func(mp metric.MeterProvider) error {
		got = mp
		return errors.New("no meter")
	}
	before := otel.GetMeterProvider()
	_, err := Setup(context.Background(), Options{Endpoint: "http://127.0.0.1:1"})
	if err == nil || !strings.Contains(err.Error(), "no meter") {
		t.Fatalf("err = %v", err)
	}
	if otel.GetMeterProvider() != before {
		t.Fatal("a failed Setup installed its meter provider")
	}
	// The provider was shut down: a second shutdown says so.
	type shutdowner interface{ Shutdown(context.Context) error }
	if err := got.(shutdowner).Shutdown(context.Background()); err == nil {
		t.Fatal("the meter provider was not shut down")
	}
}

func TestSetupDefaultsTheMetricInterval(t *testing.T) {
	var metrics atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/metrics" {
			metrics.Add(1)
		}
	}))
	defer srv.Close()
	shutdown, err := Setup(context.Background(), Options{Endpoint: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Nothing was exported in the minute before the shutdown; the shutdown
	// flushed exactly one metric export.
	if metrics.Load() != 1 {
		t.Fatalf("metric exports = %d, want 1", metrics.Load())
	}
}
