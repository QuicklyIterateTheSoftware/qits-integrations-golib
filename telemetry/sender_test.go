package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.opentelemetry.io/otel"
)

func TestResourceAttributesOfTheCaller(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "from-the-environment")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment=dev,service.version=0")
	c := newCollector(t, http.StatusOK)
	shutdown, err := Setup(context.Background(), Options{Endpoint: c.URL, ResourceAttributes: map[string]string{
		"service.name": "qits-demo-daemon", "service.version": "7",
	}})
	if err != nil {
		t.Fatal(err)
	}
	useAll(context.Background())
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(c.exports()) < 3 {
		t.Fatalf("only %d exports", len(c.exports()))
	}
	for _, e := range c.exports() {
		if e.resource["service.name"] != "qits-demo-daemon" || e.resource["service.version"] != "7" ||
			e.resource["deployment.environment"] != "dev" || e.resource["telemetry.sdk.language"] != "go" {
			t.Errorf("%s: resource %v", e.path, e.resource)
		}
	}
}

func TestNoMetricsSendsNoneAndLeavesTheEnvironment(t *testing.T) {
	unsetSDKObservability(t)
	c := newCollector(t, http.StatusOK)
	before, meters := os.Environ(), otel.GetMeterProvider()
	shutdown, err := Setup(context.Background(), Options{Endpoint: c.URL, NoMetrics: true, MetricInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	useAll(context.Background())
	time.Sleep(100 * time.Millisecond) // several metric intervals
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := changedNames(before, os.Environ()); len(got) != 0 {
		t.Errorf("Setup changed %v in the environment", got)
	}
	if otel.GetMeterProvider() != meters {
		t.Error("Setup installed a meter provider")
	}
	var paths []string
	for _, e := range c.exports() {
		paths = append(paths, e.path)
	}
	if slices.Sort(paths); !slices.Equal(paths, []string{"/v1/logs", "/v1/traces"}) {
		t.Errorf("requests %v", paths)
	}
}

type renewedTokens struct{ n atomic.Int32 }

func (r *renewedTokens) Token(context.Context) (string, error) {
	return fmt.Sprintf("token-%d", r.n.Add(1)), nil
}

func TestEachRequestAsksForTheBearer(t *testing.T) {
	c := newCollector(t, http.StatusOK)
	shutdown, err := Setup(context.Background(), Options{
		Endpoint: c.URL, Tokens: &renewedTokens{}, AllowedHosts: []string{c.URL}, NoMetrics: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	useAll(context.Background())
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range c.exports() {
		got = append(got, e.header.Get("Authorization"))
	}
	if slices.Sort(got); !slices.Equal(got, []string{"Bearer token-1", "Bearer token-2"}) {
		t.Fatalf("%d requests, not each with a bearer of its own", len(got))
	}
}

func TestARefusalPausesAndIsToldOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		status, sent := http.StatusUnauthorized, 0
		var told []int
		tokens := &countingTokens{}
		p := &refusalTransport{
			onRefused: func(s int) { told = append(told, s) },
			base: &bearerTransport{tokens: tokens, allowed: []string{"https://collector"}, base: roundTrip(func(r *http.Request) (*http.Response, error) {
				sent++
				return &http.Response{StatusCode: status, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
			})},
		}
		// send wants the answer the exporter sees, and the requests and calls so far.
		send := func(want, wantSent int, wantTold ...int) {
			t.Helper()
			sentBefore, body := sent, &closeTracker{Reader: strings.NewReader("x")}
			r, _ := http.NewRequest(http.MethodPost, "https://collector/v1/logs", body)
			res, err := p.RoundTrip(r)
			if err != nil || res.StatusCode != want {
				t.Fatalf("answer %v, %v; want %d", res, err, want)
			}
			if sent != wantSent || tokens.n != wantSent || !slices.Equal(told, wantTold) {
				t.Fatalf("sent %d (want %d), tokens %d, told %v (want %v)", sent, wantSent, tokens.n, told, wantTold)
			}
			if sent == sentBefore && !body.closed.Load() {
				t.Fatal("the body of a dropped export stayed open")
			}
		}
		send(204, 1, 401)
		time.Sleep(RefusalPause - time.Second)
		send(204, 1, 401)
		time.Sleep(time.Second)
		status = http.StatusForbidden
		send(204, 2, 401) // still refused: not told again
		time.Sleep(RefusalPause)
		status = http.StatusInternalServerError
		send(500, 3, 401) // not a refusal, and no acceptance
		status = http.StatusOK
		send(200, 4, 401)
		status = http.StatusForbidden
		send(204, 5, 401, 403)
	})
}

// quietErrors counts what the SDK would print to stderr.
func quietErrors(t *testing.T) *atomic.Int32 {
	n, before := &atomic.Int32{}, otel.GetErrorHandler()
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) { n.Add(1) }))
	t.Cleanup(func() { otel.SetErrorHandler(before) })
	return n
}

// hangingTokens does not even look at its context.
type hangingTokens chan struct{}

func (h hangingTokens) Token(context.Context) (string, error) { <-h; return "", errors.New("too late") }

// TestTheReceiverNeverHoldsTheSender: whatever the collector does, start and
// work do not wait for it, and the end waits as long as its context allows.
func TestTheReceiverNeverHoldsTheSender(t *testing.T) {
	const (
		limit = 300 * time.Millisecond
		slack = 3 * time.Second // for a busy machine; an export may hang for 30 s
	)
	away := httptest.NewServer(nil)
	away.Close()
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer slow.Close()
	defer close(release)

	receivers := map[string]string{"away": away.URL, "slow": slow.URL, "no token": away.URL}
	for _, status := range []int{401, 403, 429, 500} {
		receivers[fmt.Sprint(status)] = newCollector(t, status).URL
	}
	for name, url := range receivers {
		t.Run(name, func(t *testing.T) {
			errs := quietErrors(t)
			var told atomic.Int32
			start := time.Now()
			opts := Options{Endpoint: url, NoMetrics: true, OnRefused: func(int) { told.Add(1) }}
			if name == "no token" {
				opts.Tokens, opts.AllowedHosts = hangingTokens(release), []string{url}
			}
			shutdown, err := Setup(context.Background(), opts)
			if err != nil {
				t.Fatal(err)
			}
			// More than the queues hold (2048), so they overflow where nothing leaves.
			for range 5000 {
				useAll(context.Background())
			}
			if d := time.Since(start); d > slack {
				t.Errorf("start and work took %s", d)
			}

			ctx, cancel := context.WithTimeout(context.Background(), limit)
			defer cancel()
			start = time.Now()
			err = shutdown(ctx)
			if d := time.Since(start); d > limit+slack {
				t.Errorf("the shutdown took %s with a limit of %s", d, limit)
			}
			refused := name == "401" || name == "403"
			if want := map[bool]int32{true: 1}[refused]; told.Load() != want {
				t.Errorf("told %d times, want %d", told.Load(), want)
			}
			if refused && (err != nil || errs.Load() != 0) {
				t.Errorf("a refusal is also reported as an error: %v, %d", err, errs.Load())
			}
		})
	}
}
