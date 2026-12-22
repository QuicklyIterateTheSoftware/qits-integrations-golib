package docker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeRunner records every call and answers a scripted Result.
type fakeRunner struct {
	calls  [][]string
	envs   []map[string]string
	limits []int
	answer Result
}

func (f *fakeRunner) Run(_ context.Context, argv []string, env map[string]string, _ time.Duration, maxChars int) Result {
	f.calls = append(f.calls, argv)
	f.envs = append(f.envs, env)
	f.limits = append(f.limits, maxChars)
	return f.answer
}

func fakeDriver(answer Result, opts ...DriverOption) (*Driver, *fakeRunner) {
	fake := &fakeRunner{answer: answer}
	return NewDriver("docker", argvWsRun, nil, append([]DriverOption{WithRunner(fake)}, opts...)...), fake
}

// Java: DockerContainersDriverNamespaceTest.anOwnerLabelInsideTheDriversNamespaceIsRefusedBeforeAnyProcessStarts
// (the ensureVolume half; run is not on the runner's driver surface)
func TestAnOwnerLabelInsideTheDriversNamespaceIsRefusedBeforeAnyProcessStarts(t *testing.T) {
	driver, fake := fakeDriver(Result{})
	_, err := driver.EnsureVolume(context.Background(),
		VolumeSpec{Name: "v", ExtraLabels: map[string]string{"qits.workspaces.runner.managed": "volume"}}, nil, 30*time.Second)
	if !errors.Is(err, ErrRefused) {
		t.Fatal(err)
	}
	for _, refused := range []func() error{
		func() error { _, err := driver.Start(context.Background(), "-x", time.Second); return err },
		func() error { _, err := driver.Stop(context.Background(), "a b", time.Second); return err },
		func() error { _, err := driver.Remove(context.Background(), "", time.Second); return err },
		func() error { _, err := driver.RemoveVolume(context.Background(), "a/b", time.Second); return err },
		func() error { _, err := driver.LogsTail(context.Background(), "c", 0, time.Second, 100); return err },
	} {
		if err := refused(); !errors.Is(err, ErrRefused) {
			t.Fatal(err)
		}
	}
	if len(fake.calls) != 0 {
		t.Fatalf("no docker process may have started: %q", fake.calls)
	}
}

// Go only: each driver call issues the argv its builder renders, with the
// short bound, and reads exit 0 without a timeout as success.
func TestTheDriverIssuesItsBuildersArgvs(t *testing.T) {
	driver, fake := fakeDriver(Result{ExitCode: 0})
	ctx := context.Background()
	labels, err := argvWsRun.ForOwnerVolume("qits-ci")
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []func() (OpResult, error){
		func() (OpResult, error) { return driver.Start(ctx, "c", time.Second) },
		func() (OpResult, error) { return driver.Stop(ctx, "c", time.Second) },
		func() (OpResult, error) { return driver.Remove(ctx, "c", time.Second) },
		func() (OpResult, error) { return driver.EnsureVolume(ctx, VolumeSpec{Name: "v"}, labels, time.Second) },
		func() (OpResult, error) { return driver.RemoveVolume(ctx, "v", time.Second) },
	} {
		if r, err := call(); err != nil || !r.OK || r.Detail != "" {
			t.Fatal(r, err)
		}
	}
	want := [][]string{
		{"docker", "start", "c"},
		{"docker", "stop", "c"},
		{"docker", "rm", "-f", "c"},
		{"docker", "volume", "create", "--label", "qits.workspaces.runner.managed=volume",
			"--label", "qits.workspaces.runner.owner=qits-ci", "v"},
		{"docker", "volume", "rm", "v"},
	}
	if len(fake.calls) != len(want) {
		t.Fatal(fake.calls)
	}
	for i := range want {
		eqArgv(t, want[i], fake.calls[i])
		if fake.limits[i] != ShortMaxChars {
			t.Fatal(fake.limits[i])
		}
	}
}

// Go only: a non-zero exit or a timeout is a failed op carrying docker's text.
func TestAFailedOpCarriesDockersText(t *testing.T) {
	for _, answer := range []Result{
		{ExitCode: 1, Output: "Error: No such container: c"},
		{ExitCode: 0, Output: "Error: No such container: c", TimedOut: true},
	} {
		driver, _ := fakeDriver(answer)
		r, err := driver.Stop(context.Background(), "c", time.Second)
		if err != nil || r.OK || r.Detail != "Error: No such container: c" {
			t.Fatal(r, err)
		}
	}
}

// Go only: a log tail answers what docker said even on failure, and a
// timeout reads as truncated.
func TestALogTailIsWhatDockerSaid(t *testing.T) {
	driver, fake := fakeDriver(Result{ExitCode: 0, Output: "line\n", TimedOut: true})
	tail, err := driver.LogsTail(context.Background(), "c", 200, time.Second, 4096)
	if err != nil || tail.Text != "line\n" || !tail.Truncated {
		t.Fatal(tail, err)
	}
	eqArgv(t, []string{"docker", "logs", "--tail", "200", "c"}, fake.calls[0])
	if fake.limits[0] != 4096 {
		t.Fatal(fake.limits)
	}
}

// Go only (Java: DockerContainersDriver's DOCKER_CONFIG, qits-879): the
// config dir reaches the child only when it holds a config.json.
func TestTheDockerConfigReachesTheChildOnlyWhenItHoldsAConfig(t *testing.T) {
	dir := t.TempDir()
	driver, fake := fakeDriver(Result{}, WithDockerConfigDir(dir))
	if _, err := driver.Start(context.Background(), "c", time.Second); err != nil {
		t.Fatal(err)
	}
	if len(fake.envs[0]) != 0 {
		t.Fatal(fake.envs[0])
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := driver.Start(context.Background(), "c", time.Second); err != nil {
		t.Fatal(err)
	}
	if fake.envs[1]["DOCKER_CONFIG"] != dir {
		t.Fatal(fake.envs[1])
	}
}

// Go only: brief is one line of at most 400 characters.
func TestABriefIsOneBoundedLine(t *testing.T) {
	if got := brief("  \n "); got != "no detail" {
		t.Fatal(got)
	}
	if got := brief(" a\nb\tc \n"); got != "a b c" {
		t.Fatalf("%q", got)
	}
	if got := brief(strings.Repeat("é", 500)); got != strings.Repeat("é", 400) {
		t.Fatal(len(got))
	}
}

// Java: DockerContainersDriverNamespaceTest.theDriverRendersItsOwnNamespace (the volume half),
// against a stand-in docker binary through the real process seam.
func TestTheDriverRunsAStandInBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in is a shell script")
	}
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")
	bin := filepath.Join(dir, "docker")
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\" >> '" + seen + "'; done\necho done\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	driver := NewDriver(bin, argvWsRun, nil)
	labels, err := argvWsRun.ForOwnerVolume("qits-ci")
	if err != nil {
		t.Fatal(err)
	}
	r, err := driver.EnsureVolume(context.Background(), VolumeSpec{Name: "v"}, labels, 30*time.Second)
	if err != nil || !r.OK {
		t.Fatal(r, err)
	}
	got, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	argv := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	eqArgv(t, []string{"volume", "create", "--label", "qits.workspaces.runner.managed=volume",
		"--label", "qits.workspaces.runner.owner=qits-ci", "v"}, argv)
	if slices.ContainsFunc(argv, func(s string) bool { return strings.Contains(s, "qits.containers.") }) {
		t.Fatal(argv)
	}
}
