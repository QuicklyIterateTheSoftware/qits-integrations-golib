//go:build linux || darwin

// Package pgtest gives tests an embedded Postgres, as the Java services'
// tests start zonky's: the same binaries (io.zonky.test.postgres, the same
// major version), fetched from Maven Central through qits-mirror. A test that
// cannot have its database fails; it never skips.
//
// One server is shared by every test process of the same user, temporary
// directory and Version on the machine: every package process of a go test
// run attaches to it, and the last one to leave stops it. Each process gets
// databases of its own on it, so nothing one package does is visible to
// another. With QITS_PGTEST_DSN set, pgtest starts nothing and hands out
// databases on that server instead.
//
// pgtest downloads the one archive it needs itself, verifies it and puts it in
// the library's cache, so the library never downloads anything. The
// credential is the one go uses for the mirror: GOAUTH.
//
//	func TestMain(m *testing.M) { os.Exit(pgtest.Run(m)) }
//
//	func TestSomething(t *testing.T) {
//		dsn := pgtest.Database(t, migrate) // a fresh database of its own
//		…
//	}
package pgtest

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/jackc/pgx/v5"
)

// Version is the Postgres the Java services' embedded Postgres uses
// (zonky.postgres-binaries.version in their poms). Change both together.
const Version = "18.6.0"

// noDownload is the library's repository URL: a scheme its http.Get refuses,
// so a missing cache fails instead of fetching.
const noDownload = "file:///pgtest-never-downloads"

// protocol names the shared server's files and start parameters. Bump it
// whenever either changes, so two versions of pgtest never attach to each
// other's server.
const protocol = "1"

// envDSN names a server pgtest uses instead of starting one: a superuser (or
// CREATEDB) connection string, postgres://….
const envDSN = "QITS_PGTEST_DSN"

var (
	mu       sync.Mutex
	inRun    bool
	current  *server
	startErr error
	// members is this process's shared lock on the server's members.lock,
	// held for as long as the process is attached. The kernel releases it
	// however the process ends.
	members *os.File
	// procDB is the database DSN hands out, once made.
	procDB string
	seq    atomic.Int64
)

// pgtestProc names this test process in every database (and role) it makes,
// so the names never meet another process's on the shared server.
var pgtestProc = randomHex()

func randomHex() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// server is the Postgres the process's databases live on.
type server struct {
	admin    string // its postgres database, as the superuser
	dir      string // the shared server's directory; "" for QITS_PGTEST_DSN's
	port     int
	instance string // the random qits_pgtest.instance it was started with
}

// Run runs the package's tests, then drops the process's database and leaves
// the shared server, stopping it when no other process is attached. Call it
// from TestMain: os.Exit(pgtest.Run(m)).
func Run(m *testing.M) int { return run(m) }

// run is Run for anything that runs tests, so a test can run it.
func run(m interface{ Run() int }) int {
	mu.Lock()
	inRun = true
	mu.Unlock()
	code := m.Run()
	mu.Lock()
	defer mu.Unlock()
	if err := leave(); err != nil {
		fmt.Fprintln(os.Stderr, "pgtest:", err)
		if code == 0 {
			code = 1
		}
	}
	return code
}

// DSN returns a database private to this test process, made on first use and
// dropped by Run: nothing another package does is visible in it. It fails t
// when there is no Postgres, and when Run is not in TestMain.
func DSN(t testing.TB) string {
	t.Helper()
	mu.Lock()
	defer mu.Unlock()
	s := ensure(t)
	if procDB == "" {
		name := "pgtest_" + pgtestProc
		if err := createDatabase(s.admin, name); err != nil {
			t.Fatalf("pgtest: %v", err)
		}
		procDB = name
	}
	return s.dsnFor(procDB)
}

// Database makes a fresh database with a process-unique name, runs migrate
// on it (when not nil) and returns its DSN. The database is dropped when t
// ends, with any connection still open to it; register the cleanup of a pool
// on it after calling Database, so the pool closes first. A migrate error
// fails t.
func Database(t testing.TB, migrate func(ctx context.Context, dsn string) error) string {
	t.Helper()
	s := shared(t)
	name := fmt.Sprintf("pgtest_%s_%d", pgtestProc, seq.Add(1))
	if err := createDatabase(s.admin, name); err != nil {
		t.Fatalf("pgtest: %v", err)
	}
	t.Cleanup(func() {
		if err := dropDatabase(s.admin, name); err != nil {
			t.Logf("pgtest: %v", err)
		}
	})
	dsn := s.dsnFor(name)
	if migrate != nil {
		if err := migrate(context.Background(), dsn); err != nil {
			t.Fatalf("pgtest: migrating database %s: %v", name, err)
		}
	}
	return dsn
}

// AdminDSN returns the server's postgres database as the superuser, for
// cluster-level work: roles, other databases, settings. The server is shared
// with other test processes, so every name made through it must be unique to
// the process, and nothing it changes may outlive the test.
func AdminDSN(t testing.TB) string {
	t.Helper()
	return shared(t).admin
}

func shared(t testing.TB) *server {
	t.Helper()
	mu.Lock()
	defer mu.Unlock()
	return ensure(t)
}

// ensure is the process's server, attaching on first use. mu is held.
func ensure(t testing.TB) *server {
	t.Helper()
	if !inRun {
		t.Fatal("pgtest: call os.Exit(pgtest.Run(m)) from TestMain, so the server stops with the tests")
	}
	if current == nil && startErr == nil {
		current, startErr = open()
	}
	if startErr != nil {
		t.Fatalf("pgtest: no Postgres for this test: %v", startErr)
	}
	return current
}

func open() (*server, error) {
	if raw := strings.TrimSpace(os.Getenv(envDSN)); raw != "" {
		return external(raw)
	}
	var logs io.Writer = io.Discard
	if testing.Verbose() {
		logs = os.Stderr
	}
	return attach(stateDir(), logs)
}

// external is the server QITS_PGTEST_DSN names. pgtest never starts, stops
// or tunes it. The value is never printed: it may hold a password.
func external(raw string) (*server, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
		return nil, errors.New(envDSN + " must be a postgres:// URL")
	}
	return &server{admin: raw}, nil
}

// stateDir is the shared server's directory: one per user, temporary
// directory, Version and protocol. Not the user cache directory, which can be
// a volume shared between containers, where 127.0.0.1 is not.
func stateDir() string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("qits-pgtest-%d", os.Getuid()), Version+"-p"+protocol)
}

// controlWait is how long attach and leave wait for control.lock: three start
// attempts of 60 seconds, and a margin.
var controlWait = 4 * time.Minute

// attach joins the shared server in dir, starting it when no process is
// attached, and takes this process's membership.
//
// Membership is a shared flock on members.lock that the process holds for
// its life; control.lock serialises the decisions. A process that can lock
// members.lock exclusively knows nobody is attached: any server recorded
// there lost its last member to a crash, and is replaced.
func attach(dir string, logs io.Writer) (*server, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	unlock, err := lockControl(dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	f, err := os.OpenFile(filepath.Join(dir, "members.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	var s *server
	switch err := flock(f, syscall.LOCK_EX|syscall.LOCK_NB); {
	case err == nil:
		if err := stopServer(dir); err != nil {
			f.Close()
			return nil, fmt.Errorf("stopping the orphaned Postgres in %s: %w", dir, err)
		}
		if s, err = start(dir, logs); err == nil {
			if err = s.record(); err != nil {
				_ = stopServer(dir)
			}
		}
		if err != nil {
			f.Close()
			return nil, err
		}
	case errors.Is(err, syscall.EWOULDBLOCK):
		if s, err = recorded(dir); err == nil {
			err = s.reachable()
		}
		if err != nil {
			f.Close()
			return nil, fmt.Errorf("the shared Postgres in %s has members but cannot be joined: %w", dir, err)
		}
	default:
		f.Close()
		return nil, fmt.Errorf("locking %s: %w", f.Name(), err)
	}
	// Exclusive to shared, or none to shared: nobody else decides while
	// control.lock is held.
	if err := flock(f, syscall.LOCK_SH); err != nil {
		f.Close()
		return nil, fmt.Errorf("locking %s: %w", f.Name(), err)
	}
	members = f
	return s, nil
}

// leave drops the process's database and gives up its membership; the last
// member stops the server. mu is held.
func leave() error {
	s := current
	current = nil
	if s == nil {
		return nil
	}
	var errs []error
	if procDB != "" {
		if err := dropDatabase(s.admin, procDB); err != nil {
			errs = append(errs, err)
		}
		procDB = ""
	}
	if s.dir != "" {
		errs = append(errs, detach(s.dir))
	}
	return errors.Join(errs...)
}

// detach releases the membership, and stops the server when no member is
// left.
func detach(dir string) error {
	unlock, err := lockControl(dir)
	if members != nil {
		members.Close()
		members = nil
	}
	if err != nil {
		return err
	}
	defer unlock()
	last, err := tryLock(filepath.Join(dir, "members.lock"), syscall.LOCK_EX)
	if err != nil || last == nil {
		return err
	}
	defer last.Close()
	return stopServer(dir)
}

// lockControl takes dir's control.lock, polling until controlWait. Closing
// the file, which the returned func does, releases it; so does the kernel
// when the process dies holding it.
func lockControl(dir string) (func(), error) {
	path := filepath.Join(dir, "control.lock")
	deadline := time.Now().Add(controlWait)
	for {
		f, err := tryLock(path, syscall.LOCK_EX)
		if err != nil {
			return nil, err
		}
		if f != nil {
			return func() { f.Close() }, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%s stayed locked for %s: another process is starting or stopping the shared Postgres", path, controlWait)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// tryLock opens path and locks it without waiting: nil, nil when another
// open file holds a conflicting lock.
func tryLock(path string, how int) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	switch err := flock(f, how|syscall.LOCK_NB); {
	case err == nil:
		return f, nil
	case errors.Is(err, syscall.EWOULDBLOCK):
		f.Close()
		return nil, nil
	default:
		f.Close()
		return nil, fmt.Errorf("locking %s: %w", path, err)
	}
}

func flock(f *os.File, how int) error {
	for {
		if err := syscall.Flock(int(f.Fd()), how); err != syscall.EINTR {
			return err
		}
	}
}

// state is server.json: what a joining process needs to find the server.
type state struct {
	Port     int    `json:"port"`
	Instance string `json:"instance"`
	DataDir  string `json:"dataDir"`
}

func (s *server) record() error {
	raw, err := json.Marshal(state{Port: s.port, Instance: s.instance, DataDir: filepath.Join(s.dir, "data")})
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, "server.json.tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.dir, "server.json"))
}

func recorded(dir string) (*server, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "server.json"))
	if err != nil {
		return nil, err
	}
	var st state
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, "server.json"), err)
	}
	return newServer(dir, st.Port, st.Instance), nil
}

func newServer(dir string, port int, instance string) *server {
	return &server{
		admin:    fmt.Sprintf("postgres://postgres:postgres@127.0.0.1:%d/postgres?sslmode=disable", port),
		dir:      dir,
		port:     port,
		instance: instance,
	}
}

// dsnFor is the DSN of database name on s.
func (s *server) dsnFor(name string) string {
	u, err := url.Parse(s.admin)
	if err != nil {
		panic(err) // checked by external, built by newServer
	}
	u.Path, u.RawPath = "/"+name, ""
	return u.String()
}

func createDatabase(admin, name string) error {
	return onAdmin(admin, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize(), "making database "+name)
}

func dropDatabase(admin, name string) error {
	return onAdmin(admin, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)", "dropping database "+name)
}

func onAdmin(admin, sql, what string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, sql); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

// startParameters are the server's settings, beyond the port. Changing them
// bumps protocol.
func startParameters(instance string) map[string]string {
	return map[string]string{
		// The data is thrown away with the tests, so nothing waits for the
		// disk: a package that makes hundreds of schemas runs in about half
		// the time.
		"fsync": "off", "synchronous_commit": "off", "full_page_writes": "off",
		// Only the address of the DSN, and no unix socket. Another process
		// can take the port between freePort and the start; with the default
		// addresses Postgres then starts on ::1 alone and the tests are
		// refused on 127.0.0.1 (qits-4070). With one address, a taken port
		// fails the start, and the next attempt takes a new port.
		"listen_addresses": "127.0.0.1", "unix_socket_directories": "",
		// Dynamic shared memory in files under the data directory, not in
		// /dev/shm, which a CI container keeps small (SQLSTATE 53100); main
		// shared memory is anonymous mmap already. Nothing then uses
		// /dev/shm.
		"dynamic_shared_memory_type": "mmap",
		// No parallel workers: tests run many small queries at once, and
		// parallel plans only multiply processes and shared memory.
		"max_parallel_workers_per_gather": "0", "max_parallel_maintenance_workers": "0", "max_parallel_workers": "0",
		// No statistics, so no autovacuum either: the data lives minutes.
		"track_counts": "off", "autovacuum": "off",
		// Every package process's pools on one server.
		"max_connections": "500",
		// Who this server is: a joining process checks it, never trusting
		// a port or a pid alone.
		"qits_pgtest.instance": instance,
	}
}

// start starts a server in dir (data, runtime and binaries under it), on a
// free port, as a new instance.
func start(dir string, logs io.Writer) (*server, error) {
	cache, err := cacheDir()
	if err != nil {
		return nil, err
	}
	a, err := thisPlatform()
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(a.cacheFile(cache)); err != nil {
		base, header, err := source(a)
		if err != nil {
			return nil, err
		}
		if err := a.fetch(httpClient, base, header, cache); err != nil {
			return nil, err
		}
	}
	var last error
	for attempt := 0; attempt < attempts; attempt++ {
		port, err := pickPort()
		if err != nil {
			return nil, err
		}
		if err := removeServerDirs(dir); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		s := newServer(dir, port, randomHex())
		pg := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
			Version(embeddedpostgres.PostgresVersion(Version)).
			Port(uint32(port)).
			CachePath(cache).
			RuntimePath(filepath.Join(dir, "runtime")).
			DataPath(filepath.Join(dir, "data")).
			BinariesPath(filepath.Join(dir, "binaries")).
			BinaryRepositoryURL(noDownload).
			StartParameters(startParameters(s.instance)).
			StartTimeout(60 * time.Second).
			Logger(logs))
		if last = pg.Start(); last != nil {
			_ = removeServerDirs(dir)
			continue
		}
		if last = s.reachable(); last == nil {
			return s, nil
		}
		if err := stopServer(dir); err != nil {
			last = fmt.Errorf("%w; %v", last, err)
		}
	}
	return nil, last
}

// attempts is how many ports start tries.
const attempts = 3

// pickPort is freePort; a test replaces it to hand out a taken port.
var pickPort = freePort

// reachable connects with the admin DSN, as the tests will, and checks that
// the server there is this one: its instance and its data directory.
func (s *server) reachable() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, s.admin)
	if err != nil {
		return fmt.Errorf("the Postgres does not answer its DSN: %w", err)
	}
	defer conn.Close(ctx)
	var dataDir, instance string
	if err := conn.QueryRow(ctx, "SELECT current_setting('data_directory'), current_setting('qits_pgtest.instance', true)").Scan(&dataDir, &instance); err != nil {
		return fmt.Errorf("the Postgres does not answer its DSN: %w", err)
	}
	if instance != s.instance {
		return fmt.Errorf("the DSN reaches another Postgres, instance %q, not %q", instance, s.instance)
	}
	want, err := filepath.EvalSymlinks(filepath.Join(s.dir, "data"))
	if err != nil {
		return err
	}
	if got, err := filepath.EvalSymlinks(dataDir); err != nil || got != want {
		return fmt.Errorf("the DSN reaches another Postgres, with data directory %s", dataDir)
	}
	return nil
}

// stopServer stops the server in dir at once, if one runs there, and removes
// its directories and server.json; the lock files stay, because a waiting
// process may hold them open. The library's own Stop is a fast shutdown,
// which writes a checkpoint first and gives up after pg_ctl's 60 seconds:
// after a package that made and dropped hundreds of schemas, on a busy CI
// slot, that failed packages whose tests had all passed (qits-3424). The data
// is thrown away, so the checkpoint buys nothing.
func stopServer(dir string) error {
	data := filepath.Join(dir, "data")
	var err error
	if _, statErr := os.Stat(filepath.Join(data, "postmaster.pid")); statErr == nil {
		pgCtl := filepath.Join(dir, "binaries", "bin", "pg_ctl")
		out, stopErr := exec.Command(pgCtl, "stop", "-w", "-m", "immediate", "-D", data).CombinedOutput()
		// A stale postmaster.pid (the server died with its machine's
		// processes) needs no stop: only a server still running is a failure.
		if stopErr != nil && exec.Command(pgCtl, "status", "-D", data).Run() == nil {
			err = fmt.Errorf("stopping Postgres: %w: %s", stopErr, bytes.TrimSpace(out))
		}
	}
	if rmErr := removeServerDirs(dir); err == nil {
		err = rmErr
	}
	return err
}

func removeServerDirs(dir string) error {
	var errs []error
	for _, name := range []string{"data", "runtime", "binaries", "server.json"} {
		errs = append(errs, os.RemoveAll(filepath.Join(dir, name)))
	}
	return errors.Join(errs...)
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// cacheDir is where the verified archive is kept between runs.
func cacheDir() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("no cache directory: %w", err)
	}
	return filepath.Join(dir, "qits-pgtest"), nil
}

// artifact is one zonky binaries jar: io.zonky.test.postgres:
// embedded-postgres-binaries-<os>-<arch>:<version>.
type artifact struct{ os, arch, version string }

// thisPlatform names the jar for this machine, as the library would.
func thisPlatform() (artifact, error) {
	_, err := os.Stat("/etc/alpine-release")
	return platform(runtime.GOOS, runtime.GOARCH, err == nil)
}

// platform names the jar for an os, an arch and a libc (alpine's musl or not).
func platform(goos, goarch string, alpine bool) (artifact, error) {
	a := artifact{os: goos, arch: goarch, version: Version}
	switch {
	case a.os == "linux" && a.arch == "amd64":
	case a.os == "linux" && a.arch == "arm64", a.os == "darwin" && a.arch == "arm64":
		a.arch = "arm64v8"
	case a.os == "darwin" && a.arch == "amd64":
	default:
		return a, fmt.Errorf("no zonky Postgres binaries for %s/%s", a.os, a.arch)
	}
	if alpine && a.os == "linux" {
		a.arch += "-alpine"
	}
	return a, nil
}

func (a artifact) name() string {
	return "embedded-postgres-binaries-" + a.os + "-" + a.arch
}

// path is the jar's path in a Maven repository.
func (a artifact) path() string {
	return "io/zonky/test/postgres/" + a.name() + "/" + a.version + "/" + a.name() + "-" + a.version + ".jar"
}

// cacheFile is the file the library looks for in its cache.
func (a artifact) cacheFile(cache string) string {
	return filepath.Join(cache, a.name()+"-"+a.version+".txz")
}

var httpClient = &http.Client{
	Timeout: 5 * time.Minute,
	// Never carry the credential anywhere but the URL built here.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// pinnedSHA256 is the SHA-256 of every jar pgtest can ask for, by file
// name (qits-3324). The jar's binaries run in the tests, and a node mirror
// is plain http, so the sum must not come from the channel the jar came
// through. Each was read from the platform's https mirror and matches Maven
// Central's .sha1 for the same jar. A new Version needs new sums here.
var pinnedSHA256 = map[string]string{
	"embedded-postgres-binaries-linux-amd64-18.6.0.jar":          "008ee189eaa7ca2b58bd01dd950291e638b998392cf982297acd4779ec898ac1",
	"embedded-postgres-binaries-linux-amd64-alpine-18.6.0.jar":   "1568b3805c3a3b99b5f4f0d7f6cf16e2a39075462ed47a614bfbabd92508350d",
	"embedded-postgres-binaries-linux-arm64v8-18.6.0.jar":        "5f54e016723afa6213925a8acb939bac52944b1d348f65c7a20f0cd2928c31be",
	"embedded-postgres-binaries-linux-arm64v8-alpine-18.6.0.jar": "dccf3c9c8438973e6e8cd9cd511af4a2c6a88d1c90a4cc0465a8f8797808e717",
	"embedded-postgres-binaries-darwin-amd64-18.6.0.jar":         "690941008aac9ee360820fde9bb7870a4f3dcac5e9e2f9e45e42333a436ad0f9",
	"embedded-postgres-binaries-darwin-arm64v8-18.6.0.jar":       "8f6ed6f38195b50a40712ada8b2a12060b6193c1a6977a6eb5cff053bb5a1b89",
}

// fetch downloads the jar from base, checks it against its pinned sum, and
// caches the .txz inside it where the library looks. Nothing is cached
// unless the sum matches.
func (a artifact) fetch(client *http.Client, base *url.URL, header http.Header, cache string) error {
	file := a.name() + "-" + a.version + ".jar"
	want, ok := pinnedSHA256[file]
	if !ok {
		return fmt.Errorf("%s: no pinned sha256 in pgtest; pin it before using this version or platform", file)
	}
	jar, err := get(client, base.String()+"/"+a.path(), header)
	if err != nil {
		return err
	}
	if got := sha256.Sum256(jar); hex.EncodeToString(got[:]) != want {
		return fmt.Errorf("%s: sha256 %s is not the pinned %s; the jar is refused", file, hex.EncodeToString(got[:]), want)
	}
	zr, err := zip.NewReader(bytes.NewReader(jar), int64(len(jar)))
	if err != nil {
		return fmt.Errorf("%s: %w", a.path(), err)
	}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || !strings.HasSuffix(f.Name, ".txz") {
			continue
		}
		if err := os.MkdirAll(cache, 0o755); err != nil {
			return err
		}
		tmp, err := os.CreateTemp(cache, ".download-*")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		r, err := f.Open()
		if err != nil {
			tmp.Close()
			return err
		}
		_, err = io.Copy(tmp, r)
		r.Close()
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		return os.Rename(tmp.Name(), a.cacheFile(cache))
	}
	return fmt.Errorf("%s holds no .txz", a.path())
}

func get(client *http.Client, raw string, header http.Header) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", raw, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s answered %s", raw, res.Status)
	}
	return io.ReadAll(res.Body)
}

// source is where the binaries of a come from and the header to send there:
// the platform's credential for the platform's mirror, nothing for a node
// mirror (it reads the platform with its own credential).
func source(a artifact) (*url.URL, http.Header, error) {
	base, platform, err := mavenCentral()
	if err != nil {
		return nil, nil, err
	}
	if !platform {
		return base, http.Header{}, nil
	}
	header, err := credential(base.String() + "/" + a.path())
	if err != nil {
		return nil, nil, err
	}
	return base, header, nil
}

// mavenCentral is where the binaries come from: QITS_MAVEN_CENTRAL_URL (the
// Java steps' variable), else qits-mirror's Maven Central under QITS_DOMAIN.
// Two forms are accepted, and platform says which one it is:
//
//   - https under qits.$QITS_DOMAIN: the platform. Only it gets the
//     credential.
//   - http://<IPv4>:<port>/artifacts/mirror/<path>, the IPv4 private,
//     loopback or link-local: the node mirror the
//     runner routes a CI lease to (qits-3004, qits-3324). It gets no
//     credential.
//
// Neither may carry user information, a query or a fragment.
func mavenCentral() (u *url.URL, platform bool, err error) {
	domain := strings.TrimSpace(os.Getenv("QITS_DOMAIN"))
	if domain == "" {
		return nil, false, errors.New("QITS_DOMAIN is not set: the Postgres binaries come from Maven Central through qits-mirror")
	}
	raw := strings.TrimSpace(os.Getenv("QITS_MAVEN_CENTRAL_URL"))
	if raw == "" {
		raw = "https://registry.qits." + domain + "/artifacts/maven/central"
	}
	u, err = url.Parse(strings.TrimRight(raw, "/"))
	if err == nil && u.User == nil && u.Opaque == "" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" {
		switch {
		case u.Scheme == "https" && strings.HasSuffix(u.Hostname(), ".qits."+domain):
			return u, true, nil
		case nodeMirror(u):
			return u, false, nil
		}
	}
	return nil, false, errors.New("QITS_MAVEN_CENTRAL_URL must be an https address under qits.$QITS_DOMAIN " +
		"or a node mirror address http://<IPv4>:<port>/artifacts/(registry|mirror)/<path>")
}

// nodeMirror: http, a private, loopback or link-local IPv4 literal with a
// port, and a clean path under /artifacts/mirror/.
func nodeMirror(u *url.URL) bool {
	if u.Scheme != "http" || u.RawPath != "" {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || ip.To4() == nil || strings.Contains(u.Hostname(), ":") {
		return false
	}
	// The node's own gateway: never an address on the internet.
	if !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() {
		return false
	}
	if port, err := strconv.Atoi(u.Port()); err != nil || port < 1 || port > 65535 {
		return false
	}
	rest, ok := strings.CutPrefix(u.Path, "/artifacts/registry/")
	if !ok {
		rest, ok = strings.CutPrefix(u.Path, "/artifacts/mirror/")
	}
	return ok && rest != "" && path.Clean(u.Path) == u.Path
}

// credential is what go itself would send to target: GOAUTH's answer (go
// help goauth). GOAUTH is a ';'-separated list of netrc, off, or a command;
// unset, it is netrc. CI's GOAUTH is a command that answers the platform
// hosts with the run's bearer. "git" entries are not supported and give
// nothing.
// Only an https target can get one.
func credential(target string) (http.Header, error) {
	if u, err := url.Parse(target); err != nil || u.Scheme != "https" {
		return http.Header{}, nil
	}
	setting, ok := os.LookupEnv("GOAUTH")
	if !ok {
		setting = "netrc"
	}
	for _, entry := range strings.Split(setting, ";") {
		words := strings.Fields(entry)
		if len(words) == 0 {
			continue
		}
		switch words[0] {
		case "off":
			return http.Header{}, nil
		case "netrc":
			if h := netrcHeader(target); h != nil {
				return h, nil
			}
		case "git":
		default:
			out, err := exec.Command(words[0], append(words[1:], target)...).Output()
			if err != nil {
				return nil, fmt.Errorf("GOAUTH command %s: %w", words[0], err)
			}
			if h := commandHeader(out, target); h != nil {
				return h, nil
			}
		}
	}
	return http.Header{}, nil
}

// commandHeader reads a GOAUTH command's answer: credential sets of URL
// lines, a blank line, header lines and a blank line. It returns the headers
// of the first set with a URL that is a prefix of target.
func commandHeader(out []byte, target string) http.Header {
	lines := strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); {
		var prefixes []string
		for ; i < len(lines) && strings.TrimSpace(lines[i]) != ""; i++ {
			prefixes = append(prefixes, strings.TrimSpace(lines[i]))
		}
		i++
		header := http.Header{}
		for ; i < len(lines) && strings.TrimSpace(lines[i]) != ""; i++ {
			if k, v, ok := strings.Cut(lines[i], ":"); ok {
				header.Add(strings.TrimSpace(k), strings.TrimSpace(v))
			}
		}
		i++
		for _, p := range prefixes {
			if urlPrefix(p, target) && len(header) > 0 {
				return header
			}
		}
	}
	return nil
}

func urlPrefix(prefix, target string) bool {
	p, err1 := url.Parse(prefix)
	t, err2 := url.Parse(target)
	if err1 != nil || err2 != nil || p.Scheme != t.Scheme || p.Host != t.Host {
		return false
	}
	pp := strings.TrimSuffix(p.Path, "/")
	return t.Path == pp || strings.HasPrefix(t.Path, pp+"/")
}

// netrcHeader is Basic auth from the NETRC file (default ~/.netrc) entry of
// target's host, or nil.
func netrcHeader(target string) http.Header {
	u, err := url.Parse(target)
	if err != nil {
		return nil
	}
	path := os.Getenv("NETRC")
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		path = filepath.Join(home, ".netrc")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var words []string
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		words = append(words, strings.Fields(scan.Text())...)
	}
	var login, password string
	match := false
	found := func() http.Header {
		req := http.Request{Header: http.Header{}}
		req.SetBasicAuth(login, password)
		return req.Header
	}
	for i := 0; i+1 < len(words); i += 2 {
		switch words[i] {
		case "machine":
			if match && login != "" {
				return found()
			}
			match, login, password = words[i+1] == u.Hostname(), "", ""
		case "login":
			if match {
				login = words[i+1]
			}
		case "password":
			if match {
				password = words[i+1]
			}
		}
	}
	if match && login != "" {
		return found()
	}
	return nil
}
