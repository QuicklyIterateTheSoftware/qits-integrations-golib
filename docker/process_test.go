package docker

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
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
	tree := newProcTree(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := returnsPromptly(t, func() Result {
		cameUp := tree.cancelWhenUp(cancel)
		result := Run(ctx, "", tree.argv, nil, 30*time.Second, 1024)
		cameUp(t)
		return result
	})
	assertProcInterrupted(t, result.ExitCode, result.Output, result.TimedOut, ctx, tree)
}

// Java: ContainerProcessTest.alreadyInterruptedBeforeTheCallForceKillsTheChildAndReportsInterrupted
func TestRunAlreadyInterruptedBeforeTheCallForceKillsTheChildAndReportsInterrupted(t *testing.T) {
	t.Parallel()
	tree := newProcTree(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := returnsPromptly(t, func() Result {
		return Run(ctx, "", tree.argv, nil, 30*time.Second, 1024)
	})
	assertProcInterrupted(t, result.ExitCode, result.Output, result.TimedOut, ctx, tree)
}

// returnsPromptly runs call and fails unless it returns well before the child's sleep 30 would end.
func returnsPromptly[T any](t *testing.T, call func() T) T {
	t.Helper()
	started := time.Now()
	out := call()
	if elapsed := time.Since(started); elapsed > 2500*time.Millisecond {
		t.Fatalf("the interrupted call must return promptly, not after sleep 30: took %s", elapsed)
	}
	return out
}

// procTree is a child with a child of its own, both holding the write end of a
// fifo: the read end reports EOF exactly when the last of them is gone.
type procTree struct {
	argv []string
	r    *os.File
}

func newProcTree(t *testing.T) procTree {
	t.Helper()
	fifo := filepath.Join(t.TempDir(), "alive")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	// Non-blocking, so that the open does not wait for a writer.
	r, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return procTree{argv: []string{"bash", "-c", `exec 3>"$0"; sleep 30 & echo up >&3; wait`, fifo}, r: r}
}

// cancelWhenUp calls cancel once the child says it is up. The caller runs the
// returned func after the call: it ends the reader and fails a child that never
// came up.
func (p procTree) cancelWhenUp(cancel context.CancelFunc) func(*testing.T) {
	returned := make(chan struct{})
	done := make(chan struct{})
	up := false
	go func() {
		defer close(done)
		said := make([]byte, len("up\n"))
		for {
			_, err := io.ReadFull(p.r, said)
			if err == nil {
				up = string(said) == "up\n"
				cancel()
				return
			}
			// EOF: the child has not opened the fifo yet.
			if err != io.EOF {
				return
			}
			select {
			case <-returned:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	return func(t *testing.T) {
		t.Helper()
		close(returned)
		// Ends a read that is still waiting.
		if err := p.r.SetReadDeadline(time.Now()); err != nil {
			t.Fatal(err)
		}
		<-done
		if !up {
			t.Fatal("the child never came up")
		}
	}
}

// assertProcInterrupted holds what both interruption tests of every entry point
// share: -1, "interrupted", not a timeout, and no surviving process. Java also
// asserts the thread's interrupt flag is set again after the return; the Go
// equivalent is the caller's ctx, which stays cancelled.
func assertProcInterrupted(t *testing.T, exitCode int, output string, timedOut bool, ctx context.Context, tree procTree) {
	t.Helper()
	if exitCode != -1 || !strings.Contains(output, "interrupted") || timedOut {
		t.Fatalf("exit %d, output %q, timedOut %v", exitCode, output, timedOut)
	}
	if ctx.Err() == nil {
		t.Fatal("the caller's cancel must still be visible after return")
	}
	// The 10 s only bounds a failure; it must stay below the sleep 30, or a
	// survivor would exit by itself and pass.
	if err := tree.r.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, tree.r); err != nil {
		t.Fatalf("a process of the killed child is still alive: %v", err)
	}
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
