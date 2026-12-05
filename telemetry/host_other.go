//go:build !linux

package telemetry

import "go.opentelemetry.io/otel/metric"

// The process and container metrics read Linux interfaces; elsewhere a
// service gets the runtime metrics only.

func processMetrics(metric.Meter) error           { return nil }
func findCgroup() string                          { return "" }
func containerMetrics(metric.Meter, string) error { return nil }
