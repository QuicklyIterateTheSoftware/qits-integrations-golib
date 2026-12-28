//go:build linux || darwin

package pgtest

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// The tests here run copies of this test binary as package processes
// (TestHelperProcess), each with the private temporary directory of its
// test, so they share a server of their own and never the package's.

const helperEnv = "PGTEST_HELPER"

// helperCopies has a helper make a Copy too: the file its migrate notes each
// run in.
const helperCopies = "PGTEST_HELPER_COPIES"

// report is what a helper prints once attached.
type report struct {
	Instance string `json:"instance"`
	Admin    string `json:"admin"`
	DSN      string `json:"dsn"`
	Database string `json:"database"`
	Copy     string `json:"copy"`
}

// TestHelperProcess is a package process: it attaches, makes its databases,
// reports, answers "query" lines on its DSN, and leaves (Run) when its stdin
// closes.
func TestHelperProcess(t *testing.T) {
	if os.Getenv(helperEnv) == "" {
		return
	}
	r := report{Admin: AdminDSN(t), DSN: DSN(t), Database: Database(t, nil)}
	if log := os.Getenv(helperCopies); log != "" {
		r.Copy = Copy(t, func(ctx context.Context, dsn string) error {
			f, err := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			defer f.Close()
			if _, err := fmt.Fprintln(f, "migrated"); err != nil {
				return err
			}
			conn, err := pgx.Connect(ctx, dsn)
			if err != nil {
				return err
			}
			defer conn.Close(ctx)
			_, err = conn.Exec(ctx, "CREATE TABLE things (id int)")
			return err
		})
	}
	mu.Lock()
	r.Instance = current.instance
	mu.Unlock()
	raw, _ := json.Marshal(r)
	fmt.Printf("pgtest-helper %s\n", raw)
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		ctx := context.Background()
		conn, err := pgx.Connect(ctx, r.DSN)
		if err == nil {
			err = conn.QueryRow(ctx, "SELECT 1").Scan(new(int))
			conn.Close(ctx)
		}
		fmt.Printf("pgtest-helper %v\n", err)
	}
}

type helper struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	out   *bufio.Scanner
	r     report
}

// spawn starts a helper with tmp as its temporary directory and extra
// environment; ready waits for its report.
func spawn(t *testing.T, tmp string, env ...string) *helper {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$", "-test.count=1")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, envDSN+"=") && !strings.HasPrefix(kv, "TMPDIR=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, append([]string{"TMPDIR=" + tmp, helperEnv + "=1"}, env...)...)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h := &helper{cmd: cmd, stdin: stdin, out: bufio.NewScanner(stdout)}
	t.Cleanup(func() {
		if h.cmd.ProcessState == nil {
			h.cmd.Process.Kill()
			h.cmd.Wait()
		}
	})
	return h
}

// line is the helper's next pgtest-helper line.
func (h *helper) line(t *testing.T) string {
	t.Helper()
	for h.out.Scan() {
		if rest, ok := strings.CutPrefix(h.out.Text(), "pgtest-helper "); ok {
			return rest
		}
	}
	t.Fatalf("helper %d ended without answering", h.cmd.Process.Pid)
	return ""
}

func (h *helper) ready(t *testing.T) report {
	t.Helper()
	if err := json.Unmarshal([]byte(h.line(t)), &h.r); err != nil {
		t.Fatal(err)
	}
	return h.r
}

// query has the helper use its DSN.
func (h *helper) query(t *testing.T) {
	t.Helper()
	fmt.Fprintln(h.stdin, "query")
	if got := h.line(t); got != "<nil>" {
		t.Fatalf("helper %d: %s", h.cmd.Process.Pid, got)
	}
}

// leave closes the helper's stdin: it returns from its tests and Run.
func (h *helper) leave(t *testing.T) {
	t.Helper()
	h.stdin.Close()
	for h.out.Scan() {
	}
	if err := h.cmd.Wait(); err != nil {
		t.Fatalf("helper %d: %v", h.cmd.Process.Pid, err)
	}
}

func (h *helper) kill(t *testing.T) {
	t.Helper()
	h.cmd.Process.Signal(syscall.SIGKILL)
	h.cmd.Wait()
}

// stateDirIn is stateDir for a TMPDIR of tmp.
func stateDirIn(tmp string) string {
	return filepath.Join(tmp, fmt.Sprintf("qits-pgtest-%d", os.Getuid()), Version+"-p"+protocol)
}

// postmaster is the pid in dir's postmaster.pid, 0 without one.
func postmaster(t *testing.T, dir string) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(chooseData(dir), "postmaster.pid"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.SplitN(string(raw), "\n", 2)[0])
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

// alive: pid runs, and is no zombie waiting for a reaper.
func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true // no /proc: kill answered
	}
	_, rest, _ := strings.Cut(string(stat), ") ")
	return !strings.HasPrefix(rest, "Z")
}

// gone waits a little for pid to end.
func gone(pid int) bool {
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if !alive(pid) {
			return true
		}
	}
	return false
}

// stopped: the server in dir is stopped and its directories are removed.
func stopped(t *testing.T, dir string, pid int) {
	t.Helper()
	if !gone(pid) {
		t.Errorf("postmaster %d still runs", pid)
	}
	for _, name := range []string{"data", "runtime", "binaries", "server.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", name, err)
		}
	}
	if _, err := os.Stat(memoryData(dir)); !os.IsNotExist(err) {
		t.Errorf("the data in memory is still there: %v", err)
	}
}

// databases lists the databases on the server admin names whose name starts
// with prefix.
func databases(t *testing.T, admin, prefix string) []string {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, "SELECT datname FROM pg_database WHERE starts_with(datname, $1) ORDER BY 1", prefix)
	if err != nil {
		t.Fatal(err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return names
}

func dbName(t *testing.T, dsn string) string {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Database
}

// Many package processes starting at once make one server, all attach to
// it, each with a database of its own; each leaving drops its database, and
// the last one stops the server and removes its directories.
func TestConcurrentProcessesShareOneServer(t *testing.T) {
	tmp := t.TempDir()
	dir := stateDirIn(tmp)
	helpers := make([]*helper, 8)
	for i := range helpers {
		helpers[i] = spawn(t, tmp)
	}
	own := map[string]bool{}
	for _, h := range helpers {
		r := h.ready(t)
		if r.Instance != helpers[0].r.Instance || r.Admin != helpers[0].r.Admin {
			t.Fatalf("two servers: %s and %s", r.Instance, helpers[0].r.Instance)
		}
		if !strings.HasPrefix(dbName(t, r.DSN), "pgtest_") || own[r.DSN] {
			t.Fatalf("DSN %s is not a database of its own", dbName(t, r.DSN))
		}
		own[r.DSN] = true
	}
	pid := postmaster(t, dir)
	if pid == 0 || !alive(pid) {
		t.Fatal("no server runs")
	}
	admin := helpers[0].r.Admin
	if got := databases(t, admin, "pgtest_"); len(got) != 16 {
		t.Fatalf("databases %v, want a DSN and a Database for each of 8", got)
	}
	for i, h := range helpers[:len(helpers)-1] {
		h.leave(t)
		if postmaster(t, dir) != pid || !alive(pid) {
			t.Fatalf("the server stopped when %d of 8 left", i+1)
		}
		helpers[i+1].query(t)
		for _, gone := range []string{dbName(t, h.r.DSN), dbName(t, h.r.Database)} {
			if names := databases(t, admin, gone); len(names) != 0 {
				t.Fatalf("%s outlived its process", gone)
			}
		}
	}
	helpers[len(helpers)-1].leave(t)
	stopped(t, dir, pid)
}

// A package process killed outright leaves the server to the others, and
// its membership dies with it: the last of the others still stops the
// server.
func TestAKilledProcessLeavesTheServerToTheOthers(t *testing.T) {
	tmp := t.TempDir()
	dir := stateDirIn(tmp)
	a, b := spawn(t, tmp), spawn(t, tmp)
	a.ready(t)
	b.ready(t)
	pid := postmaster(t, dir)
	a.kill(t)
	b.query(t)
	if !alive(pid) {
		t.Fatal("the server died with a member")
	}
	if f, err := tryLock(filepath.Join(dir, "members.lock"), syscall.LOCK_EX); err != nil || f != nil {
		f.Close()
		t.Fatalf("members.lock is free with a member left: %v", err)
	}
	b.leave(t)
	stopped(t, dir, pid)
}

// A server whose last member was killed runs on as an orphan; the next
// process to attach stops it and starts a new one.
func TestTheNextAttachReplacesAnOrphanedServer(t *testing.T) {
	tmp := t.TempDir()
	dir := stateDirIn(tmp)
	a := spawn(t, tmp)
	first := a.ready(t)
	orphan := postmaster(t, dir)
	a.kill(t)
	if !alive(orphan) {
		t.Fatal("the server died with its last member; the test cannot make an orphan")
	}
	b := spawn(t, tmp)
	second := b.ready(t)
	if second.Instance == first.Instance {
		t.Fatal("the orphan was joined, not replaced")
	}
	if !gone(orphan) {
		t.Fatalf("the orphaned postmaster %d still runs", orphan)
	}
	pid := postmaster(t, dir)
	b.leave(t)
	stopped(t, dir, pid)
}

// A process killed while it holds control.lock (starting a server, say)
// does not block the next one: the kernel releases its lock.
func TestAProcessKilledHoldingTheControlLockBlocksNobody(t *testing.T) {
	tmp := t.TempDir()
	dir := stateDirIn(tmp)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := tryLock(filepath.Join(dir, "control.lock"), syscall.LOCK_EX)
	if err != nil || f == nil {
		t.Fatal(err)
	}
	holder := exec.Command("sleep", "600")
	holder.ExtraFiles = []*os.File{f}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if g, _ := tryLock(filepath.Join(dir, "control.lock"), syscall.LOCK_EX); g != nil {
		g.Close()
		t.Fatal("the holder does not hold control.lock")
	}
	holder.Process.Signal(syscall.SIGKILL)
	holder.Wait()
	h := spawn(t, tmp)
	h.ready(t)
	pid := postmaster(t, dir)
	h.leave(t)
	stopped(t, dir, pid)
}

// With QITS_PGTEST_DSN, a process starts no server and takes no lock: its
// databases are made on the named server and dropped when it leaves.
func TestQITS_PGTEST_DSNNamesTheServer(t *testing.T) {
	admin := AdminDSN(t)
	tmp := t.TempDir()
	h := spawn(t, tmp, envDSN+"="+admin)
	r := h.ready(t)
	if r.Admin != admin || r.Instance != "" {
		t.Fatalf("the helper's server is %+v", r)
	}
	if made, _ := filepath.Glob(filepath.Join(tmp, "qits-pgtest-*")); len(made) != 0 {
		t.Fatalf("the helper made %v", made)
	}
	names := []string{dbName(t, r.DSN), dbName(t, r.Database)}
	for _, name := range names {
		if got := databases(t, admin, name); len(got) == 0 {
			t.Fatalf("%s is not on the named server", name)
		}
	}
	h.query(t)
	h.leave(t)
	for _, name := range names {
		if got := databases(t, admin, name); len(got) != 0 {
			t.Fatalf("%s outlived its process", name)
		}
	}
	// The named server runs on.
	if got := databases(t, admin, "postgres"); len(got) != 1 {
		t.Fatalf("the named server lists %v", got)
	}
}

func TestQITS_PGTEST_DSNMustBeAURL(t *testing.T) {
	for _, raw := range []string{"host=db user=postgres password=secret", "http://db/x", "postgres:///x"} {
		if _, err := external(raw); err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "postgres:// URL") {
			t.Errorf("%q: %v", raw, err)
		}
	}
	s, err := external("postgresql://u:p@db:5432/admin?sslmode=disable")
	if err != nil || s.dir != "" || s.dsnFor("x") != "postgresql://u:p@db:5432/x?sslmode=disable" {
		t.Fatal(s, err)
	}
}

// Database makes a fresh database with a process-unique name, hands it to
// migrate, and drops it when the test ends, even with a connection open.
// The tests of a process share one run of the migrations, and nothing else.
func TestCopyMigratesOnceAndKeepsTestsApart(t *testing.T) {
	admin := AdminDSN(t)
	runs := 0
	failing := errors.New("no such table")
	if _, err := shared(t).template(func(context.Context, string) error { return failing }); !errors.Is(err, failing) {
		t.Fatalf("a failed migration answered %v", err)
	}
	var names []string
	t.Run("two copies", func(t *testing.T) {
		ctx := context.Background()
		for range 2 {
			dsn := Copy(t, func(ctx context.Context, dsn string) error {
				runs++
				conn, err := pgx.Connect(ctx, dsn)
				if err != nil {
					return err
				}
				defer conn.Close(ctx)
				_, err = conn.Exec(ctx, "CREATE TABLE things (id int); INSERT INTO things VALUES (1)")
				return err
			})
			names = append(names, dbName(t, dsn))
			// Left open: the drop forces it, and the next copy is not held up.
			conn, err := pgx.Connect(ctx, dsn)
			if err != nil {
				t.Fatal(err)
			}
			var n int
			if err := conn.QueryRow(ctx, "WITH added AS (INSERT INTO things VALUES (2)) SELECT count(*) FROM things").Scan(&n); err != nil || n != 1 {
				t.Fatalf("the copy holds %d rows, %v; want the migration's one", n, err)
			}
		}
	})
	if runs != 1 {
		t.Errorf("the migrations ran %d times", runs)
	}
	if names[0] == names[1] {
		t.Error("one database twice")
	}
	for _, name := range names {
		if got := databases(t, admin, name); len(got) != 0 {
			t.Errorf("%s outlived its test", name)
		}
	}
}

func TestDatabaseIsFreshMigratedAndDropped(t *testing.T) {
	admin := AdminDSN(t)
	var names []string
	t.Run("two databases", func(t *testing.T) {
		ctx := context.Background()
		for range 2 {
			var migrated string
			dsn := Database(t, func(ctx context.Context, dsn string) error {
				migrated = dsn
				conn, err := pgx.Connect(ctx, dsn)
				if err != nil {
					return err
				}
				defer conn.Close(ctx)
				_, err = conn.Exec(ctx, "CREATE TABLE things (id int)")
				return err
			})
			if migrated != dsn {
				t.Fatalf("migrate saw %s, Database returned %s", migrated, dsn)
			}
			name := dbName(t, dsn)
			if !strings.HasPrefix(name, "pgtest_"+pgtestProc+"_") {
				t.Fatalf("name %s is not the process's", name)
			}
			names = append(names, name)
			// Left open: the drop forces it.
			conn, err := pgx.Connect(ctx, dsn)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Exec(ctx, "INSERT INTO things VALUES (1)"); err != nil {
				t.Fatal(err)
			}
		}
		if names[0] == names[1] {
			t.Fatal("one database twice")
		}
	})
	for _, name := range names {
		if got := databases(t, admin, name); len(got) != 0 {
			t.Errorf("%s outlived its test", name)
		}
	}

	// A failed migration fails the test, and the database is still dropped.
	var failed string
	tb := &fatalTB{}
	msg := tb.call(func() {
		Database(tb, func(ctx context.Context, dsn string) error {
			failed = dbName(t, dsn)
			return fmt.Errorf("no such table")
		})
	})
	if !strings.Contains(msg, "pgtest: migrating database "+failed) || !strings.HasSuffix(msg, ": no such table") {
		t.Fatal(msg)
	}
	if got := databases(t, admin, failed); len(got) != 1 {
		t.Fatalf("%s was not made", failed)
	}
	tb.cleanup()
	if got := databases(t, admin, failed); len(got) != 0 {
		t.Errorf("%s outlived its failed test", failed)
	}
}

// DSN is a database of this process, not the server's postgres database.
func TestDSNIsTheProcesssOwnDatabase(t *testing.T) {
	if got := dbName(t, DSN(t)); got != "pgtest_"+pgtestProc {
		t.Fatalf("DSN names %s", got)
	}
	if got := dbName(t, AdminDSN(t)); got != "postgres" {
		t.Fatalf("AdminDSN names %s", got)
	}
}

// The server is started frugal: little WAL, no parallel workers,
// catalogs kept small, nothing waits for the disk.
func TestTheServerStartsFrugal(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	for name, want := range map[string]string{
		"dynamic_shared_memory_type":       "mmap",
		"shared_memory_type":               "mmap",
		"max_parallel_workers_per_gather":  "0",
		"max_parallel_maintenance_workers": "0",
		"max_parallel_workers":             "0",
		"track_counts":                     "on",
		"autovacuum":                       "on",
		"fsync":                            "off",
		"synchronous_commit":               "off",
		"full_page_writes":                 "off",
		"max_connections":                  "500",
		"max_wal_size":                     "32MB",
		"shared_buffers":                   "16MB",
		"restart_after_crash":              "off",
	} {
		var got string
		if err := conn.QueryRow(ctx, "SELECT current_setting($1)", name).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s = %s, want %s", name, got, want)
		}
	}
}

// The packages of a run share one migrated database (qits-5641), and it goes
// once its run is over.
func TestThePackagesOfARunMigrateOnce(t *testing.T) {
	tmp, log := t.TempDir(), filepath.Join(t.TempDir(), "log")
	first := spawn(t, tmp)
	admin := first.ready(t).Admin
	old := templatePrefix + "2147483646_0123456789abcdef" // no process has this id
	if err := createDatabase(admin, old); err != nil {
		t.Fatal(err)
	}
	var packages []*helper
	for range 4 {
		packages = append(packages, spawn(t, tmp, helperCopies+"="+log))
	}
	copies := map[string]bool{}
	for _, h := range packages {
		copies[h.ready(t).Copy] = true
	}
	if raw, err := os.ReadFile(log); err != nil || string(raw) != "migrated\n" {
		t.Errorf("migrated %q, %v; want once", raw, err)
	}
	if len(copies) != len(packages) {
		t.Errorf("%d copies for %d packages", len(copies), len(packages))
	}
	s := &server{admin: admin}
	names, err := s.templates()
	if err != nil || len(names) != 1 || !strings.HasPrefix(names[0], fmt.Sprintf("%s%d_", templatePrefix, os.Getpid())) || strings.HasSuffix(names[0], "_half") {
		t.Errorf("the server keeps %v, %v; want this run's alone", names, err)
	}
	conn, err := pgx.Connect(context.Background(), packages[0].r.Copy)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(context.Background(), "INSERT INTO things VALUES (1)"); err != nil {
		t.Errorf("a copy lacks the migration: %v", err)
	}
}

// QITS_PGTEST_DSN's server stays, so nothing may be left on it.
func TestAForeignServerKeepsNoTemplate(t *testing.T) {
	admin := AdminDSN(t)
	log := filepath.Join(t.TempDir(), "log")
	h := spawn(t, t.TempDir(), envDSN+"="+admin, helperCopies+"="+log)
	h.ready(t)
	h.stdin.Close()
	if err := h.cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	names, err := (&server{admin: admin}).templates()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if strings.HasPrefix(name, fmt.Sprintf("%s%d_", templatePrefix, os.Getpid())) {
			t.Errorf("%s is left", name)
		}
	}
	for _, name := range databases(t, admin, "pgtest_") {
		if strings.HasSuffix(name, "_template") {
			t.Errorf("%s is left", name)
		}
	}
}
