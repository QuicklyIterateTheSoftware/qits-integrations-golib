//go:build linux

package telemetry

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	colmetric "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
)

// fakeHost points the process and cgroup reads at a temporary tree that looks
// like a container with its own cgroup namespace.
func fakeHost(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	proc, cg := filepath.Join(dir, "proc"), filepath.Join(dir, "cgroup")
	files := map[string]string{
		filepath.Join(proc, "statm"):        "2000 300 100 1 0 500 0\n",
		filepath.Join(proc, "cgroup"):       "0::/\n",
		filepath.Join(cg, "memory.current"): "104857600\n",
		filepath.Join(cg, "memory.peak"):    "209715200\n",
		filepath.Join(cg, "memory.max"):     "536870912\n",
		filepath.Join(cg, "memory.stat"):    "anon 52428800\nfile 41943040\nkernel 1000\n",
		filepath.Join(cg, "memory.events"):  "low 0\nhigh 0\nmax 3\noom 1\noom_kill 1\n",
		filepath.Join(cg, "cpu.stat"):       "usage_usec 3000000\nuser_usec 2000000\nsystem_usec 1000000\n",
	}
	for p, c := range files {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	oldProc, oldCg := procSelf, cgroupRoot
	procSelf, cgroupRoot = proc, cg
	t.Cleanup(func() { procSelf, cgroupRoot = oldProc, oldCg })
}

// exportedMetrics runs Setup against a fake collector, shuts it down (which
// flushes one metric export) and returns every metric it received by name.
func exportedMetrics(t *testing.T, during func()) map[string]*metricpb.Metric {
	t.Helper()
	var mu sync.Mutex
	got := map[string]*metricpb.Metric{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/metrics" {
			b, _ := io.ReadAll(r.Body)
			var req colmetric.ExportMetricsServiceRequest
			if err := proto.Unmarshal(b, &req); err != nil {
				t.Errorf("metrics export: %v", err)
			}
			mu.Lock()
			for _, rm := range req.ResourceMetrics {
				for _, sm := range rm.ScopeMetrics {
					for _, m := range sm.Metrics {
						got[m.Name] = m
					}
				}
			}
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ctx := context.Background()
	shutdown, err := Setup(ctx, Options{Endpoint: srv.URL, MetricInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if during != nil {
		during()
	}
	if err := shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	return got
}

// value returns the value of the data point whose attributes contain
// key=val (any point when key is ""), and whether there is one.
func value(m *metricpb.Metric, key, val string) (float64, bool) {
	var points []*metricpb.NumberDataPoint
	switch d := m.Data.(type) {
	case *metricpb.Metric_Gauge:
		points = d.Gauge.DataPoints
	case *metricpb.Metric_Sum:
		points = d.Sum.DataPoints
	case *metricpb.Metric_Histogram:
		return float64(len(d.Histogram.DataPoints)), len(d.Histogram.DataPoints) > 0
	}
	for _, p := range points {
		match := key == ""
		for _, a := range p.Attributes {
			if a.Key == key && a.Value.GetStringValue() == val {
				match = true
			}
		}
		if !match {
			continue
		}
		switch v := p.Value.(type) {
		case *metricpb.NumberDataPoint_AsInt:
			return float64(v.AsInt), true
		case *metricpb.NumberDataPoint_AsDouble:
			return v.AsDouble, true
		}
	}
	return 0, false
}

func TestSetupExportsRuntimeProcessContainerAndSDKMetrics(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "qits-go-demo")
	t.Setenv("OTEL_GO_X_OBSERVABILITY", "") // unset below: Setup turns it on
	os.Unsetenv("OTEL_GO_X_OBSERVABILITY")
	t.Setenv("OTEL_GO_X_SELF_OBSERVABILITY", "")
	os.Unsetenv("OTEL_GO_X_SELF_OBSERVABILITY")
	fakeHost(t)

	got := exportedMetrics(t, func() {
		_, span := otel.Tracer("test").Start(context.Background(), "work")
		span.End()
	})

	for _, name := range []string{
		// Go runtime (go.memory.limit only shows when GOMEMLIMIT is set)
		"go.memory.used", "go.memory.allocated", "go.memory.allocations",
		"go.memory.gc.goal", "go.goroutine.count", "go.processor.limit", "go.config.gogc",
		"go.schedule.duration", "go.gc.cycles", "go.gc.cpu.time",
		// process
		"process.cpu.time", "process.memory.usage", "process.memory.virtual",
	} {
		if _, ok := got[name]; !ok {
			t.Errorf("no %s in the export", name)
		}
	}

	page := float64(os.Getpagesize())
	for _, c := range []struct {
		name, key, val string
		want           float64
	}{
		{"container.memory.usage", "", "", 104857600},
		{"container.memory.peak", "", "", 209715200},
		{"container.memory.limit", "", "", 536870912},
		{"container.memory.anon", "", "", 52428800},
		{"container.memory.file", "", "", 41943040},
		{"container.memory.events", "event", "max", 3},
		{"container.memory.events", "event", "oom", 1},
		{"container.memory.events", "event", "oom_kill", 1},
		{"container.cpu.time", "cpu.mode", "user", 2},
		{"container.cpu.time", "cpu.mode", "system", 1},
		{"process.memory.usage", "", "", 300 * page},
		{"process.memory.virtual", "", "", 2000 * page},
	} {
		m, ok := got[c.name]
		if !ok {
			t.Errorf("no %s in the export", c.name)
			continue
		}
		if v, ok := value(m, c.key, c.val); !ok || v != c.want {
			t.Errorf("%s{%s=%s} = %v (found %v), want %v", c.name, c.key, c.val, v, ok, c.want)
		}
	}

	if _, ok := os.LookupEnv("OTEL_GO_X_OBSERVABILITY"); !ok {
		t.Error("Setup did not turn on the SDK's own metrics")
	}
	sdk := false
	for name := range got {
		if len(name) > 9 && name[:9] == "otel.sdk." {
			sdk = true
		}
	}
	if !sdk {
		t.Errorf("no otel.sdk.* metric in the export: %v", keys(got))
	}
}

func TestNoContainerMetricsWithoutACgroup(t *testing.T) {
	dir := t.TempDir()
	oldProc, oldCg := procSelf, cgroupRoot
	procSelf, cgroupRoot = filepath.Join(dir, "proc"), filepath.Join(dir, "cgroup")
	t.Cleanup(func() { procSelf, cgroupRoot = oldProc, oldCg })

	got := exportedMetrics(t, nil)
	if _, ok := got["go.memory.used"]; !ok {
		t.Error("no runtime metrics")
	}
	for name := range got {
		if len(name) > 10 && name[:10] == "container." {
			t.Errorf("%s exported without a cgroup", name)
		}
	}
}

func TestExplicitFalseKeepsSDKMetricsOff(t *testing.T) {
	t.Setenv("OTEL_GO_X_OBSERVABILITY", "false")
	enableSDKObservability()
	if v := os.Getenv("OTEL_GO_X_OBSERVABILITY"); v != "false" {
		t.Fatalf("OTEL_GO_X_OBSERVABILITY = %q", v)
	}
}

func TestCgroupPathUnderTheRoot(t *testing.T) {
	dir := t.TempDir()
	proc, cg := filepath.Join(dir, "proc"), filepath.Join(dir, "cgroup")
	sub := filepath.Join(cg, "system.slice", "docker-abc.scope")
	_ = os.MkdirAll(proc, 0o755)
	_ = os.MkdirAll(sub, 0o755)
	_ = os.WriteFile(filepath.Join(proc, "cgroup"), []byte("0::/system.slice/docker-abc.scope\n"), 0o644)
	_ = os.WriteFile(filepath.Join(sub, "memory.current"), []byte("1\n"), 0o644)
	oldProc, oldCg := procSelf, cgroupRoot
	procSelf, cgroupRoot = proc, cg
	t.Cleanup(func() { procSelf, cgroupRoot = oldProc, oldCg })
	if got := findCgroup(); got != sub {
		t.Fatalf("findCgroup = %q, want %q", got, sub)
	}
}

func keys(m map[string]*metricpb.Metric) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
