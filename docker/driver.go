package docker

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Runner is the process seam: every docker child the Driver starts goes
// through it, so a test installs a scripted fake and needs no docker. Its
// contract is Run's: argv already assembled, env ADDED to this process's
// environment, a mandatory timeout and a bound on the kept output tail.
type Runner interface {
	Run(ctx context.Context, argv []string, env map[string]string, timeout time.Duration, maxChars int) Result
}

// ProcessRunner is the production Runner: Run in this process's directory.
type ProcessRunner struct{}

func (ProcessRunner) Run(ctx context.Context, argv []string, env map[string]string, timeout time.Duration, maxChars int) Result {
	return Run(ctx, "", argv, env, timeout, maxChars)
}

// OpResult is whether a call did what was asked, and docker's text if not.
// Java: ContainersDriver.OpResult (a null detail is "").
type OpResult struct {
	OK     bool
	Detail string
}

// LogTail is a bounded tail of a container's output, and whether its front
// was dropped. Java: ContainersDriver.LogTail.
type LogTail struct {
	Text      string
	Truncated bool
}

// ContainersDriver is the part of the Java driver seam the system runner
// calls (start, stop, remove, logsTail, ensureVolume, removeVolume), so its
// code can take a fake. Every method takes a deadline; a refused value
// (a belt) is an error and no process starts; docker's own answer is the
// OpResult. Java: ContainersDriver (that subset).
type ContainersDriver interface {
	Start(ctx context.Context, name string, timeout time.Duration) (OpResult, error)
	Stop(ctx context.Context, name string, timeout time.Duration) (OpResult, error)
	Remove(ctx context.Context, name string, timeout time.Duration) (OpResult, error)
	LogsTail(ctx context.Context, name string, lines int, timeout time.Duration, maxChars int) (LogTail, error)
	EnsureVolume(ctx context.Context, spec VolumeSpec, labels map[string]string, timeout time.Duration) (OpResult, error)
	RemoveVolume(ctx context.Context, name string, timeout time.Duration) (OpResult, error)
}

// Driver is the docker CLI behind ContainersDriver: Argv assembles the
// command line, the Runner runs it, and the Driver only reads the answer.
// It carries no argv and no timeout of its own. Java: DockerContainersDriver.
type Driver struct {
	argv            Argv
	ns              LabelNamespace
	socketGroup     func() string
	dockerConfigDir string
	runner          Runner
	log             *slog.Logger
}

var _ ContainersDriver = (*Driver)(nil)

// DriverOption configures NewDriver.
type DriverOption func(*Driver)

// WithRunner replaces the process seam (tests).
func WithRunner(r Runner) DriverOption { return func(d *Driver) { d.runner = r } }

// WithLogger sets where the driver's warnings go (default slog.Default()).
func WithLogger(l *slog.Logger) DriverOption { return func(d *Driver) { d.log = l } }

// WithDockerConfigDir points every child's DOCKER_CONFIG at dir whenever
// dir/config.json exists (qits-879); otherwise the environment is left as is.
func WithDockerConfigDir(dir string) DriverOption {
	return func(d *Driver) { d.dockerConfigDir = dir }
}

// NewDriver is a driver shelling out to binary, labelling under ns, and
// joining socketGroup's answer beside a socket bind (nil: none; typically
// NewDockerSocketGroup("").Value). Only the driver's run reads socketGroup,
// and run is not ported yet: the runner creates its containers through Argv.
// Java: new DockerContainersDriver(runtimeBinary, namespace, socketGroup[, dockerConfigDir]).
func NewDriver(binary string, ns LabelNamespace, socketGroup func() string, opts ...DriverOption) *Driver {
	if socketGroup == nil {
		socketGroup = func() string { return "" }
	}
	d := &Driver{argv: Argv{Binary: binary}, ns: ns, socketGroup: socketGroup, runner: ProcessRunner{}}
	for _, o := range opts {
		o(d)
	}
	if d.log == nil {
		d.log = slog.Default()
	}
	return d
}

// Start starts the container already there under this name, keeping its
// identity. Java: DockerContainersDriver.start.
func (d *Driver) Start(ctx context.Context, name string, timeout time.Duration) (OpResult, error) {
	argv, err := d.argv.Start(name)
	if err != nil {
		return OpResult{}, err
	}
	return d.op(ctx, "start "+name, argv, timeout), nil
}

// Stop stops it, leaving it restartable. Java: DockerContainersDriver.stop.
func (d *Driver) Stop(ctx context.Context, name string, timeout time.Duration) (OpResult, error) {
	argv, err := d.argv.Stop(name)
	if err != nil {
		return OpResult{}, err
	}
	return d.op(ctx, "stop "+name, argv, timeout), nil
}

// Remove removes it, running or not. Java: DockerContainersDriver.remove.
func (d *Driver) Remove(ctx context.Context, name string, timeout time.Duration) (OpResult, error) {
	argv, err := d.argv.Rm(name)
	if err != nil {
		return OpResult{}, err
	}
	return d.op(ctx, "remove "+name, argv, timeout), nil
}

// LogsTail is the tail of a container's output, bounded while read. A failed
// call still answers what docker said (that is the diagnosis), and a timeout
// reads as truncated. Java: DockerContainersDriver.logsTail.
func (d *Driver) LogsTail(ctx context.Context, name string, lines int, timeout time.Duration, maxChars int) (LogTail, error) {
	argv, err := d.argv.LogsTail(name, lines)
	if err != nil {
		return LogTail{}, err
	}
	result := d.docker(ctx, argv, nil, timeout, maxChars)
	if !succeeded(result) {
		d.log.Debug("Could not read the logs of " + name + ": " + brief(result.Output))
	}
	return LogTail{Text: result.Output, Truncated: result.Truncated || result.TimedOut}, nil
}

// EnsureVolume creates the volume, labelled; docker's create is idempotent.
// Java: DockerContainersDriver.ensureVolume.
func (d *Driver) EnsureVolume(ctx context.Context, spec VolumeSpec, labels map[string]string, timeout time.Duration) (OpResult, error) {
	argv, err := d.argv.VolumeCreate(d.ns, spec, labels)
	if err != nil {
		return OpResult{}, err
	}
	return d.op(ctx, "create the volume "+spec.Name, argv, timeout), nil
}

// RemoveVolume removes the named volume. Java: DockerContainersDriver.removeVolume.
func (d *Driver) RemoveVolume(ctx context.Context, name string, timeout time.Duration) (OpResult, error) {
	argv, err := d.argv.VolumeRm(name)
	if err != nil {
		return OpResult{}, err
	}
	return d.op(ctx, "remove the volume "+name, argv, timeout), nil
}

// op is a call whose whole answer is "did it work".
func (d *Driver) op(ctx context.Context, what string, argv []string, timeout time.Duration) OpResult {
	result := d.docker(ctx, argv, nil, timeout, ShortMaxChars)
	if succeeded(result) {
		return OpResult{OK: true}
	}
	d.log.Warn("Could not " + what + ": " + brief(result.Output))
	return OpResult{OK: false, Detail: result.Output}
}

// docker is every child this driver starts, so the credential decision is
// made once: DOCKER_CONFIG is the embedder's dir when dir/config.json exists.
func (d *Driver) docker(ctx context.Context, argv []string, extra map[string]string, timeout time.Duration, maxChars int) Result {
	return d.runner.Run(ctx, argv, environment(extra, d.dockerConfigDir), timeout, maxChars)
}

// dockerConfigFile is the CLI's own file name inside $DOCKER_CONFIG.
const dockerConfigFile = "config.json"

func environment(extra map[string]string, dir string) map[string]string {
	if isBlank(dir) {
		return extra
	}
	if fi, err := os.Stat(filepath.Join(dir, dockerConfigFile)); err != nil || !fi.Mode().IsRegular() {
		return extra
	}
	env := make(map[string]string, len(extra)+1)
	for k, v := range extra {
		env[k] = v
	}
	env["DOCKER_CONFIG"] = dir
	return env
}

func succeeded(r Result) bool { return r.ExitCode == 0 && !r.TimedOut }

// briefChars is how much of a docker message is echoed into a log line.
const briefChars = 400

// brief renders a docker message for a log line: control characters become
// spaces and the length is capped, so a value cannot forge a second entry.
func brief(message string) string {
	if isBlank(message) {
		return "no detail"
	}
	var out strings.Builder
	n := 0
	for _, r := range javaStrip(message) {
		if n == briefChars {
			break
		}
		if isISOControl(r) {
			r = ' '
		}
		out.WriteRune(r)
		n++
	}
	return out.String()
}

// javaStrip is String.strip: leading and trailing Character.isWhitespace.
func javaStrip(s string) string {
	return strings.TrimFunc(s, isJavaWhitespace)
}

// DockerSocketGroup is which group owns the host's docker socket, the one
// value Create renders as a --group-add, and only beside the socket bind. It
// is read off the socket by the process holding it, never asked of a caller;
// an override replaces the reading. Absent reads as "", which renders no
// flag. Read once and cached. Java: DockerSocketGroup.
type DockerSocketGroup struct {
	override string
	socket   string
	once     sync.Once
	value    string
}

// NewDockerSocketGroup reads DockerSocket unless override names a group.
// Java: new DockerSocketGroup(Optional).
func NewDockerSocketGroup(override string) *DockerSocketGroup {
	return &DockerSocketGroup{override: override, socket: DockerSocket}
}

// NewDockerSocketGroupAt reads socket instead. Java: new DockerSocketGroup(Optional, Path).
func NewDockerSocketGroupAt(override, socket string) *DockerSocketGroup {
	return &DockerSocketGroup{override: override, socket: socket}
}

// Value is the group to join beside a socket bind, or "" when there is none.
// Java: DockerSocketGroup.value.
func (g *DockerSocketGroup) Value() string {
	g.once.Do(func() {
		if !isBlank(g.override) {
			// String.trim: every char up to and including the space.
			g.value = strings.TrimFunc(g.override, func(r rune) bool { return r <= ' ' })
		} else {
			g.value = groupOf(g.socket)
		}
		if g.value == "" {
			slog.Info("The docker socket's group is unknown; a socket bind will join no group")
		} else {
			slog.Info("The docker socket's group is " + g.value)
		}
	})
	return g.value
}
