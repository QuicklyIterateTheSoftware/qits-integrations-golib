package telemetry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime/metrics"

	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// meterName is the scope of the process, container and GC metrics.
const meterName = "qits-integrations-golib/telemetry"

// observabilityEnvs turn on the SDK's own metrics (otel.sdk.*), the Go
// counterpart of what Quarkus exports. The SDK reads them when a provider or
// exporter is built.
var observabilityEnvs = []string{"OTEL_GO_X_OBSERVABILITY", "OTEL_GO_X_SELF_OBSERVABILITY"}

// enableSDKObservability sets OTEL_GO_X_OBSERVABILITY=true unless the
// operator set either name, so an explicit "false" wins.
func enableSDKObservability() {
	for _, k := range observabilityEnvs {
		if _, set := os.LookupEnv(k); set {
			return
		}
	}
	_ = os.Setenv(observabilityEnvs[0], "true")
}

// startServiceMetrics is startMetrics; a test replaces it to make Setup
// meet a failure.
var startServiceMetrics = startMetrics

// startMetrics registers every metric Setup gives a service: the Go runtime
// (go.memory.*, go.goroutine.count, go.processor.limit, go.config.gogc), GC
// cycles and GC CPU, the process (process.cpu.time, process.memory.*), and
// the container's cgroup (container.cpu.time) where there is one;
// container.memory.* comes from qits-system-goservice (qits-4241).
// go.schedule.duration comes from runtime.NewProducer on the reader.
func startMetrics(mp metric.MeterProvider) error {
	if err := runtime.Start(runtime.WithMeterProvider(mp)); err != nil {
		return fmt.Errorf("telemetry: runtime metrics: %w", err)
	}
	m := mp.Meter(meterName)
	return errors.Join(gcMetrics(m), processMetrics(m), containerMetrics(m, findCgroup()))
}

// gcMetrics adds what the runtime instrumentation leaves out of the GC.
func gcMetrics(m metric.Meter) error {
	cycles, err := m.Int64ObservableCounter("go.gc.cycles",
		metric.WithUnit("{gc_cycle}"), metric.WithDescription("Completed GC cycles."))
	if err != nil {
		return err
	}
	cpu, err := m.Float64ObservableCounter("go.gc.cpu.time",
		metric.WithUnit("s"), metric.WithDescription("CPU time spent on garbage collection (estimate)."))
	if err != nil {
		return err
	}
	samples := []metrics.Sample{{Name: "/gc/cycles/total:gc-cycles"}, {Name: "/cpu/classes/gc/total:cpu-seconds"}}
	_, err = m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		metrics.Read(samples)
		if v := samples[0].Value; v.Kind() == metrics.KindUint64 {
			o.ObserveInt64(cycles, int64(v.Uint64()))
		}
		if v := samples[1].Value; v.Kind() == metrics.KindFloat64 {
			o.ObserveFloat64(cpu, v.Float64())
		}
		return nil
	}, cycles, cpu)
	return err
}

var (
	cpuUser   = metric.WithAttributeSet(attribute.NewSet(attribute.String("cpu.mode", "user")))
	cpuSystem = metric.WithAttributeSet(attribute.NewSet(attribute.String("cpu.mode", "system")))
)
