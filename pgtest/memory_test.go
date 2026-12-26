//go:build linux

package pgtest

import (
	"bufio"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5"
)

// The data goes to memory where there is room, and to the disk where there is
// not.
func TestChooseData(t *testing.T) {
	dir := t.TempDir()
	if got := chooseDataFor(dir, 0); got != memoryData(dir) {
		t.Errorf("with room: %s", got)
	}
	if memoryData(dir) == memoryData(t.TempDir()) {
		t.Error("two servers share their data in memory")
	}
	onDisk := func(dir string) string { return chooseDataFor(dir, math.MaxUint64) }
	if got := onDisk(dir); got != filepath.Join(dir, "data") {
		t.Errorf("without room: %s", got)
	}
	saved := pickData
	pickData = onDisk
	defer func() { pickData = saved }()
	s, err := start(dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "PG_VERSION")); err != nil {
		t.Error(err)
	}
	if err := stopServer(s.dir); err != nil {
		t.Fatal(err)
	}
}

func oomScore(t *testing.T, pid int) string {
	t.Helper()
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/oom_score_adj")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

// The postmaster and a backend have the highest OOM score; the test process
// keeps its own.
func TestPostgresDiesFirst(t *testing.T) {
	own := oomScore(t, os.Getpid())
	conn, err := pgx.Connect(t.Context(), DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	mu.Lock()
	data := current.data
	mu.Unlock()
	for name, pid := range map[string]int{"postmaster": postmasterPID(data), "backend": int(conn.PgConn().PID())} {
		if got := oomScore(t, pid); got != "1000" {
			t.Errorf("%s: oom_score_adj %s, want 1000", name, got)
		}
	}
	// The checkpointer and its like were there before the score was raised.
	rows, _ := conn.Query(t.Context(), "SELECT pid FROM pg_stat_activity WHERE backend_type <> 'client backend'")
	pids, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil || len(pids) == 0 {
		t.Fatal(pids, err)
	}
	for _, pid := range pids {
		if got := oomScore(t, pid); got != "1000" {
			t.Errorf("background process %d: oom_score_adj %s, want 1000", pid, got)
		}
	}
	if got := oomScore(t, os.Getpid()); got != own {
		t.Errorf("the test process went from %s to %s", own, got)
	}
}

// One killed backend ends the server; every attached process then says why,
// and the data is gone.
func TestAKilledServerSaysWhyAndFreesItsMemory(t *testing.T) {
	tmp := t.TempDir()
	dir := stateDirIn(tmp)
	h := spawn(t, tmp)
	h.ready(t)
	pid := postmaster(t, dir)
	conn, err := pgx.Connect(t.Context(), h.r.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	s, err := recorded(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.startWatch()
	if err := syscall.Kill(int(conn.PgConn().PID()), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if !gone(pid) {
		t.Fatal("the server outlived a killed backend")
	}
	got := s.explain(io.ErrUnexpectedEOF).Error()
	if !strings.Contains(got, "The test Postgres stopped while tests still used it.") {
		t.Errorf("explained as %q", got)
	}
	if why := s.stopWatch(); why == "" || !strings.HasSuffix(got, why) {
		t.Errorf("why = %q, explained as %q", why, got)
	}
	if _, err := os.Stat(s.data); !os.IsNotExist(err) {
		t.Errorf("the dead server's data is still there: %v", err)
	}
	// A process that comes later is told the same.
	late := spawn(t, tmp)
	late.stdin.Close()
	out, _ := io.ReadAll(bufio.NewReader(lateOutput{late}))
	_ = late.cmd.Wait()
	if !strings.Contains(string(out), "The test Postgres stopped while tests still used it.") {
		t.Errorf("a late process said %q", out)
	}
	h.kill(t)
	_ = stopServer(dir)
}

// lateOutput reads what is left of a helper's output.
type lateOutput struct{ h *helper }

func (l lateOutput) Read(p []byte) (int, error) {
	if !l.h.out.Scan() {
		return 0, io.EOF
	}
	return copy(p, l.h.out.Text()+"\n"), nil
}

// The messages name the cause and the way out.
func TestDeathMessages(t *testing.T) {
	s := newServer(t.TempDir(), "", 1, "x")
	s.data = memoryData(s.dir)
	s.kills = oomKills() - 1
	for _, want := range []string{"OUT OF MEMORY", "in memory (" + memoryDir + ")", "more memory", "go test -p 2"} {
		if got := s.deathMessage(); !strings.Contains(got, want) {
			t.Errorf("%q is not in %q", want, got)
		}
	}
	s.data = filepath.Join(s.dir, "data")
	if got := s.deathMessage(); !strings.Contains(got, "on the disk") {
		t.Errorf("data on the disk: %q", got)
	}
	for _, want := range []string{"NO SPACE LEFT", memoryDir, "--shm-size", "53100"} {
		if got := s.fullMessage(); !strings.Contains(got, want) {
			t.Errorf("%q is not in %q", want, got)
		}
	}
}

// A server whose data passes its limit is stopped, and says whose data it was.
func TestTooMuchDataStopsTheServer(t *testing.T) {
	dir := t.TempDir()
	s, err := start(dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer stopServer(dir)
	s.limit = 1 << 20
	s.startWatch()
	defer s.stopWatch()
	if pid := postmasterPID(s.data); !gone(pid) {
		t.Fatal("the server still runs")
	}
	got := s.explain(io.ErrUnexpectedEOF).Error()
	for _, want := range []string{"TOO MUCH TEST DATA", "limit of 1 MB", "The largest database is ", "do not drop their schema"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is not in %q", want, got)
		}
	}
	if _, err := os.Stat(s.data); !os.IsNotExist(err) {
		t.Errorf("its data is still there: %v", err)
	}
}
