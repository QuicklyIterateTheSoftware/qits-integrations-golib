package docker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// The bounded-output and timeout behaviour of the merged entry, Run.
// Java: ContainerProcessTest.

// Java: ContainerProcessTest.capturesOutputAndExitCode
func TestRunCapturesOutputAndExitCode(t *testing.T) {
	result := Run(context.Background(), "", []string{"bash", "-c", "echo hello; exit 3"}, nil, 30*time.Second, 1024)
	if result.ExitCode != 3 || !strings.Contains(result.Output, "hello") || result.Truncated || result.TimedOut {
		t.Fatalf("%+v", result)
	}
}

// Java: ContainerProcessTest.stderrIsMergedIntoTheOneCapture
func TestRunStderrIsMergedIntoTheOneCapture(t *testing.T) {
	// The docker CLI says why it refused on stderr and what it did on stdout.
	result := Run(context.Background(), "", []string{"bash", "-c", "echo out; echo err >&2; exit 1"}, nil, 30*time.Second, 1024)
	if result.ExitCode != 1 || !strings.Contains(result.Output, "out") || !strings.Contains(result.Output, "err") {
		t.Fatalf("%+v", result)
	}
}

// Java: ContainerProcessTest.anEnvironmentIsADDEDToThisProcessOwnAndNeverAReplacementForIt
func TestRunAnEnvironmentIsAddedToThisProcessOwnAndNeverAReplacementForIt(t *testing.T) {
	// PATH has to survive: DOCKER_CONFIG is set by the deployment and is not ours to drop.
	result := Run(context.Background(), "",
		[]string{"bash", "-c", `echo "cfg=$BUILDX_CONFIG path=${PATH:+set}"`},
		map[string]string{"BUILDX_CONFIG": "/tmp/qits-buildx"}, 30*time.Second, 1024)
	if result.ExitCode != 0 || !strings.Contains(result.Output, "cfg=/tmp/qits-buildx") || !strings.Contains(result.Output, "path=set") {
		t.Fatalf("%+v", result)
	}
}

// Java: ContainerProcessTest.outputIsBoundedWhileReadingAndKeepsTheTail
func TestRunOutputIsBoundedWhileReadingAndKeepsTheTail(t *testing.T) {
	const max = 2048
	result := Run(context.Background(), "",
		[]string{"bash", "-c", "for i in $(seq 1 20000); do echo padding-line-$i; done; echo THE-END"},
		nil, 60*time.Second, max)
	if result.ExitCode != 0 {
		t.Fatalf("%+v", result)
	}
	if !result.Truncated {
		t.Fatal("large output must report truncation")
	}
	if n := utf8.RuneCountInString(result.Output); n > max {
		t.Fatalf("buffer kept %d chars", n)
	}
	if !strings.Contains(result.Output, "THE-END") {
		t.Fatal("the tail is what matters for a failure")
	}
}

// Java: ContainerProcessTest.timeoutKillsTheProcessAndReportsIt
func TestRunTimeoutKillsTheProcessAndReportsIt(t *testing.T) {
	result := Run(context.Background(), "", []string{"bash", "-c", "sleep 30"}, nil, 300*time.Millisecond, 1024)
	if !result.TimedOut || result.ExitCode != -1 {
		t.Fatalf("%+v", result)
	}
}

// Java: ContainerProcessTest.aTimedOutCallStillReturnsWhatItHadRead
func TestRunATimedOutCallStillReturnsWhatItHadRead(t *testing.T) {
	result := Run(context.Background(), "", []string{"bash", "-c", "echo SAID-THIS-FIRST; sleep 30"}, nil, 500*time.Millisecond, 1024)
	if !result.TimedOut || !strings.Contains(result.Output, "SAID-THIS-FIRST") {
		t.Fatalf("%+v", result)
	}
}

// Not in Java (its catch-all answers -1 with the exception's message): a
// binary that cannot start.
func TestRunABinaryThatCannotStartIsExitMinusOneWithItsReason(t *testing.T) {
	result := Run(context.Background(), "", []string{"/no/such/qits-binary"}, nil, 5*time.Second, 1024)
	if result.ExitCode != -1 || result.TimedOut || result.Output == "" {
		t.Fatalf("%+v", result)
	}
}

// Java: ContainerProcessTest.interruptedMidCallForceKillsTheChildAndStillReportsInterrupted
func TestRunInterruptedMidCallForceKillsTheChildAndStillReportsInterrupted(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "marker")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(500*time.Millisecond, cancel)
	result := returnsPromptly(t, func() Result {
		return Run(ctx, "", []string{"bash", "-c", "sleep 3; touch " + marker}, nil, 30*time.Second, 1024)
	})
	assertProcInterrupted(t, result.ExitCode, result.Output, result.TimedOut, ctx, marker)
}

// Java: ContainerProcessTest.alreadyInterruptedBeforeTheCallForceKillsTheChildAndReportsInterrupted
func TestRunAlreadyInterruptedBeforeTheCallForceKillsTheChildAndReportsInterrupted(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "marker-already")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := returnsPromptly(t, func() Result {
		return Run(ctx, "", []string{"bash", "-c", "sleep 3; touch " + marker}, nil, 30*time.Second, 1024)
	})
	assertProcInterrupted(t, result.ExitCode, result.Output, result.TimedOut, ctx, marker)
}

// returnsPromptly runs call and fails unless it returns well before the child's sleep 3 would end.
func returnsPromptly[T any](t *testing.T, call func() T) T {
	t.Helper()
	started := time.Now()
	out := call()
	if elapsed := time.Since(started); elapsed > 2500*time.Millisecond {
		t.Fatalf("the interrupted call must return returnsPromptly, not after sleep 3: took %s", elapsed)
	}
	return out
}

// assertProcInterrupted holds what both interruption tests of every entry point
// share: -1, "interrupted", not a timeout, and no surviving child. Java also
// asserts the thread's interrupt flag is set again after the return; the Go
// equivalent is the caller's ctx, which stays cancelled.
func assertProcInterrupted(t *testing.T, exitCode int, output string, timedOut bool, ctx context.Context, marker string) {
	t.Helper()
	if exitCode != -1 || !strings.Contains(output, "interrupted") || timedOut {
		t.Fatalf("exit %d, output %q, timedOut %v", exitCode, output, timedOut)
	}
	if ctx.Err() == nil {
		t.Fatal("the caller's cancel must still be visible after return")
	}
	if procChildSurvives(marker) {
		t.Fatal("the sleep/touch child carrying the marker must not survive")
	}
	// The child was killed well before its sleep 3 would have let it touch the marker.
	time.Sleep(4 * time.Second)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a killed child must never have created the marker")
	}
}

// procChildSurvives reports whether any process's command line names marker.
func procChildSurvives(marker string) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, e := range entries {
		cmdline, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil {
			continue
		}
		if strings.Contains(string(cmdline), marker) {
			return true
		}
	}
	return false
}

// Not in Java: the tail's own arithmetic, in runes, on rune boundaries.
func TestTailKeepsTheLastRunesWithoutSplittingOne(t *testing.T) {
	tl := newProcTail(3)
	tl.append([]byte("abcdé"))
	tl.append([]byte("fgh€"))
	text, truncated := tl.text()
	if text != "gh€" || !truncated {
		t.Fatalf("%q %v", text, truncated)
	}
	whole := newProcTail(10)
	whole.append([]byte("short"))
	if text, truncated := whole.text(); text != "short" || truncated {
		t.Fatalf("%q %v", text, truncated)
	}
}

// Not in Java: a deadline of zero is a programming error, as Java's null is.
func TestRunADeadlineIsMandatory(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	Run(context.Background(), "", []string{"true"}, nil, 0, 1024)
}

// lines is a goroutine-safe collector for Stream's callback.
type lineSink struct {
	mu  sync.Mutex
	all []string
}

func (l *lineSink) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = append(l.all, s)
}

func (l *lineSink) get() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.all...)
}
