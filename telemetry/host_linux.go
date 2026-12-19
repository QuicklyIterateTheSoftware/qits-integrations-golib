package telemetry

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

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

// containerMetrics reads the whole cgroup (Read, the copy of cgroupmem in
// cgroupread.go), so a service's child processes count too:
//
//	container.cpu.time       cpu.stat user_usec, system_usec, by cpu.mode
//
// container.memory.* is not exported from here (qits-4241): qits-system-goservice
// samples every service container's cgroup (internal/containermem, qits-3830)
// under the service's own service.name with container.id, and a second,
// id-less producer of the same names would interleave with it.
func containerMetrics(m metric.Meter, dir string) error {
	if dir == "" {
		return nil
	}
	cpu, err := m.Float64ObservableCounter("container.cpu.time",
		metric.WithUnit("s"), metric.WithDescription("CPU time of the container's cgroup, by cpu.mode."))
	if err != nil {
		return err
	}
	_, err = m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		s := Read(dir)
		if s.CPUUser != nil {
			o.ObserveFloat64(cpu, *s.CPUUser, cpuUser)
		}
		if s.CPUSystem != nil {
			o.ObserveFloat64(cpu, *s.CPUSystem, cpuSystem)
		}
		return nil
	}, cpu)
	return err
}
