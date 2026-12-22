package docker

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Stream: every line to the callback as it is read, stdin fed on its own
// goroutine, the deadline, exit 127 for a binary that cannot start, and the
// cancel's kill-and-reap. Real processes, no docker.
// Java: ContainerProcessStreamTest.

const streamDeadline = 30 * time.Second

func strPtr(s string) *string { return &s }

// Java: ContainerProcessStreamTest.everyLineOfTheMergedOutputArrivesInOrderAndNothingIsKept
func TestStreamEveryLineOfTheMergedOutputArrivesInOrderAndNothingIsKept(t *testing.T) {
	var got lineSink
	result := Stream(context.Background(), "",
		[]string{"bash", "-c", "echo one; echo two >&2; sleep 0.1; echo three; exit 4"}, nil, nil, streamDeadline, got.add)
	if result.ExitCode != 4 || result.Output != "" || result.TimedOut || result.Truncated {
		t.Fatalf("%+v", result)
	}
	if !slices.Equal(got.get(), []string{"one", "two", "three"}) {
		t.Fatalf("%q", got.get())
	}
}

// Java: ContainerProcessStreamTest.linesArriveRawAndNotTrimmed
func TestStreamLinesArriveRawAndNotTrimmed(t *testing.T) {
	var got lineSink
	Stream(context.Background(), "", []string{"printf", `  padded  \n\033[1mbold\033[0m\n`}, nil, nil, streamDeadline, got.add)
	if !slices.Equal(got.get(), []string{"  padded  ", "\033[1mbold\033[0m"}) {
		t.Fatalf("%q", got.get())
	}
}

// Not in Java: the terminators BufferedReader.readLine knows, \r\n read as one.
func TestStreamSplitsLinesAsReadLineDoes(t *testing.T) {
	var got lineSink
	Stream(context.Background(), "", []string{"printf", `a\r\nb\rc\n\nd`}, nil, nil, streamDeadline, got.add)
	if !slices.Equal(got.get(), []string{"a", "b", "c", "", "d"}) {
		t.Fatalf("%q", got.get())
	}
}

// Java: ContainerProcessStreamTest.everyLineHasBeenDeliveredWhenTheCallReturns
func TestStreamEveryLineHasBeenDeliveredWhenTheCallReturns(t *testing.T) {
	var got lineSink
	result := Stream(context.Background(), "", []string{"seq", "1", "20000"}, nil, nil, streamDeadline, got.add)
	all := got.get()
	if result.ExitCode != 0 || len(all) != 20000 || all[len(all)-1] != "20000" {
		t.Fatalf("%+v, %d lines", result, len(all))
	}
}

// Java: ContainerProcessStreamTest.stdinTextReachesTheChildAndIsClosedAfter
func TestStreamStdinTextReachesTheChildAndIsClosedAfter(t *testing.T) {
	var got lineSink
	result := Stream(context.Background(), "", []string{"cat"}, nil, strPtr("{\"auths\":{}}\nsecond line\n"), streamDeadline, got.add)
	if result.ExitCode != 0 || !slices.Equal(got.get(), []string{`{"auths":{}}`, "second line"}) {
		t.Fatalf("%+v %q", result, got.get())
	}
}

// Java: ContainerProcessStreamTest.stdinLargerThanThePipeBufferDoesNotDeadlock
func TestStreamStdinLargerThanThePipeBufferDoesNotDeadlock(t *testing.T) {
	// 1 MiB in lines, since one line is capped at procMaxLine.
	line := strings.Repeat("x", 1023)
	big := strings.Repeat(line+"\n", 1024)
	var got lineSink
	result := Stream(context.Background(), "", []string{"cat"}, nil, &big, streamDeadline, got.add)
	if result.ExitCode != 0 || strings.Join(got.get(), "\n")+"\n" != big {
		t.Fatalf("%+v", result)
	}
}

// Java: ContainerProcessStreamTest.noStdinIsAnImmediateEndOfInput
func TestStreamNoStdinIsAnImmediateEndOfInput(t *testing.T) {
	result := Stream(context.Background(), "", []string{"cat"}, nil, nil, 10*time.Second, nil)
	if result.ExitCode != 0 || result.TimedOut {
		t.Fatalf("%+v", result)
	}
}

// Java: ContainerProcessStreamTest.theEnvironmentIsAddedAndTheDirectoryIsTheChildsOwn
func TestStreamTheEnvironmentIsAddedAndTheDirectoryIsTheChildsOwn(t *testing.T) {
	tmp := t.TempDir()
	real, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatal(err)
	}
	var got lineSink
	Stream(context.Background(), tmp, []string{"bash", "-c", `echo "$QITS_TOKEN_NAME ${PATH:+path} $(pwd -P)"`},
		map[string]string{"QITS_TOKEN_NAME": "set"}, nil, streamDeadline, got.add)
	if !slices.Equal(got.get(), []string{"set path " + real}) {
		t.Fatalf("%q", got.get())
	}
}

// Java: ContainerProcessStreamTest.theDeadlineKillsTheChildAndSaysSo
func TestStreamTheDeadlineKillsTheChildAndSaysSo(t *testing.T) {
	var got lineSink
	started := time.Now()
	result := Stream(context.Background(), "", []string{"bash", "-c", "echo SAID-FIRST; exec sleep 30"}, nil, nil, 500*time.Millisecond, got.add)
	if !result.TimedOut || result.ExitCode != -1 {
		t.Fatalf("%+v", result)
	}
	if !slices.Equal(got.get(), []string{"SAID-FIRST"}) {
		t.Fatalf("what was said before the deadline is kept: %q", got.get())
	}
	if time.Since(started) >= 10*time.Second {
		t.Fatal("the deadline is a deadline")
	}
}

// Java: ContainerProcessStreamTest.aBinaryThatCannotStartIsExit127WithItsReasonAsALine
func TestStreamABinaryThatCannotStartIsExit127WithItsReasonAsALine(t *testing.T) {
	var got lineSink
	result := Stream(context.Background(), "", []string{"/no/such/qits-binary", "x"}, nil, nil, streamDeadline, got.add)
	all := got.get()
	if result.ExitCode != 127 || result.TimedOut || len(all) != 1 {
		t.Fatalf("%+v %q", result, all)
	}
	if !strings.HasPrefix(all[0], "cannot start /no/such/qits-binary: ") || result.Output != all[0] {
		t.Fatalf("%q / %q", all[0], result.Output)
	}
}

// Java: ContainerProcessStreamTest.aDeadlineIsMandatory
func TestStreamADeadlineIsMandatory(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	Stream(context.Background(), "", []string{"true"}, nil, nil, 0, nil)
}

// Java: ContainerProcessStreamTest.interruptedMidCallForceKillsAndReapsTheChild
func TestStreamInterruptedMidCallForceKillsAndReapsTheChild(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "marker")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(500*time.Millisecond, cancel)
	result := returnsPromptly(t, func() Result {
		return Stream(ctx, "", []string{"bash", "-c", "sleep 3; touch " + marker}, nil, nil, streamDeadline, nil)
	})
	if result.Output != "interrupted" {
		t.Fatalf("%q", result.Output)
	}
	assertProcInterrupted(t, result.ExitCode, result.Output, result.TimedOut, ctx, marker)
}

// Java: ContainerProcessStreamTest.alreadyInterruptedBeforeTheCallForceKillsAndReapsTheChild
func TestStreamAlreadyInterruptedBeforeTheCallForceKillsAndReapsTheChild(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "marker-already")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := returnsPromptly(t, func() Result {
		return Stream(ctx, "", []string{"bash", "-c", "sleep 3; touch " + marker}, nil, nil, streamDeadline, nil)
	})
	if result.Output != "interrupted" {
		t.Fatalf("%q", result.Output)
	}
	assertProcInterrupted(t, result.ExitCode, result.Output, result.TimedOut, ctx, marker)
}
