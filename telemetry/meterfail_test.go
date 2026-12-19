//go:build linux

package telemetry

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

// failingMeter makes instruments and callbacks until left reaches zero, then
// refuses every further one. calls counts what was asked for.
type failingMeter struct {
	noop.Meter
	left, calls int
}

var errMeter = errors.New("meter refused")

func (m *failingMeter) step() error {
	m.calls++
	if m.left == 0 {
		return errMeter
	}
	m.left--
	return nil
}

func (m *failingMeter) Int64ObservableCounter(n string, o ...metric.Int64ObservableCounterOption) (metric.Int64ObservableCounter, error) {
	if err := m.step(); err != nil {
		return nil, err
	}
	return m.Meter.Int64ObservableCounter(n, o...)
}

func (m *failingMeter) Float64ObservableCounter(n string, o ...metric.Float64ObservableCounterOption) (metric.Float64ObservableCounter, error) {
	if err := m.step(); err != nil {
		return nil, err
	}
	return m.Meter.Float64ObservableCounter(n, o...)
}

func (m *failingMeter) Int64ObservableUpDownCounter(n string, o ...metric.Int64ObservableUpDownCounterOption) (metric.Int64ObservableUpDownCounter, error) {
	if err := m.step(); err != nil {
		return nil, err
	}
	return m.Meter.Int64ObservableUpDownCounter(n, o...)
}

func (m *failingMeter) Int64ObservableGauge(n string, o ...metric.Int64ObservableGaugeOption) (metric.Int64ObservableGauge, error) {
	if err := m.step(); err != nil {
		return nil, err
	}
	return m.Meter.Int64ObservableGauge(n, o...)
}

func (m *failingMeter) RegisterCallback(f metric.Callback, i ...metric.Observable) (metric.Registration, error) {
	if err := m.step(); err != nil {
		return nil, err
	}
	return m.Meter.RegisterCallback(f, i...)
}

type failingProvider struct {
	noop.MeterProvider
	m *failingMeter
}

func (p failingProvider) Meter(string, ...metric.MeterOption) metric.Meter { return p.m }

// TestEveryMetricFailureIsReported refuses each instrument and callback in
// turn: startMetrics must return the error every time.
func TestEveryMetricFailureIsReported(t *testing.T) {
	fakeHost(t)
	if findCgroup() == "" {
		t.Fatal("the fake host has no cgroup, so container.cpu.time is not tried")
	}
	all := &failingMeter{left: -1}
	if err := startMetrics(failingProvider{m: all}); err != nil {
		t.Fatalf("with nothing refused: %v", err)
	}
	if all.calls < 10 {
		t.Fatalf("only %d instruments and callbacks", all.calls)
	}
	for k := 0; k < all.calls; k++ {
		m := &failingMeter{left: k}
		if err := startMetrics(failingProvider{m: m}); !errors.Is(err, errMeter) {
			t.Errorf("refusing call %d of %d: err = %v", k+1, all.calls, err)
		}
	}
}

func TestCgroupFileReadersSkipWhatIsNotAValue(t *testing.T) {
	dir := t.TempDir()
	if v, ok := readInt(filepath.Join(dir, "absent")); ok || v != 0 {
		t.Fatalf("absent file: %d %v", v, ok)
	}
	if got := readKeyed(filepath.Join(dir, "absent")); len(got) != 0 {
		t.Fatalf("absent file: %v", got)
	}
	p := filepath.Join(dir, "memory.stat")
	if err := os.WriteFile(p, []byte("garbage\nanon 5\nfile x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := readKeyed(p)
	if len(got) != 1 || got["anon"] != 5 {
		t.Fatalf("readKeyed = %v", got)
	}
}
