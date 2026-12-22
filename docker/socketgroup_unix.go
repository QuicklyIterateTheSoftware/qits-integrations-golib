//go:build unix

package docker

import (
	"os"
	"strconv"
	"syscall"
)

// groupOf is the gid owning path, or "" when it is absent or unreadable:
// an absent path is an absent group, never a guess. Java: DockerSocketGroup.groupOf.
func groupOf(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return strconv.FormatUint(uint64(st.Gid), 10)
}
