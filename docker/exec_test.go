package docker

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// The DOCKER exec relay's argv (qits-2289). Java: ExecArgvTest.

const execLease = "qits-system-runner-lease-l1-r1"

func execRender(t *testing.T, binary, reference string, command []string) []string {
	t.Helper()
	argv, err := Argv{Binary: binary}.Exec(reference, command)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	return argv
}

func execRefused(t *testing.T, message, reference string, command []string) {
	t.Helper()
	argv, err := Argv{Binary: "docker"}.Exec(reference, command)
	if err == nil {
		t.Fatalf("rendered %q, want a refusal starting %q", argv, message)
	}
	if !errors.Is(err, ErrRefused) || !strings.HasPrefix(err.Error(), message) {
		t.Errorf("refusal %q, want one starting %q", err, message)
	}
}

func execEqual(t *testing.T, want, got []string) {
	t.Helper()
	if !slices.Equal(want, got) {
		t.Errorf("argv\n got %q\nwant %q", got, want)
	}
}

// Java: ExecArgvTest.theRelayedExecIsTheRunnersElementForElement
func TestExecTheRelayedExecIsTheRunnersElementForElement(t *testing.T) {
	execEqual(t, []string{"docker", "exec", execLease, "sh", "-c", "env; exit 3"},
		execRender(t, "docker", execLease, []string{"sh", "-c", "env; exit 3"}))
	execEqual(t, []string{"/usr/bin/docker", "exec", "Legacy_Name.1", "cat", "/etc/hostname"},
		execRender(t, "/usr/bin/docker", "Legacy_Name.1", []string{"cat", "/etc/hostname"}))
	execEqual(t, []string{"docker", "exec", execLease, "ls", "-la", "--color=never"},
		execRender(t, "docker", execLease, []string{"ls", "-la", "--color=never"}))
}

// Java: ExecArgvTest.itIsAPlainExecNeverATerminal
func TestExecItIsAPlainExecNeverATerminal(t *testing.T) {
	argv := execRender(t, "docker", execLease, []string{"true"})
	for _, flag := range []string{"-i", "-t", "-it"} {
		if slices.Contains(argv, flag) {
			t.Errorf("%q carries %s", argv, flag)
		}
	}
	if argv[1] != "exec" || argv[2] != execLease {
		t.Errorf("argv %q", argv)
	}
}

// Java: ExecArgvTest.anEmptyCommandIsRefused (null and empty are one case in Go)
func TestExecAnEmptyCommandIsRefused(t *testing.T) {
	execRefused(t, "Invalid exec: no command", execLease, []string{})
	execRefused(t, "Invalid exec: no command", execLease, nil)
}

// Java: ExecArgvTest.theProgramCannotPassAsAnExecOption
func TestExecTheProgramCannotPassAsAnExecOption(t *testing.T) {
	execRefused(t, "Invalid exec command", execLease, []string{"-u", "root"})
	execRefused(t, "Invalid exec command", execLease, []string{"--privileged"})
	execRefused(t, "Invalid exec command", execLease, []string{"", "x"})
}

// Java: ExecArgvTest.noElementCarriesANulAndTheProgramNoControlCharacter
// (Java's null element has no Go counterpart; a NUL covers the argument belt.)
func TestExecNoElementCarriesANulAndTheProgramNoControlCharacter(t *testing.T) {
	execRefused(t, "Invalid exec argument", execLease, []string{"a\x00"})
	execRefused(t, "Invalid exec command", execLease, []string{"s\th"})
	execRefused(t, "Invalid exec argument", execLease, []string{"sh", "x\x00y"})
}

// Java: ExecArgvTest.aMultiLineScriptPassesVerbatim
func TestExecAMultiLineScriptPassesVerbatim(t *testing.T) {
	execEqual(t, []string{"docker", "exec", execLease, "sh", "-c", "set -e\n\tls /\n"},
		execRender(t, "docker", execLease, []string{"sh", "-c", "set -e\n\tls /\n"}))
}

// Java: ExecArgvTest.theReferenceIsBelted (Java's null reference is "" here)
func TestExecTheReferenceIsBelted(t *testing.T) {
	execRefused(t, "Invalid container reference", "--privileged", []string{"sh"})
	execRefused(t, "Invalid container reference", "a/b", []string{"sh"})
	execRefused(t, "Invalid container reference", "", []string{"sh"})
}
