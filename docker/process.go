package docker

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// The process shell-out every docker call goes through: Run (merged output,
// bounded tail), RunSeparate (stdout from its head, stderr's tail) and Stream
// (every line to a callback, nothing kept).
//
// Every entry point takes a deadline and a bound. That is the whole design: a
// docker call with no deadline is a worker held forever by a daemon that
// stopped answering, and a capture with no bound is a heap whose size the
// caller chose. Container output is attacker-influenced, so a convenience
// overload without either would be the regression. Stream honours the bound
// by keeping nothing: what is held is the callback's to bound.
//
// Nothing here is a shell. An argv is assembled element by element by the
// builders in this package and handed to os/exec, which never re-splits.
//
// On the deadline the child's process group is SIGKILLed and reaped, and what
// was read so far is returned with TimedOut. A cancelled ctx is the Java
// interrupt: the child is killed and reaped (at most 5 s) and the call answers
// exit -1, "interrupted". The child runs in a process group of its own so a
// kill reaches what a wrapper spawned; the Java destroyForcibly only killed
// the direct child.
//
// Java: ContainerProcess (qits-containers-javalib).

// Result is one Run or Stream: the exit code (-1 when the deadline killed it
// or ctx was cancelled), the bounded combined output, whether the deadline
// expired, and whether output was dropped from the front.
//
// Java: ContainerProcess.Result.
type Result struct {
	ExitCode  int
	Output    string
	TimedOut  bool
	Truncated bool
}

// Separated is one RunSeparate: the exit code (-1 on the deadline or a
// cancel, 127 when it could not start), stdout from its head and whole up to
// the cap, stderr's bounded tail, whether stdout went past the cap, and
// whether the deadline expired.
//
// Java: ContainerProcess.Separated.
type Separated struct {
	ExitCode        int
	Stdout          string
	StderrTail      string
	StdoutTruncated bool
	TimedOut        bool
}

const (
	// StdoutCap is the default stdout cap for RunSeparate: 1 MiB, past any
	// document docker answers. Java: ContainerProcess.STDOUT_CAP.
	StdoutCap = 1024 * 1024
	// StderrTailChars is how much of stderr's tail RunSeparate keeps: a
	// diagnosis is a line, not a document. Java: ContainerProcess.STDERR_TAIL_CHARS.
	StderrTailChars = 8192

	// procTrimFactor: the rolling tail trims back to maxChars once it grows past
	// this multiple of it.
	procTrimFactor = 2
	// procReaderGrace is how long a finished call waits for its readers: a
	// descendant holding the pipe open must not hold the call.
	procReaderGrace = 5 * time.Second
	// procReapGrace bounds the wait for a killed child after a cancel.
	procReapGrace = 5 * time.Second
)

const procInterrupted = "interrupted"

// Run runs argv and keeps the trailing maxChars of its merged stdout and
// stderr. The docker CLI says why it refused on stderr and what it did on
// stdout, and a failure's tail is where the diagnosis is.
//
// cwd "" is this process's own; env is ADDED to this process's environment,
// never a replacement for it (DOCKER_CONFIG and PATH must survive). A child
// that cannot be started answers exit -1 with the reason as Output.
//
// Java: ContainerProcess.run.
func Run(ctx context.Context, cwd string, argv []string, env map[string]string, timeout time.Duration, maxChars int) Result {
	procRequireDeadline(timeout)
	ctx = procContext(ctx)
	r, w, err := os.Pipe()
	if err != nil {
		return Result{ExitCode: -1, Output: err.Error()}
	}
	cmd, done, err := procStart(cwd, argv, env, nil, w, w)
	w.Close()
	if err != nil {
		r.Close()
		return Result{ExitCode: -1, Output: err.Error()}
	}
	t := newProcTail(maxChars)
	read := procDrain(r, t.append)
	switch procAwait(ctx, cmd, done, timeout) {
	case procCancelled:
		return Result{ExitCode: -1, Output: procInterrupted}
	case procExpired:
		procJoin(read)
		text, truncated := t.text()
		return Result{ExitCode: -1, Output: text, TimedOut: true, Truncated: truncated}
	}
	procJoin(read)
	text, truncated := t.text()
	return Result{ExitCode: procExitCode(cmd), Output: text, Truncated: truncated}
}

// Stream runs argv and hands every line of its merged output to line as it is
// read; it keeps nothing, so Output never carries the command's output and
// Truncated is always false.
//
// Lines are split as Java's BufferedReader.readLine splits them (\n, \r or
// \r\n), decoded as UTF-8 and handed over raw: no trimming, no ANSI cleaning,
// no masking, which are the caller's. A line longer than 64 KiB is cut there,
// marked " [line cut at 64 KiB]", and the rest of it dropped (Java had no cap).
// They arrive on one goroutine, in order,
// and all have been delivered when Stream returns, unless a descendant keeps
// the pipe open past 5 s after the child exited (the rest then arrive late). A
// read failure is delivered as "output stream ended: <reason>".
//
// stdin nil closes the child's stdin at once, so a child waiting on input sees
// EOF; otherwise the text is written on its own goroutine, then closed. A
// binary that cannot start answers exit 127 and "cannot start <argv0>:
// <reason>", both as a line and as Output. line nil discards the lines.
//
// Java: ContainerProcess.stream.
func Stream(ctx context.Context, cwd string, argv []string, env map[string]string, stdin *string, timeout time.Duration, line func(string)) Result {
	procRequireDeadline(timeout)
	ctx = procContext(ctx)
	sink := line
	if sink == nil {
		sink = func(string) {}
	}
	r, w, err := os.Pipe()
	if err != nil {
		message := procCannotStart(argv, err)
		sink(message)
		return Result{ExitCode: 127, Output: message}
	}
	cmd, done, err := procStart(cwd, argv, env, stdin, w, w)
	w.Close()
	if err != nil {
		r.Close()
		message := procCannotStart(argv, err)
		sink(message)
		return Result{ExitCode: 127, Output: message}
	}
	read := make(chan struct{})
	go func() {
		defer close(read)
		defer r.Close()
		procReadLines(r, sink)
	}()
	switch procAwait(ctx, cmd, done, timeout) {
	case procCancelled:
		return Result{ExitCode: -1, Output: procInterrupted}
	case procExpired:
		// A join, not a race: the last lines are the ones a failure is diagnosed by.
		procJoin(read)
		return Result{ExitCode: -1, TimedOut: true}
	}
	procJoin(read)
	return Result{ExitCode: procExitCode(cmd)}
}

// RunSeparate runs argv with stdout and stderr kept apart, for a caller that
// reads a whole document off stdout: docker inspect with no --format answers a
// JSON array, and a merged warning line or a tail of it is invalid JSON.
// stdout is kept from its head, whole up to stdoutCapBytes and marked
// StdoutTruncated past it rather than cut silently; stderr keeps a bounded
// tail of StderrTailChars. Both pipes are drained to their end whatever is
// kept, so a child never blocks on a full pipe.
//
// env and stdin as Stream. A binary that cannot start answers exit 127 with
// "cannot start <argv0>: <reason>" as StderrTail.
//
// Java: ContainerProcess.runSeparate (both overloads; pass nil env and stdin
// for the short one).
func RunSeparate(ctx context.Context, argv []string, env map[string]string, stdin *string, deadline time.Duration, stdoutCapBytes int) Separated {
	procRequireDeadline(deadline)
	ctx = procContext(ctx)
	outR, outW, err := os.Pipe()
	if err != nil {
		return Separated{ExitCode: 127, StderrTail: procCannotStart(argv, err)}
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		outR.Close()
		outW.Close()
		return Separated{ExitCode: 127, StderrTail: procCannotStart(argv, err)}
	}
	cmd, done, err := procStart("", argv, env, stdin, outW, errW)
	outW.Close()
	errW.Close()
	if err != nil {
		outR.Close()
		errR.Close()
		return Separated{ExitCode: 127, StderrTail: procCannotStart(argv, err)}
	}
	h := newProcHead(stdoutCapBytes)
	t := newProcTail(StderrTailChars)
	outRead := procDrain(outR, h.append)
	errRead := procDrain(errR, t.append)
	outcome := procAwait(ctx, cmd, done, deadline)
	if outcome == procCancelled {
		return Separated{ExitCode: -1, StderrTail: procInterrupted}
	}
	procJoin(outRead)
	procJoin(errRead)
	stdout, stdoutTruncated := h.text()
	stderr, _ := t.text()
	if outcome == procExpired {
		return Separated{ExitCode: -1, Stdout: stdout, StderrTail: stderr, StdoutTruncated: stdoutTruncated, TimedOut: true}
	}
	return Separated{ExitCode: procExitCode(cmd), Stdout: stdout, StderrTail: stderr, StdoutTruncated: stdoutTruncated}
}

func procRequireDeadline(d time.Duration) {
	if d <= 0 {
		panic("A deadline is mandatory")
	}
}

func procContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func procCannotStart(argv []string, err error) string {
	first := ""
	if len(argv) > 0 {
		first = argv[0]
	}
	return "cannot start " + first + ": " + err.Error()
}

// start spawns argv with stdout and stderr on the given files (closed by the
// caller after start) and returns a channel closed once the child is reaped.
func procStart(cwd string, argv []string, env map[string]string, stdin *string, stdout, stderr *os.File) (*exec.Cmd, <-chan struct{}, error) {
	if len(argv) == 0 {
		return nil, nil, errors.New("no command")
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = cwd
	cmd.Env = procEnvironment(env)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	procOwnGroup(cmd)
	var stdinW *os.File
	if stdin != nil {
		r, w, err := os.Pipe()
		if err != nil {
			return nil, nil, err
		}
		cmd.Stdin = r
		stdinW = w
		defer r.Close()
	}
	// stdin nil: os/exec opens the null device, an immediate end of input.
	if err := cmd.Start(); err != nil {
		if stdinW != nil {
			stdinW.Close()
		}
		return nil, nil, err
	}
	if stdinW != nil {
		// On its own goroutine: a text larger than the pipe buffer, written by
		// the goroutine that also waits on a child already printing, would
		// deadlock against it. A child that stops reading early gets EPIPE here,
		// which is its own business.
		text := *stdin
		go func() {
			defer stdinW.Close()
			_, _ = io.WriteString(stdinW, text)
		}()
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	return cmd, done, nil
}

// environment is this process's environment with env added, a same-named
// variable replaced.
func procEnvironment(env map[string]string) []string {
	base := os.Environ()
	if len(env) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(env))
	for _, kv := range base {
		key, _, _ := strings.Cut(kv, "=")
		if _, replaced := env[key]; !replaced {
			out = append(out, kv)
		}
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}

type procOutcome int

const (
	procFinished procOutcome = iota
	procExpired
	procCancelled
)

// await waits for the child, its deadline or ctx. On the deadline the child is
// killed and reaped; on a cancel it is killed and reaped for at most
// procReapGrace, so a cancelled caller never leaves it running behind it.
func procAwait(ctx context.Context, cmd *exec.Cmd, done <-chan struct{}, timeout time.Duration) procOutcome {
	if ctx.Err() != nil {
		procKillAndReap(cmd, done)
		return procCancelled
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return procFinished
	case <-timer.C:
		select {
		case <-done:
			return procFinished
		default:
		}
		procKill(cmd)
		<-done
		return procExpired
	case <-ctx.Done():
		select {
		case <-done:
			return procFinished
		default:
		}
		procKillAndReap(cmd, done)
		return procCancelled
	}
}

func procKillAndReap(cmd *exec.Cmd, done <-chan struct{}) {
	procKill(cmd)
	select {
	case <-done:
	case <-time.After(procReapGrace):
	}
}

// drain reads r to its end into sink on its own goroutine, closing r after.
func procDrain(r *os.File, sink func([]byte)) <-chan struct{} {
	read := make(chan struct{})
	go func() {
		defer close(read)
		defer r.Close()
		buf := make([]byte, 8192)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				sink(buf[:n])
			}
			if err != nil {
				// The stream ends when the child does: nothing to report beyond the exit code.
				return
			}
		}
	}()
	return read
}

// procJoin waits for a reader for at most procReaderGrace.
func procJoin(read <-chan struct{}) {
	select {
	case <-read:
	case <-time.After(procReaderGrace):
	}
}

// procMaxLine caps one streamed line. Output without a line end (a build step
// drawing a progress bar, or code the runner does not control) would otherwise
// grow the process's memory without a limit. A longer line is passed on at the
// cap, marked with procLineCut, and the rest of it is dropped until the next
// line end. Java's BufferedReader had no such cap.
const procMaxLine = 64 << 10

// procLineCut marks a line procReadLines cut at procMaxLine.
const procLineCut = " [line cut at 64 KiB]"

// procReadLines splits like Java's BufferedReader.readLine: a line ends at \n,
// at \r, or at \r\n (one terminator), and a last line with no terminator
// counts. Each line goes to sink, at most procMaxLine bytes of it.
func procReadLines(r io.Reader, sink func(string)) {
	br := bufio.NewReaderSize(r, 8192)
	line := make([]byte, 0, 256)
	skipLF := false
	dropping := false
	for {
		b, err := br.ReadByte()
		if err != nil {
			if len(line) > 0 {
				sink(procDecode(line))
			}
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) {
				sink("output stream ended: " + err.Error())
			}
			return
		}
		if skipLF {
			skipLF = false
			if b == '\n' {
				continue
			}
		}
		switch b {
		case '\n', '\r':
			if !dropping {
				sink(procDecode(line))
			}
			line = line[:0]
			dropping = false
			skipLF = b == '\r'
		default:
			if dropping {
				continue
			}
			if len(line) == procMaxLine {
				sink(procDecode(procTrimPartialRune(line)) + procLineCut)
				line = line[:0]
				dropping = true
				continue
			}
			line = append(line, b)
		}
	}
}

// procTrimPartialRune drops a UTF-8 sequence the cap cut in two, so a cut line
// does not end in a replacement character that was never in the output.
func procTrimPartialRune(b []byte) []byte {
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return b[:i]
			}
			break
		}
	}
	return b
}

// decode reads bytes as UTF-8, an invalid sequence as U+FFFD, as Java decodes.
func procDecode(b []byte) string {
	return strings.ToValidUTF8(string(b), "�")
}

// head keeps the first capBytes of a byte stream and drops the rest, so the
// child never blocks on a full pipe. Decoded once at the end, so a multi-byte
// character is never split across two reads.
type procHead struct {
	mu        sync.Mutex
	bytes     []byte
	capBytes  int
	truncated bool
}

func newProcHead(capBytes int) *procHead {
	return &procHead{capBytes: max(0, capBytes)}
}

func (h *procHead) append(chunk []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	room := h.capBytes - len(h.bytes)
	if len(chunk) > room {
		h.truncated = true
	}
	if room > 0 {
		h.bytes = append(h.bytes, chunk[:min(len(chunk), room)]...)
	}
}

func (h *procHead) text() (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return procDecode(h.bytes), h.truncated
}

// tail is a rolling tail kept at O(maxChars): appends trim back to maxChars
// once it grows past procTrimFactor times that. maxChars counts runes; Java counts
// UTF-16 units, which is the same for every character in the Basic
// Multilingual Plane. It trims on rune boundaries, so a cut never splits a
// character.
type procTail struct {
	mu        sync.Mutex
	buf       []byte
	maxChars  int
	truncated bool
}

func newProcTail(maxChars int) *procTail {
	return &procTail{maxChars: max(1, maxChars)}
}

func (t *procTail) append(chunk []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, chunk...)
	// A rune is at least one byte, so a buffer within the bound in bytes is
	// within it in runes and needs no count.
	if len(t.buf) > t.maxChars*procTrimFactor && utf8.RuneCount(t.buf) > t.maxChars*procTrimFactor {
		t.keepLast()
		t.truncated = true
	}
}

func (t *procTail) text() (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.buf) > t.maxChars && utf8.RuneCount(t.buf) > t.maxChars {
		t.keepLast()
		t.truncated = true
	}
	return procDecode(t.buf), t.truncated
}

// keepLast drops all but the last maxChars runes.
func (t *procTail) keepLast() {
	cut := len(t.buf)
	for n := 0; n < t.maxChars && cut > 0; n++ {
		_, size := utf8.DecodeLastRune(t.buf[:cut])
		cut -= size
	}
	t.buf = append(t.buf[:0:0], t.buf[cut:]...)
}
