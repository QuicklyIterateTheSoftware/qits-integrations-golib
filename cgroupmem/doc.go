// Package cgroupmem reads the memory and CPU of a cgroup v2 directory, the
// reading service's own or, through a host's cgroup mount, another
// container's (Locate finds it by container id). Every read is a plain file
// read that tolerates the file not being there.
package cgroupmem
