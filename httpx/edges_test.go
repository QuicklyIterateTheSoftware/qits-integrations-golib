package httpx

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace/noop"
)

// plainTokens has no Invalidate, so a refused token cannot be replaced.
type plainTokens struct{}

func (plainTokens) Token(context.Context) (string, error) { return "plain", nil }

// failAfterInvalidate hands out one token and fails once it was dropped.
type failAfterInvalidate struct{ dropped atomic.Bool }

func (f *failAfterInvalidate) Token(context.Context) (string, error) {
	if f.dropped.Load() {
		return "", errors.New("idp down")
	}
	return "first", nil
}
func (f *failAfterInvalidate) Invalidate() { f.dropped.Store(true) }

type closeTracker struct {
	io.Reader
	closed atomic.Bool
}

func (c *closeTracker) Close() error { c.closed.Store(true); return nil }

func unauthorized(calls *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
}

func TestNo401RetryWithoutInvalidateOrReplayableBody(t *testing.T) {
	var calls atomic.Int32
	srv := unauthorized(&calls)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	res, err := allowing(plainTokens{}, srv.URL).Do(req)
	if err != nil || res.StatusCode != http.StatusUnauthorized || calls.Load() != 1 {
		t.Fatalf("no invalidator: %v, calls %d", err, calls.Load())
	}
	res.Body.Close()

	calls.Store(0)
	tokens := &fakeTokens{}
	req, _ = http.NewRequest(http.MethodPost, srv.URL, nil)
	req.Body = io.NopCloser(strings.NewReader("once")) // no GetBody
	res, err = allowing(tokens, srv.URL).Do(req)
	if err != nil || res.StatusCode != http.StatusUnauthorized || calls.Load() != 1 || tokens.invalidated.Load() != 0 {
		t.Fatalf("body not replayable: %v, calls %d, invalidated %d", err, calls.Load(), tokens.invalidated.Load())
	}
	res.Body.Close()
}

func TestRetryFailsWhenTheBodyCannotBeReplayed(t *testing.T) {
	var calls atomic.Int32
	srv := unauthorized(&calls)
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader("x"))
	req.GetBody = func() (io.ReadCloser, error) { return nil, errors.New("body gone") }
	_, err := allowing(&fakeTokens{}, srv.URL).Do(req)
	if err == nil || !strings.Contains(err.Error(), "body gone") || calls.Load() != 1 {
		t.Fatalf("err %v, calls %d", err, calls.Load())
	}
}

func TestRetryFailsWhenNoNewTokenComes(t *testing.T) {
	var calls atomic.Int32
	srv := unauthorized(&calls)
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	_, err := allowing(&failAfterInvalidate{}, srv.URL).Do(req)
	if err == nil || !strings.Contains(err.Error(), "idp down") || calls.Load() != 1 {
		t.Fatalf("err %v, calls %d", err, calls.Load())
	}
}

func TestTokenErrorClosesTheBody(t *testing.T) {
	body := &closeTracker{Reader: strings.NewReader("x")}
	req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:1/", body)
	tr := &Transport{Tokens: &fakeTokens{err: errors.New("idp down")}, AllowedHosts: []string{"http://127.0.0.1:1"}}
	if _, err := tr.RoundTrip(req); err == nil {
		t.Fatal("no error")
	}
	if !body.closed.Load() {
		t.Fatal("the request body was not closed")
	}
}

func TestEnvironmentFromTheVariable(t *testing.T) {
	t.Setenv("QITS_ENVIRONMENT", " dev ")
	if got := Environment(); got != "dev" {
		t.Fatalf("Environment = %q", got)
	}
	t.Setenv("QITS_ENVIRONMENT", "")
	if got := Environment(); got != PlatformEnvironment {
		t.Fatalf("Environment = %q", got)
	}
}

func TestParseCausationRefusesLookAlikes(t *testing.T) {
	cases := map[string]string{
		cause:                               cause,
		strings.Replace(cause, "-", "x", 1): "",
		strings.Replace(cause, "8a3c", "8g3c", 1): "",
		"short": "",
	}
	for in, want := range cases {
		if got := parseCausation(in); got != want {
			t.Errorf("parseCausation(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestErrorType(t *testing.T) {
	cases := map[string]error{
		"canceled": context.Canceled,
		"timeout":  context.DeadlineExceeded,
		"_OTHER":   errors.New("boom"),
	}
	for want, err := range cases {
		if got := errorType(err); got != want {
			t.Errorf("errorType(%v) = %q, want %q", err, got, want)
		}
	}
	if got := errorType(&net.DNSError{IsTimeout: true}); got != "timeout" {
		t.Errorf("a net.Error timeout = %q", got)
	}
}

// collect returns the data points of a histogram with every given attribute.
func collect(t *testing.T, reader *sdkmetric.ManualReader, name string, want ...attribute.KeyValue) uint64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	var n uint64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			h, ok := m.Data.(metricdata.Histogram[float64])
			if !ok || m.Name != name {
				continue
			}
			for _, dp := range h.DataPoints {
				match := true
				for _, kv := range want {
					if v, has := dp.Attributes.Value(kv.Key); !has || v != kv.Value {
						match = false
					}
				}
				if match {
					n += dp.Count
				}
			}
		}
	}
	return n
}

func meterReader(t *testing.T) *sdkmetric.ManualReader {
	reader := sdkmetric.NewManualReader()
	old := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(old) })
	return reader
}

func TestFailedClientRequestsCountWithTheirErrorType(t *testing.T) {
	reader := meterReader(t)

	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	if _, err := NewClient(nil).Get(gone.URL); err == nil {
		t.Fatal("a closed server answered")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, gone.URL, nil)
	if _, err := NewClient(nil).Do(req); err == nil {
		t.Fatal("a cancelled request went out")
	}

	if n := collect(t, reader, "http.client.request.duration", attribute.String("error.type", "_OTHER")); n != 1 {
		t.Errorf("refused connections = %d, want 1", n)
	}
	if n := collect(t, reader, "http.client.request.duration", attribute.String("error.type", "canceled")); n != 1 {
		t.Errorf("cancelled requests = %d, want 1", n)
	}
}

func TestHTTPSServerMetricsAndDefaultPort(t *testing.T) {
	reader := meterReader(t)
	srv := httptest.NewTLSServer(Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})))
	defer srv.Close()
	res, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if n := collect(t, reader, "http.server.request.duration", attribute.String("url.scheme", "https")); n != 1 {
		t.Fatalf("https requests = %d, want 1", n)
	}

	// A URL without a port counts as 443 for https.
	tr := &Transport{Base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 503, Body: http.NoBody, Request: r}, nil
	})}
	req, _ := http.NewRequest(http.MethodGet, "https://example.invalid/x", nil)
	if res, err := tr.RoundTrip(req); err != nil || res.StatusCode != 503 {
		t.Fatalf("%v", err)
	}
	if n := collect(t, reader, "http.client.request.duration",
		attribute.Int("server.port", 443), attribute.String("error.type", "503")); n != 1 {
		t.Fatalf("https client requests on 443 = %d, want 1", n)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSpanNamedByAnOuterPatternAndStatusAfterWrite(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	// The global provider keeps delegating to tp once set, so put a no-op
	// one back: it passes the caller's traceparent on unchanged.
	t.Cleanup(func() { otel.SetTracerProvider(noop.NewTracerProvider()) })

	mux := http.NewServeMux()
	mux.Handle("GET /things/{id}", Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("body"))
		w.WriteHeader(http.StatusInternalServerError) // too late: 200 went out
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("Flush through the recorder: %v", err)
		}
	})))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/things/7", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "body" || !rec.Flushed {
		t.Fatalf("code %d, body %q, flushed %v", rec.Code, rec.Body, rec.Flushed)
	}
	spans := exp.GetSpans()
	if len(spans) != 1 || spans[0].Name != "GET /things/{id}" {
		t.Fatalf("spans: %+v", spans)
	}
	for _, kv := range spans[0].Attributes {
		if kv.Key == "http.response.status_code" && kv.Value.AsInt64() != 200 {
			t.Fatalf("status attribute %d, want 200", kv.Value.AsInt64())
		}
	}
}

func TestDeadlineCountsAsTimeout(t *testing.T) {
	reader := meterReader(t)
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-block }))
	defer srv.Close()
	defer close(block)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if _, err := NewClient(nil).Do(req); err == nil {
		t.Fatal("no timeout")
	}
	if n := collect(t, reader, "http.client.request.duration", attribute.String("error.type", "timeout")); n != 1 {
		t.Fatalf("timeouts = %d, want 1", n)
	}
}
