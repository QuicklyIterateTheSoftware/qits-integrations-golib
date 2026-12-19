package cgroupmem

// This file is the same in cgroupmem and telemetry (only the package line
// differs): the packages of this module never import each other, so the
// domain stays in go.mod alone. cgroupreadcopy_test.go in the root holds the
// copies equal.

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Sample is what one cgroup v2 directory says about memory and CPU. A nil
// field is a file that is missing or unreadable, or a value that is not a
// number; Max is also nil when memory.max is "max" (no limit).
type Sample struct {
	Current *int64 // memory.current, bytes
	Peak    *int64 // memory.peak, bytes (kernel 5.19+)
	Max     *int64 // memory.max, bytes
	Anon    *int64 // memory.stat anon, bytes
	File    *int64 // memory.stat file (page cache), bytes
	// Events holds memory.events' max (limit hit), oom and oom_kill, each
	// only when the file has it.
	Events    map[string]int64
	CPUUser   *float64 // cpu.stat user_usec, in seconds
	CPUSystem *float64 // cpu.stat system_usec, in seconds
}

// Read samples the cgroup v2 directory dir. It never fails: what cannot be
// read is left nil (or out of Events), so a cgroup that went away with its
// container answers an empty Sample.
func Read(dir string) Sample {
	s := Sample{Events: map[string]int64{}}
	if v, ok := readInt(filepath.Join(dir, "memory.current")); ok {
		s.Current = &v
	}
	if v, ok := readInt(filepath.Join(dir, "memory.peak")); ok {
		s.Peak = &v
	}
	if v, ok := readInt(filepath.Join(dir, "memory.max")); ok {
		s.Max = &v
	}
	stat := readKeyed(filepath.Join(dir, "memory.stat"))
	if v, ok := stat["anon"]; ok {
		s.Anon = &v
	}
	if v, ok := stat["file"]; ok {
		s.File = &v
	}
	ev := readKeyed(filepath.Join(dir, "memory.events"))
	for _, e := range []string{"max", "oom", "oom_kill"} {
		if v, ok := ev[e]; ok {
			s.Events[e] = v
		}
	}
	cs := readKeyed(filepath.Join(dir, "cpu.stat"))
	if v, ok := cs["user_usec"]; ok {
		f := float64(v) / 1e6
		s.CPUUser = &f
	}
	if v, ok := cs["system_usec"]; ok {
		f := float64(v) / 1e6
		s.CPUSystem = &f
	}
	return s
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
