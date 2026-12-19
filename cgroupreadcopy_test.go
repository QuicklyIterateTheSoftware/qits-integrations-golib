package golib

import (
	"os"
	"strings"
	"testing"
)

// TestCgroupReadCopiesAreEqual: cgroupmem exports the cgroup v2 reader and
// telemetry reads its own cgroup with it (qits-3830). The packages never
// import each other, so telemetry carries a copy; a drifted copy would make
// the container.* series and another service's reading of a cgroup disagree.
func TestCgroupReadCopiesAreEqual(t *testing.T) {
	var first string
	for _, path := range []string{"cgroupmem/read.go", "telemetry/cgroupread.go"} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		_, body, _ := strings.Cut(string(raw), "\n")
		if first == "" {
			first = body
		} else if body != first {
			t.Errorf("%s differs from cgroupmem/read.go", path)
		}
	}
}
