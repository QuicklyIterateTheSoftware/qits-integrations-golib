package telemetry

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
)

type staticTokens string

func (s staticTokens) Token(context.Context) (string, error) { return string(s), nil }

func TestExportsAllSignalsWithTheBearer(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "qits-go-demo")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment=dev")

	var mu sync.Mutex
	got := map[string]string{} // path -> Authorization
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got[r.URL.Path] = r.Header.Get("Authorization")
		mu.Unlock()
		if r.Header.Get("Content-Type") != "application/x-protobuf" {
			t.Errorf("%s: content type %q", r.URL.Path, r.Header.Get("Content-Type"))
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ctx := context.Background()
	shutdown, err := Setup(ctx, Options{
		Endpoint:       srv.URL + "/observability/api/otel/",
		Tokens:         staticTokens("svc-token"),
		MetricInterval: time.Hour,
		AllowedHosts:   []string{srv.URL},
	})
	if err != nil {
		t.Fatal(err)
	}

	spanCtx, span := otel.Tracer("test").Start(ctx, "work")
	Logger("test").InfoContext(spanCtx, "hello")
	counter, _ := otel.Meter("test").Int64Counter("things")
	counter.Add(ctx, 1)
	span.End()

	if err := shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, signal := range []string{"traces", "metrics", "logs"} {
		path := "/observability/api/otel/v1/" + signal
		auth, ok := got[path]
		if !ok {
			t.Errorf("no export to %s (got %v)", path, got)
			continue
		}
		if auth != "Bearer svc-token" {
			t.Errorf("%s: Authorization = %q", path, auth)
		}
	}
}

func TestEndpointFromTheDomain(t *testing.T) {
	t.Setenv("QITS_TELEMETRY_ENDPOINT", "")
	t.Setenv("QITS_DOMAIN", "example.test")
	if got := Endpoint(); got != "https://observability.qits.example.test/observability/api/otel" {
		t.Fatalf("Endpoint = %s", got)
	}
	t.Setenv("QITS_TELEMETRY_ENDPOINT", "http://collector:4318/")
	if got := Endpoint(); got != "http://collector:4318" {
		t.Fatalf("Endpoint = %s", got)
	}
}

func TestNoEndpointIsNoExport(t *testing.T) {
	t.Setenv("QITS_TELEMETRY_ENDPOINT", "")
	t.Setenv("QITS_DOMAIN", "")
	shutdown, err := Setup(context.Background(), Options{})
	if !errors.Is(err, ErrNoEndpoint) || shutdown(context.Background()) != nil {
		t.Fatalf("err = %v", err)
	}
}

type countingTokens struct{ n int }

func (c *countingTokens) Token(context.Context) (string, error) { c.n++; return "svc-token", nil }

func TestNoBearerToAnEndpointOutsideThePlatform(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.org")
	var auth []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auth = append(auth, r.Header.Get("Authorization"))
		mu.Unlock()
	}))
	defer srv.Close()
	tokens := &countingTokens{}
	shutdown, err := Setup(context.Background(), Options{Endpoint: srv.URL, Tokens: tokens, MetricInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	_, span := otel.Tracer("test").Start(context.Background(), "work")
	span.End()
	_ = shutdown(context.Background())
	mu.Lock()
	defer mu.Unlock()
	if len(auth) == 0 {
		t.Fatal("nothing was exported")
	}
	for _, a := range auth {
		if a != "" {
			t.Fatalf("an endpoint outside the platform got %q", a)
		}
	}
	if tokens.n != 0 {
		t.Fatalf("a token was fetched %d times for nothing", tokens.n)
	}
}
