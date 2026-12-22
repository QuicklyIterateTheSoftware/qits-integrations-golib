//go:build unix

package docker

import (
	"os/exec"
	"syscall"
)

// ownGroup starts the child in a process group of its own, so a kill reaches
// whatever it spawned (a wrapper's sleep, a plugin) and not only itself.
func procOwnGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// kill SIGKILLs the child's process group, and the child itself in case the
// group is already gone.
func procKill(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}

// exitCode is the child's exit status, or 128+signal for a child a signal
// ended, as Java's Process.exitValue reports it.
func procExitCode(cmd *exec.Cmd) int {
	state := cmd.ProcessState
	if state == nil {
		return -1
	}
	if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return state.ExitCode()
}
