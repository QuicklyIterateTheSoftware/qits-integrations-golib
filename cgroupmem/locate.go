package cgroupmem

import (
	"os"
	"path/filepath"
	"strings"
)

// searchDepth bounds the search for a container's cgroup below the root.
const searchDepth = 3

// Locate finds a docker container's cgroup v2 directory under root, a host's
// cgroup mount (for example /sys/fs/cgroup bound read-only into the reading
// container). driver is docker's cgroup driver (`docker info`): "systemd"
// tries system.slice/docker-<id>.scope, "cgroupfs" tries docker/<id>, and
// anything else tries both. When that directory is not there, the tree is
// searched breadth first, at most three levels deep, for a directory named
// docker-<id>.scope or <id>. It answers "" when there is none, and for an
// empty id or one holding "/" or "..". Unreadable directories are skipped.
// Behaviour follows qits-system-runner-daemon's MemorySampler.
func Locate(root, containerID, driver string) string {
	if containerID == "" || strings.Contains(containerID, "/") || strings.Contains(containerID, "..") || !isDir(root) {
		return ""
	}
	scope := "docker-" + containerID + ".scope"
	var candidates []string
	if driver != "cgroupfs" {
		candidates = append(candidates, filepath.Join(root, "system.slice", scope))
	}
	if driver != "systemd" {
		candidates = append(candidates, filepath.Join(root, "docker", containerID))
	}
	for _, c := range candidates {
		if isDir(c) {
			return c
		}
	}
	level := []string{root}
	for d := 0; d < searchDepth && len(level) > 0; d++ {
		var next []string
		for _, dir := range level {
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				child := filepath.Join(dir, e.Name())
				if e.Name() == scope || e.Name() == containerID {
					return child
				}
				next = append(next, child)
			}
		}
		level = next
	}
	return ""
}

func isDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}
