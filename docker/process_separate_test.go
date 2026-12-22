package docker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// RunSeparate: stdout is a document read whole from its head, stderr a bounded
// diagnosis tail, and the two never meet.
// Java: ContainerProcessSeparateStreamsTest.

// jsonArray is a JSON array of entries objects, the shape docker inspect answers.
func jsonArray(entries int) string {
	var out strings.Builder
	out.WriteString("[")
	for i := range entries {
		if i > 0 {
			out.WriteString(",")
		}
		fmt.Fprintf(&out, `{"Id":"%064d","Name":"/c-%d"}`, i, i)
	}
	out.WriteString("]\n")
	return out.String()
}

// Java: ContainerProcessSeparateStreamsTest.aWholeDocumentArrivesOnStdoutWithNoStderrInIt
func TestSeparateAWholeDocumentArrivesOnStdoutWithNoStderrInIt(t *testing.T) {
	document := jsonArray(200)
	if len(document) <= 8*1024 {
		t.Fatal("8 KiB+ of JSON")
	}
	file := filepath.Join(t.TempDir(), "doc.json")
	if err := os.WriteFile(file, []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
	// stderr is written before, between and after stdout's chunks, so a merge anywhere shows.
	result := RunSeparate(context.Background(), []string{"bash", "-c",
		"echo noise-before >&2; head -c 4096 " + file + "; echo noise-between >&2; tail -c +4097 " + file + "; echo noise-after >&2; exit 0"},
		nil, nil, 30*time.Second, StdoutCap)
	if result.ExitCode != 0 || result.Stdout != document || result.StdoutTruncated || result.TimedOut {
		t.Fatalf("%+v", result)
	}
	if !strings.Contains(result.StderrTail, "noise-before") || !strings.Contains(result.StderrTail, "noise-after") {
		t.Fatalf("%q", result.StderrTail)
	}
	if strings.Contains(result.StderrTail, `"Id"`) {
		t.Fatal("no stdout on stderr")
	}
}

// Java: ContainerProcessSeparateStreamsTest.stdoutOverTheCapIsMarkedTruncatedAndKeepsItsHead
func TestSeparateStdoutOverTheCapIsMarkedTruncatedAndKeepsItsHead(t *testing.T) {
	result := RunSeparate(context.Background(),
		[]string{"bash", "-c", "echo HEAD-FIRST; for i in $(seq 1 20000); do echo line-$i; done"},
		nil, nil, 60*time.Second, 64)
	if result.ExitCode != 0 {
		t.Fatalf("the child was drained to its end, never blocked: %+v", result)
	}
	if !result.StdoutTruncated || len(result.Stdout) != 64 || !strings.HasPrefix(result.Stdout, "HEAD-FIRST\n") {
		t.Fatalf("%+v", result)
	}
}

// Java: ContainerProcessSeparateStreamsTest.aLargeStderrDoesNotDeadlockAndKeepsItsBoundedTail
func TestSeparateALargeStderrDoesNotDeadlockAndKeepsItsBoundedTail(t *testing.T) {
	result := RunSeparate(context.Background(),
		[]string{"bash", "-c", "for i in $(seq 1 50000); do echo err-$i >&2; done; echo THE-END >&2; echo out"},
		nil, nil, 60*time.Second, StdoutCap)
	if result.TimedOut || result.ExitCode != 0 || result.Stdout != "out\n" {
		t.Fatalf("%+v", result)
	}
	if utf8.RuneCountInString(result.StderrTail) > StderrTailChars || !strings.Contains(result.StderrTail, "THE-END") {
		t.Fatal("the tail is where the diagnosis is")
	}
}

// Java: ContainerProcessSeparateStreamsTest.theEnvironmentIsAddedToTheChilds
func TestSeparateTheEnvironmentIsAddedToTheChilds(t *testing.T) {
	result := RunSeparate(context.Background(), []string{"bash", "-c", `echo "$QITS_TOKEN_NAME"`},
		map[string]string{"QITS_TOKEN_NAME": "set"}, nil, 10*time.Second, StdoutCap)
	if result.ExitCode != 0 || result.Stdout != "set\n" {
		t.Fatalf("%+v", result)
	}
}

// Java: ContainerProcessSeparateStreamsTest.stdinTextReachesTheChildAndComesBackOnStdoutAloneNotStderr
func TestSeparateStdinTextReachesTheChildAndComesBackOnStdoutAloneNotStderr(t *testing.T) {
	result := RunSeparate(context.Background(), []string{"bash", "-c", "echo err >&2; cat"},
		nil, strPtr("line-one\nline-two\n"), 10*time.Second, StdoutCap)
	if result.ExitCode != 0 || result.Stdout != "line-one\nline-two\n" || !strings.Contains(result.StderrTail, "err") {
		t.Fatalf("%+v", result)
	}
	if strings.Contains(result.StderrTail, "line-") {
		t.Fatal("stdin's echo must not land on stderr")
	}
}

// Java: ContainerProcessSeparateStreamsTest.noStdinIsAnImmediateEndOfInput
func TestSeparateNoStdinIsAnImmediateEndOfInput(t *testing.T) {
	result := RunSeparate(context.Background(), []string{"cat"}, nil, nil, 10*time.Second, StdoutCap)
	if result.ExitCode != 0 || result.Stdout != "" || result.TimedOut {
		t.Fatalf("%+v", result)
	}
}

// Java: ContainerProcessSeparateStreamsTest.theDeadlineForceKillsAndReportsTimedOut
func TestSeparateTheDeadlineForceKillsAndReportsTimedOut(t *testing.T) {
	started := time.Now()
	result := RunSeparate(context.Background(), []string{"bash", "-c", "echo SAID-THIS-FIRST; echo err >&2; exec sleep 30"},
		nil, nil, 500*time.Millisecond, StdoutCap)
	if !result.TimedOut || result.ExitCode != -1 || !strings.Contains(result.Stdout, "SAID-THIS-FIRST") {
		t.Fatalf("%+v", result)
	}
	if time.Since(started) >= 20*time.Second {
		t.Fatal("it was killed")
	}
}

// Java: ContainerProcessSeparateStreamsTest.theDeadlineIsMandatory
func TestSeparateTheDeadlineIsMandatory(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	RunSeparate(context.Background(), []string{"true"}, nil, nil, 0, StdoutCap)
}

// Java: ContainerProcessSeparateStreamsTest.aBinaryThatIsNotThereIsAnExitOf127WithTheReasonOnStderr
func TestSeparateABinaryThatIsNotThereIsAnExitOf127WithTheReasonOnStderr(t *testing.T) {
	result := RunSeparate(context.Background(), []string{"/no/such/docker"}, nil, nil, 5*time.Second, StdoutCap)
	if result.ExitCode != 127 || result.Stdout != "" || !strings.Contains(result.StderrTail, "cannot start") {
		t.Fatalf("%+v", result)
	}
}

// Java: ContainerProcessSeparateStreamsTest.interruptedMidCallForceKillsTheChildAndStillReportsInterrupted
func TestSeparateInterruptedMidCallForceKillsTheChildAndStillReportsInterrupted(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "marker")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(500*time.Millisecond, cancel)
	result := returnsPromptly(t, func() Separated {
		return RunSeparate(ctx, []string{"bash", "-c", "sleep 3; touch " + marker}, nil, nil, 30*time.Second, StdoutCap)
	})
	assertProcInterrupted(t, result.ExitCode, result.StderrTail, result.TimedOut, ctx, marker)
}

// Java: ContainerProcessSeparateStreamsTest.alreadyInterruptedBeforeTheCallForceKillsTheChildAndReportsInterrupted
func TestSeparateAlreadyInterruptedBeforeTheCallForceKillsTheChildAndReportsInterrupted(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "marker-already")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := returnsPromptly(t, func() Separated {
		return RunSeparate(ctx, []string{"bash", "-c", "sleep 3; touch " + marker}, nil, nil, 30*time.Second, StdoutCap)
	})
	assertProcInterrupted(t, result.ExitCode, result.StderrTail, result.TimedOut, ctx, marker)
}
