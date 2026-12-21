package pgtest

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestPlatformNamesZonkysJar(t *testing.T) {
	cases := []struct {
		goos, goarch string
		alpine       bool
		want         string
	}{
		{"linux", "amd64", false, "embedded-postgres-binaries-linux-amd64"},
		{"linux", "amd64", true, "embedded-postgres-binaries-linux-amd64-alpine"},
		{"linux", "arm64", false, "embedded-postgres-binaries-linux-arm64v8"},
		{"linux", "arm64", true, "embedded-postgres-binaries-linux-arm64v8-alpine"},
		{"darwin", "arm64", false, "embedded-postgres-binaries-darwin-arm64v8"},
		{"darwin", "amd64", true, "embedded-postgres-binaries-darwin-amd64"},
	}
	for _, c := range cases {
		a, err := platform(c.goos, c.goarch, c.alpine)
		if err != nil || a.name() != c.want || a.version != Version {
			t.Errorf("platform(%s, %s, %v) = %s %s, %v; want %s", c.goos, c.goarch, c.alpine, a.name(), a.version, err, c.want)
		}
	}
	if _, err := platform("windows", "amd64", false); err == nil || !strings.Contains(err.Error(), "windows/amd64") {
		t.Fatalf("windows: %v", err)
	}
	a, err := thisPlatform()
	if err != nil || a.os != runtime.GOOS {
		t.Fatalf("this platform: %+v %v", a, err)
	}
}

type fakeM struct{ code int }

func (m fakeM) Run() int { return m.code }

// swapServer puts s in place of the package's server for one test, and
// hands the process's database name to the test.
func swapServer(t *testing.T, s *server) {
	t.Helper()
	mu.Lock()
	saved, savedErr, savedDB, savedMembers := current, startErr, procDB, members
	current, startErr, procDB, members = s, nil, "", nil
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		current, startErr, procDB, members = saved, savedErr, savedDB, savedMembers
		mu.Unlock()
	})
}

// fakePgCtl puts a pg_ctl in dir's binaries that fails to stop and, with
// running, says the server still runs; and a postmaster.pid, so stopServer
// asks it.
func fakePgCtl(t *testing.T, dir string, running bool) {
	t.Helper()
	status := "3"
	if running {
		status = "0"
	}
	bin := filepath.Join(dir, "binaries", "bin")
	os.MkdirAll(bin, 0o755)
	os.MkdirAll(filepath.Join(dir, "data"), 0o700)
	os.WriteFile(filepath.Join(dir, "data", "postmaster.pid"), []byte("1\n"), 0o600)
	script := "#!/bin/sh\ncase $1 in stop) echo cannot stop; exit 1;; status) exit " + status + ";; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "pg_ctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// A server that cannot stop turns a green run red, keeps a red code, and
// still loses its directories; a server that is not running any more needs
// no stop.
func TestRunReportsAServerThatCannotStop(t *testing.T) {
	for _, code := range []int{0, 3} {
		dir := t.TempDir()
		fakePgCtl(t, dir, true)
		swapServer(t, &server{dir: dir})
		want := code
		if code == 0 {
			want = 1
		}
		if got := run(fakeM{code}); got != want {
			t.Errorf("run with code %d = %d, want %d", code, got, want)
		}
		if current != nil {
			t.Error("the server is still current")
		}
		for _, name := range []string{"data", "binaries"} {
			if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
				t.Errorf("the server's %s is still there: %v", name, err)
			}
		}
	}
	dir := t.TempDir()
	fakePgCtl(t, dir, false)
	swapServer(t, &server{dir: dir})
	if got := run(fakeM{0}); got != 0 {
		t.Errorf("run with a stale postmaster.pid = %d", got)
	}
	swapServer(t, nil)
	if got := run(fakeM{5}); got != 5 {
		t.Errorf("run without a server = %d", got)
	}
}

// stopServer shuts the server down and removes its directories.
func TestStopRemovesTheServer(t *testing.T) {
	s, err := start(t.TempDir(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, s.admin)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close(ctx)
	if err := stopServer(s.dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"data", "runtime", "binaries"} {
		if _, err := os.Stat(filepath.Join(s.dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s is still there: %v", name, err)
		}
	}
	if conn, err := pgx.Connect(ctx, s.admin); err == nil {
		conn.Close(ctx)
		t.Fatal("the server still answers")
	}
}

// fatalTB records the first Fatal and ends the goroutine, as testing.T does,
// and keeps the cleanups for cleanup.
type fatalTB struct {
	testing.TB
	msg      string
	cleanups []func()
}

func (f *fatalTB) Helper()                {}
func (f *fatalTB) Logf(string, ...any)    {}
func (f *fatalTB) Cleanup(cleanup func()) { f.cleanups = append(f.cleanups, cleanup) }
func (f *fatalTB) Fatal(args ...any) {
	f.msg = fmt.Sprint(args...)
	runtime.Goexit()
}
func (f *fatalTB) Fatalf(format string, args ...any) {
	f.msg = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// call runs body as a test would, and returns its Fatal message.
func (f *fatalTB) call(body func()) string {
	done := make(chan string)
	go func() {
		defer func() { done <- f.msg }()
		body()
		f.msg = "returned"
	}()
	return <-done
}

func (f *fatalTB) cleanup() {
	for i := len(f.cleanups) - 1; i >= 0; i-- {
		f.cleanups[i]()
	}
	f.cleanups = nil
}

func fails(t *testing.T, call func(testing.TB)) string {
	t.Helper()
	tb := &fatalTB{}
	return tb.call(func() { call(tb) })
}

func TestCallsFailWithoutRunOrPostgres(t *testing.T) {
	calls := map[string]func(testing.TB){
		"DSN":      func(tb testing.TB) { DSN(tb) },
		"AdminDSN": func(tb testing.TB) { AdminDSN(tb) },
		"Database": func(tb testing.TB) { Database(tb, nil) },
	}
	for name, call := range calls {
		mu.Lock()
		inRun = false
		mu.Unlock()
		msg := fails(t, call)
		mu.Lock()
		inRun = true
		mu.Unlock()
		if !strings.Contains(msg, "call os.Exit(pgtest.Run(m)) from TestMain") {
			t.Errorf("%s without Run: %q", name, msg)
		}

		swapServer(t, nil)
		mu.Lock()
		startErr = errors.New("no binaries")
		mu.Unlock()
		if msg := fails(t, call); msg != "pgtest: no Postgres for this test: no binaries" {
			t.Errorf("%s without Postgres: %q", name, msg)
		}
	}
}

// mirror is a TLS server that answers for mirror.qits.example.test, and
// httpClient pointed at it.
func mirror(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{RootCAs: tr.TLSClientConfig.RootCAs, ServerName: "example.com"}
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	saved := httpClient
	httpClient = &http.Client{Transport: tr, CheckRedirect: saved.CheckRedirect}
	t.Cleanup(func() { httpClient = saved })
	return srv
}

func TestStartFailures(t *testing.T) {
	t.Run("no cache directory", func(t *testing.T) {
		t.Setenv("XDG_CACHE_HOME", "")
		t.Setenv("HOME", "")
		if _, err := start(t.TempDir(), io.Discard); err == nil || !strings.Contains(err.Error(), "no cache directory") {
			t.Fatal(err)
		}
	})

	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("QITS_MAVEN_CENTRAL_URL", "")
	t.Setenv("GOAUTH", "off")

	t.Run("no QITS_DOMAIN", func(t *testing.T) {
		t.Setenv("QITS_DOMAIN", "")
		if _, err := start(t.TempDir(), io.Discard); err == nil || !strings.Contains(err.Error(), "QITS_DOMAIN is not set") {
			t.Fatal(err)
		}
	})

	t.Setenv("QITS_DOMAIN", "example.test")
	t.Run("a failing GOAUTH command", func(t *testing.T) {
		t.Setenv("GOAUTH", filepath.Join(t.TempDir(), "no-such-command"))
		if _, err := start(t.TempDir(), io.Discard); err == nil || !strings.Contains(err.Error(), "GOAUTH command") {
			t.Fatal(err)
		}
	})

	a, err := thisPlatform()
	if err != nil {
		t.Fatal(err)
	}
	var body []byte
	var asked []string
	redirect := true
	mirror(t, func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Host+r.URL.Path)
		sum := sha256.Sum256(body)
		switch {
		case redirect:
			http.Redirect(w, r, "https://elsewhere.example/x.jar", http.StatusFound)
		case body == nil:
			http.NotFound(w, r)
		case strings.HasSuffix(r.URL.Path, ".sha256"):
			w.Write([]byte(hex.EncodeToString(sum[:]) + "  file.jar\n"))
		default:
			w.Write(body)
		}
	})

	t.Run("the mirror redirects", func(t *testing.T) {
		// The credential never follows a redirect.
		_, err := start(t.TempDir(), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "answered 302") || len(asked) != 1 {
			t.Fatalf("%v, asked %v", err, asked)
		}
		redirect, asked = false, nil
	})

	t.Run("the mirror has no jar", func(t *testing.T) {
		_, err := start(t.TempDir(), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "answered 404") {
			t.Fatal(err)
		}
		if asked[0] != "registry.qits.example.test/artifacts/maven/central/"+a.path() {
			t.Fatalf("asked %v", asked)
		}
	})

	t.Run("binaries that do not run", func(t *testing.T) {
		body = jar(t, []byte("not an archive"))
		pin(t, a, body)
		if _, err := start(t.TempDir(), io.Discard); err == nil {
			t.Fatal("garbage binaries started")
		}
		if got, err := os.ReadFile(a.cacheFile(filepath.Join(cache, "qits-pgtest"))); err != nil || string(got) != "not an archive" {
			t.Fatalf("cache: %q %v", got, err)
		}
	})

	t.Run("a server directory under a file", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "a-file")
		os.WriteFile(file, nil, 0o644)
		if _, err := start(filepath.Join(file, "server"), io.Discard); err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Fatal(err)
		}
	})
}

// rawJar is a jar with one .txz entry stored as given, compressed by method.
func rawJar(t *testing.T, method uint16, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.CreateRaw(&zip.FileHeader{Name: "postgres.txz", Method: method, CompressedSize64: uint64(len(raw)), UncompressedSize64: 100})
	if err != nil {
		t.Fatal(err)
	}
	w.Write(raw)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestFetchFailures(t *testing.T) {
	a := artifact{os: "linux", arch: "amd64", version: Version}
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(body)
	}))
	defer srv.Close()
	base, _ := url.Parse(srv.URL)

	fetch := func(cache string) error { pin(t, a, body); return a.fetch(srv.Client(), base, nil, cache) }
	empty := func(t *testing.T, cache string) {
		t.Helper()
		if entries, _ := os.ReadDir(cache); len(entries) != 0 {
			t.Errorf("the cache holds %v", entries)
		}
	}

	unpinned := artifact{os: "plan9", arch: "386", version: Version}
	if err := unpinned.fetch(srv.Client(), base, nil, t.TempDir()); err == nil || !strings.Contains(err.Error(), "no pinned sha256") {
		t.Errorf("no pin: %v", err)
	}

	body = []byte("not a zip")
	if err := fetch(t.TempDir()); err == nil || !strings.Contains(err.Error(), "zip") {
		t.Errorf("not a zip: %v", err)
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	zw.Create("dir/")
	w, _ := zw.Create("README")
	w.Write([]byte("no binaries here"))
	zw.Close()
	body = buf.Bytes()
	if err := fetch(t.TempDir()); err == nil || !strings.Contains(err.Error(), "holds no .txz") {
		t.Errorf("no txz: %v", err)
	}

	body = jar(t, []byte("x"))
	file := filepath.Join(t.TempDir(), "a-file")
	os.WriteFile(file, nil, 0o644)
	if err := fetch(filepath.Join(file, "cache")); err == nil {
		t.Error("a cache under a file was accepted")
	}

	body = rawJar(t, 99, []byte("x"))
	cache := t.TempDir()
	if err := fetch(cache); !errors.Is(err, zip.ErrAlgorithm) {
		t.Errorf("unknown compression: %v", err)
	}
	empty(t, cache)

	body = rawJar(t, zip.Deflate, []byte("not deflate data at all"))
	cache = t.TempDir()
	if err := fetch(cache); err == nil {
		t.Error("broken deflate data was accepted")
	}
	empty(t, cache)
}

func TestGetFailures(t *testing.T) {
	if _, err := get(http.DefaultClient, "http://a b/", nil); err == nil {
		t.Error("a bad URL was asked")
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := srv.URL
	srv.Close()
	if _, err := get(http.DefaultClient, addr+"/x", nil); err == nil || !strings.HasPrefix(err.Error(), "GET "+addr+"/x: ") {
		t.Errorf("a closed server: %v", err)
	}
}

func TestCredentialFallsThrough(t *testing.T) {
	t.Setenv("NETRC", filepath.Join(t.TempDir(), "missing"))
	script := filepath.Join(t.TempDir(), "goauth")
	os.WriteFile(script, []byte("#!/bin/sh\nprintf 'https://other.example.test\\n\\nAuthorization: Bearer no\\n\\n'\n"), 0o700)
	t.Setenv("GOAUTH", " ; git ; netrc ; "+script)
	h, err := credential(target)
	if err != nil || len(h) != 0 {
		t.Fatalf("%v %v", h, err)
	}

	t.Setenv("GOAUTH", "false")
	if _, err := credential(target); err == nil || !strings.Contains(err.Error(), "GOAUTH command false") {
		t.Fatalf("a failing command: %v", err)
	}
}

func TestNetrcHeader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "netrc")
	t.Setenv("NETRC", path)
	os.WriteFile(path, []byte("machine registry.qits.example.test login a password b machine other.example.test login c password d\n"), 0o600)
	req := http.Request{Header: netrcHeader(target)}
	if user, pass, ok := req.BasicAuth(); !ok || user != "a" || pass != "b" {
		t.Errorf("first entry: %q %q %v", user, pass, ok)
	}
	if h := netrcHeader("://no-url"); h != nil {
		t.Errorf("a bad target: %v", h)
	}

	os.WriteFile(path, []byte("machine registry.qits.example.test password b\n"), 0o600)
	if h := netrcHeader(target); h != nil {
		t.Errorf("an entry without login: %v", h)
	}

	t.Setenv("NETRC", filepath.Join(t.TempDir(), "missing"))
	if h := netrcHeader(target); h != nil {
		t.Errorf("a missing file: %v", h)
	}

	home := t.TempDir()
	os.WriteFile(filepath.Join(home, ".netrc"), []byte("machine registry.qits.example.test login h password p\n"), 0o600)
	t.Setenv("NETRC", "")
	t.Setenv("HOME", home)
	req = http.Request{Header: netrcHeader(target)}
	if user, _, ok := req.BasicAuth(); !ok || user != "h" {
		t.Errorf("~/.netrc: %q %v", user, ok)
	}
	t.Setenv("HOME", "")
	if h := netrcHeader(target); h != nil {
		t.Errorf("no home: %v", h)
	}
}

// Through a node mirror the download goes over plain http to the routed
// address, under /artifacts/mirror/, and carries no credential even when
// GOAUTH answers for that address.
func TestStartDownloadsThroughANodeMirrorWithoutACredential(t *testing.T) {
	a, err := thisPlatform()
	if err != nil {
		t.Fatal(err)
	}
	body := jar(t, []byte("not an archive"))
	pin(t, a, body)
	var asked, auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		auth = append(auth, r.Header.Get("Authorization"))
		sum := sha256.Sum256(body)
		if strings.HasSuffix(r.URL.Path, ".sha256") {
			w.Write([]byte(hex.EncodeToString(sum[:]) + "\n"))
			return
		}
		w.Write(body)
	}))
	defer srv.Close()
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("QITS_DOMAIN", "example.test")
	t.Setenv("QITS_MAVEN_CENTRAL_URL", srv.URL+"/artifacts/registry/artifacts/maven/central")
	script := filepath.Join(t.TempDir(), "goauth")
	os.WriteFile(script, []byte("#!/bin/sh\nprintf '"+srv.URL+"\\n\\nAuthorization: Bearer tok\\n\\n'\n"), 0o700)
	t.Setenv("GOAUTH", script)

	if _, err := start(t.TempDir(), io.Discard); err == nil {
		t.Fatal("garbage binaries started")
	}
	want := "/artifacts/registry/artifacts/maven/central/" + a.path()
	if len(asked) != 1 || asked[0] != want {
		t.Fatalf("asked %v", asked)
	}
	for _, h := range auth {
		if h != "" {
			t.Fatalf("the node mirror got Authorization %q", h)
		}
	}
	if got, err := os.ReadFile(a.cacheFile(filepath.Join(cache, "qits-pgtest"))); err != nil || string(got) != "not an archive" {
		t.Fatalf("cache: %q %v", got, err)
	}
}

// A jar from a node mirror that is not the pinned one is refused and
// nothing is cached: the http channel cannot vouch for what it serves.
func TestATamperedJarFromANodeMirrorIsRefused(t *testing.T) {
	a, err := thisPlatform()
	if err != nil {
		t.Fatal(err)
	}
	tampered := jar(t, []byte("someone else's binaries"))
	sum := sha256.Sum256(tampered)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".sha256") { // a matching sum from the same channel changes nothing
			w.Write([]byte(hex.EncodeToString(sum[:])))
			return
		}
		w.Write(tampered)
	}))
	defer srv.Close()
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("QITS_DOMAIN", "example.test")
	t.Setenv("QITS_MAVEN_CENTRAL_URL", srv.URL+"/artifacts/registry/artifacts/maven/central")
	t.Setenv("GOAUTH", "off")
	_, err = start(t.TempDir(), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "is not the pinned "+pinnedSHA256[a.name()+"-"+a.version+".jar"]) {
		t.Fatalf("err %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(cache, "qits-pgtest")); len(entries) != 0 {
		t.Fatalf("the cache holds %v", entries)
	}
}
