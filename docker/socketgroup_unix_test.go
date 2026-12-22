//go:build unix

package docker

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
)

// The socket group's fallback read. Java: DockerSocketGroupTest. Unix only,
// like groupOf's own reading of a gid.

// Java: DockerSocketGroupTest.aPathThatIsNotThereNamesNoGroup
func TestDockerSocketGroupAPathThatIsNotThereNamesNoGroup(t *testing.T) {
	if got := groupOf(filepath.Join(t.TempDir(), "no-such-socket")); got != "" {
		t.Errorf("groupOf a missing path = %q", got)
	}
}

// Java: DockerSocketGroupTest.anExistingPathAnswersItsOwnGroup
func TestDockerSocketGroupAnExistingPathAnswersItsOwnGroup(t *testing.T) {
	file := filepath.Join(t.TempDir(), "stand-in")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	want := strconv.FormatUint(uint64(fi.Sys().(*syscall.Stat_t).Gid), 10)
	if got := groupOf(file); got != want {
		t.Errorf("groupOf = %q, want %q", got, want)
	}
}

// Go only (Java: DockerSocketGroup.value): an override wins over the socket,
// trimmed; a blank one reads the socket; the answer is read once.
func TestDockerSocketGroupAnOverrideWinsAndTheAnswerIsCached(t *testing.T) {
	if got := NewDockerSocketGroupAt(" 993\n", "/nonexistent").Value(); got != "993" {
		t.Fatalf("%q", got)
	}
	file := filepath.Join(t.TempDir(), "sock")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	g := NewDockerSocketGroupAt("  ", file)
	first := g.Value()
	if first == "" || first != groupOf(file) {
		t.Fatalf("%q", first)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if got := g.Value(); got != first {
		t.Fatalf("not cached: %q", got)
	}
	if got := NewDockerSocketGroupAt("", file).Value(); got != "" {
		t.Fatalf("%q", got)
	}
}
