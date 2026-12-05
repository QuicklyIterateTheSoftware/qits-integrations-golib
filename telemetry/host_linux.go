package telemetry

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Paths the host metrics read; tests point them at a fake tree.
var (
	procSelf   = "/proc/self"
	cgroupRoot = "/sys/fs/cgroup"
)

// processMetrics: process.cpu.time from getrusage, process.memory.usage
// (resident) and process.memory.virtual from /proc/self/statm. These cover
// this process only; its children (git, for example) show in the container
// metrics.
func processMetrics(m metric.Meter) error {
	cpu, err := m.Float64ObservableCounter("process.cpu.time",
		metric.WithUnit("s"), metric.WithDescription("CPU time of this process, by cpu.mode."))
	if err != nil {
		return err
	}
	rss, err := m.Int64ObservableUpDownCounter("process.memory.usage",
		metric.WithUnit("By"), metric.WithDescription("Resident memory of this process."))
	if err != nil {
		return err
	}
	virt, err := m.Int64ObservableUpDownCounter("process.memory.virtual",
		metric.WithUnit("By"), metric.WithDescription("Virtual memory of this process."))
	if err != nil {
		return err
	}
	page := int64(os.Getpagesize())
	_, err = m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		var ru syscall.Rusage
		if syscall.Getrusage(syscall.RUSAGE_SELF, &ru) == nil {
			o.ObserveFloat64(cpu, seconds(ru.Utime), cpuUser)
			o.ObserveFloat64(cpu, seconds(ru.Stime), cpuSystem)
		}
		if b, err := os.ReadFile(filepath.Join(procSelf, "statm")); err == nil {
			f := strings.Fields(string(b))
			if len(f) >= 2 {
				if v, err := strconv.ParseInt(f[0], 10, 64); err == nil {
					o.ObserveInt64(virt, v*page)
				}
				if v, err := strconv.ParseInt(f[1], 10, 64); err == nil {
					o.ObserveInt64(rss, v*page)
				}
			}
		}
		return nil
	}, cpu, rss, virt)
	return err
}

func seconds(t syscall.Timeval) float64 {
	return float64(t.Sec) + float64(t.Usec)/1e6
}

// findCgroup returns the directory of this process's cgroup v2, or "" when
// there is none (cgroup v1, or not in a container). In a container with its
// own cgroup namespace, /proc/self/cgroup says "0::/" and the cgroup is the
// mount root; otherwise the path under the root is tried first.
func findCgroup() string {
	var dirs []string
	if b, err := os.ReadFile(filepath.Join(procSelf, "cgroup")); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if p, ok := strings.CutPrefix(line, "0::"); ok {
				dirs = append(dirs, filepath.Join(cgroupRoot, filepath.Clean("/"+p)))
			}
		}
	}
	dirs = append(dirs, cgroupRoot)
	for _, d := range dirs {
		if _, err := os.Stat(filepath.Join(d, "memory.current")); err == nil {
			return d
		}
	}
	return ""
}

// containerMetrics reads the whole cgroup, so a service's child processes
// count too. Names follow the semantic conventions where they have one
// (container.memory.usage, container.cpu.time):
//
//	container.memory.usage   memory.current
//	container.memory.peak    memory.peak
//	container.memory.limit   memory.max, when it is not "max"
//	container.memory.anon    memory.stat anon
//	container.memory.file    memory.stat file (page cache)
//	container.memory.events  memory.events, by event: max, oom, oom_kill
//	container.cpu.time       cpu.stat user_usec, system_usec, by cpu.mode
func containerMetrics(m metric.Meter, dir string) error {
	if dir == "" {
		return nil
	}
	gauge := func(name, desc string) (metric.Int64ObservableGauge, error) {
		return m.Int64ObservableGauge(name, metric.WithUnit("By"), metric.WithDescription(desc))
	}
	usage, err := gauge("container.memory.usage", "Memory of the container's cgroup (memory.current).")
	if err != nil {
		return err
	}
	peak, err := gauge("container.memory.peak", "Highest memory of the container's cgroup (memory.peak).")
	if err != nil {
		return err
	}
	limit, err := gauge("container.memory.limit", "Memory limit of the container's cgroup (memory.max).")
	if err != nil {
		return err
	}
	anon, err := gauge("container.memory.anon", "Anonymous memory of the container's cgroup (memory.stat anon).")
	if err != nil {
		return err
	}
	file, err := gauge("container.memory.file", "Page cache of the container's cgroup (memory.stat file).")
	if err != nil {
		return err
	}
	events, err := m.Int64ObservableCounter("container.memory.events",
		metric.WithUnit("{event}"), metric.WithDescription("memory.events of the container's cgroup: max (limit hit), oom, oom_kill."))
	if err != nil {
		return err
	}
	cpu, err := m.Float64ObservableCounter("container.cpu.time",
		metric.WithUnit("s"), metric.WithDescription("CPU time of the container's cgroup, by cpu.mode."))
	if err != nil {
		return err
	}
	eventAttrs := map[string]metric.ObserveOption{}
	for _, e := range []string{"max", "oom", "oom_kill"} {
		eventAttrs[e] = metric.WithAttributeSet(attribute.NewSet(attribute.String("event", e)))
	}
	_, err = m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		if v, ok := readInt(filepath.Join(dir, "memory.current")); ok {
			o.ObserveInt64(usage, v)
		}
		if v, ok := readInt(filepath.Join(dir, "memory.peak")); ok {
			o.ObserveInt64(peak, v)
		}
		if v, ok := readInt(filepath.Join(dir, "memory.max")); ok {
			o.ObserveInt64(limit, v)
		}
		stat := readKeyed(filepath.Join(dir, "memory.stat"))
		if v, ok := stat["anon"]; ok {
			o.ObserveInt64(anon, v)
		}
		if v, ok := stat["file"]; ok {
			o.ObserveInt64(file, v)
		}
		ev := readKeyed(filepath.Join(dir, "memory.events"))
		for e, opt := range eventAttrs {
			if v, ok := ev[e]; ok {
				o.ObserveInt64(events, v, opt)
			}
		}
		cs := readKeyed(filepath.Join(dir, "cpu.stat"))
		if v, ok := cs["user_usec"]; ok {
			o.ObserveFloat64(cpu, float64(v)/1e6, cpuUser)
		}
		if v, ok := cs["system_usec"]; ok {
			o.ObserveFloat64(cpu, float64(v)/1e6, cpuSystem)
		}
		return nil
	}, usage, peak, limit, anon, file, events, cpu)
	return err
}

// readInt reads a one-number cgroup file; "max" and absent files are not a value.
func readInt(path string) (int64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseInt(string(bytes.TrimSpace(b)), 10, 64)
	return v, err == nil
}

// readKeyed reads a "key value" per line cgroup file.
func readKeyed(path string) map[string]int64 {
	out := map[string]int64{}
	b, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), " ")
		if !ok {
			continue
		}
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			out[k] = n
		}
	}
	return out
}
