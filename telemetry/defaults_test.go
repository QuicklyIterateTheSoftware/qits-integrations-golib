package telemetry

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	collog "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetric "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"
)

// export is one request as the collector got it.
type export struct {
	path     string
	header   http.Header
	body     []byte
	resource map[string]string
}

type collector struct {
	*httptest.Server
	mu  sync.Mutex
	got []export
}

func (c *collector) exports() []export {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.got)
}

// newCollector records every export and answers with status.
func newCollector(t *testing.T, status int) *collector {
	t.Helper()
	c := &collector{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.got = append(c.got, export{r.URL.Path, r.Header, body, resourceOf(t, r.URL.Path, body)})
		c.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(c.Close)
	return c
}

func resourceOf(t *testing.T, path string, body []byte) map[string]string {
	var res *resourcepb.Resource
	var err error
	switch path {
	case "/v1/traces":
		var m coltrace.ExportTraceServiceRequest
		err = proto.Unmarshal(body, &m)
		res = m.ResourceSpans[0].Resource
	case "/v1/metrics":
		var m colmetric.ExportMetricsServiceRequest
		err = proto.Unmarshal(body, &m)
		res = m.ResourceMetrics[0].Resource
	case "/v1/logs":
		var m collog.ExportLogsServiceRequest
		err = proto.Unmarshal(body, &m)
		res = m.ResourceLogs[0].Resource
	default:
		t.Errorf("a request to %s", path)
	}
	if err != nil {
		t.Error(err)
	}
	attrs := map[string]string{}
	for _, a := range res.GetAttributes() {
		attrs[a.Key] = a.Value.GetStringValue()
	}
	return attrs
}

// unsetSDKObservability lets Setup see an environment it has not written yet.
func unsetSDKObservability(t *testing.T) {
	t.Helper()
	for _, k := range observabilityEnvs {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
}

// changedNames are the names that differ between two environments; never the
// values, which may be secrets.
func changedNames(before, after []string) []string {
	names := map[string]bool{}
	for _, pair := range [][2][]string{{before, after}, {after, before}} {
		for _, e := range pair[0] {
			if !slices.Contains(pair[1], e) {
				name, _, _ := strings.Cut(e, "=")
				names[name] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(names))
}

// useAll sends one span, one log record and one count.
func useAll(ctx context.Context) {
	ctx, span := otel.Tracer("test").Start(ctx, "work")
	Logger("test").InfoContext(ctx, "hello")
	counter, _ := otel.Meter("test").Int64Counter("things")
	counter.Add(ctx, 1)
	span.End()
}

// TestDefaultsOfAService pins what every service sends and what Setup writes
// into its environment: an option for another sender must not move it.
func TestDefaultsOfAService(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "qits-go-demo")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment=dev")
	unsetSDKObservability(t)

	// A refusal changes nothing for a service either: every signal is sent.
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized} {
		os.Unsetenv(observabilityEnvs[0])
		c := newCollector(t, status)
		before := os.Environ()
		shutdown, err := Setup(context.Background(), Options{
			Endpoint: c.URL, Tokens: staticTokens("svc"), AllowedHosts: []string{c.URL}, MetricInterval: time.Hour,
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := changedNames(before, os.Environ()); !slices.Equal(got, []string{"OTEL_GO_X_OBSERVABILITY"}) {
			t.Errorf("Setup changed %v in the environment", got)
		}
		useAll(context.Background())
		if err := shutdown(context.Background()); (err == nil) != (status == http.StatusOK) {
			t.Errorf("%d: shutdown: %v", status, err)
		}

		var paths []string
		for _, e := range c.exports() {
			paths = append(paths, e.path)
			names := slices.Sorted(maps.Keys(e.header))
			if want := []string{"Accept-Encoding", "Authorization", "Content-Length", "Content-Type", "User-Agent"}; !slices.Equal(names, want) {
				t.Errorf("%s: headers %v, want %v", e.path, names, want)
			}
			if e.header.Get("Authorization") != "Bearer svc" || e.header.Get("Content-Type") != "application/x-protobuf" {
				t.Errorf("%s: another bearer or content type", e.path)
			}
			keys := slices.Sorted(maps.Keys(e.resource))
			if want := []string{"deployment.environment", "service.name", "telemetry.sdk.language", "telemetry.sdk.name", "telemetry.sdk.version"}; !slices.Equal(keys, want) {
				t.Errorf("%s: resource %v, want %v", e.path, keys, want)
			}
			if e.resource["service.name"] != "qits-go-demo" || e.resource["deployment.environment"] != "dev" {
				t.Errorf("%s: resource %v", e.path, e.resource)
			}
		}
		if slices.Sort(paths); !slices.Equal(paths, []string{"/v1/logs", "/v1/metrics", "/v1/traces"}) {
			t.Errorf("%d: requests %v", status, paths)
		}
	}
}
