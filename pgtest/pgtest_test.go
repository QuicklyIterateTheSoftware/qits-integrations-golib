package pgtest

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestMain(m *testing.M) { os.Exit(Run(m)) }

func TestDSNIsAWorkingPostgresOfTheJavaMajor(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var version string
	if err := conn.QueryRow(ctx, "SHOW server_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if major := strings.SplitN(Version, ".", 2)[0]; !strings.HasPrefix(version, major+".") {
		t.Fatalf("server %s, want major %s", version, major)
	}
	// One database per process: a second call answers the same one.
	if DSN(t) != DSN(t) {
		t.Fatal("two databases")
	}
}

// pin makes body the pinned jar of a for this test.
func pin(t *testing.T, a artifact, body []byte) {
	t.Helper()
	file := a.name() + "-" + a.version + ".jar"
	saved, had := pinnedSHA256[file]
	sum := sha256.Sum256(body)
	pinnedSHA256[file] = hex.EncodeToString(sum[:])
	t.Cleanup(func() {
		if had {
			pinnedSHA256[file] = saved
		} else {
			delete(pinnedSHA256, file)
		}
	})
}

func jar(t *testing.T, txz []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("META-INF/MANIFEST.MF")
	w.Write([]byte("x"))
	w, _ = zw.Create("postgres-linux-x86_64.txz")
	w.Write(txz)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// The download asks for exactly the artifact's jar, with the credential,
// and caches the .txz where the library looks once the jar matches its pin.
func TestFetchDownloadsVerifiesAndCaches(t *testing.T) {
	a := artifact{os: "linux", arch: "amd64", version: "18.6.0"}
	body := jar(t, []byte("the binaries"))
	pin(t, a, body)
	var paths []string
	var auth atomic.Value
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		auth.Store(r.Header.Get("Authorization"))
		if r.URL.Path == "/artifacts/maven/central/"+a.path() {
			w.Write(body)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	base, _ := url.Parse(srv.URL + "/artifacts/maven/central")
	cache := t.TempDir()
	if err := a.fetch(srv.Client(), base, http.Header{"Authorization": {"Bearer tok"}}, cache); err != nil {
		t.Fatal(err)
	}
	want := "/artifacts/maven/central/io/zonky/test/postgres/embedded-postgres-binaries-linux-amd64/18.6.0/embedded-postgres-binaries-linux-amd64-18.6.0.jar"
	if strings.Join(paths, " ") != want || auth.Load() != "Bearer tok" {
		t.Fatalf("%v %v", paths, auth.Load())
	}
	got, err := os.ReadFile(filepath.Join(cache, "embedded-postgres-binaries-linux-amd64-18.6.0.txz"))
	if err != nil || string(got) != "the binaries" {
		t.Fatalf("%q %v", got, err)
	}
	if entries, _ := os.ReadDir(cache); len(entries) != 1 {
		t.Fatalf("cache holds %v", entries)
	}

	// A jar that is not the pinned one leaves nothing in the cache.
	body = jar(t, []byte("other binaries"))
	other := t.TempDir()
	if err := a.fetch(srv.Client(), base, nil, other); err == nil || !strings.Contains(err.Error(), "is not the pinned") {
		t.Fatalf("bad sum: %v", err)
	}
	if entries, _ := os.ReadDir(other); len(entries) != 0 {
		t.Fatalf("cache holds %v", entries)
	}
}

// Every jar thisPlatform can name has a pinned sum, and nothing else does.
func TestEveryPlatformJarIsPinned(t *testing.T) {
	want := map[string]bool{}
	for _, goos := range []string{"linux", "darwin"} {
		for _, goarch := range []string{"amd64", "arm64"} {
			for _, alpine := range []bool{false, true} {
				a, err := platform(goos, goarch, alpine)
				if err != nil {
					t.Fatal(err)
				}
				want[a.name()+"-"+a.version+".jar"] = true
			}
		}
	}
	for file := range want {
		if sum := pinnedSHA256[file]; len(sum) != 64 {
			t.Errorf("%s: pinned %q", file, sum)
		}
	}
	if len(pinnedSHA256) != len(want) {
		t.Errorf("pinned %d jars, the platforms name %d", len(pinnedSHA256), len(want))
	}
}

func TestTheMirrorMustBeAPlatformHostOrANodeMirror(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.test")
	t.Setenv("QITS_MAVEN_CENTRAL_URL", "")
	if u, platform, err := mavenCentral(); err != nil || !platform || u.String() != "https://registry.qits.example.test/artifacts/maven/central" {
		t.Fatal(u, platform, err)
	}
	for raw, want := range map[string]string{
		"https://registry.qits.example.test/artifacts/maven/central/":    "https://registry.qits.example.test/artifacts/maven/central",
		"http://10.0.3.1:47380/artifacts/registry/artifacts/maven/central":    "http://10.0.3.1:47380/artifacts/registry/artifacts/maven/central",
		"http://172.17.0.1:47380/artifacts/registry/artifacts/maven/central/": "http://172.17.0.1:47380/artifacts/registry/artifacts/maven/central",
		"http://10.0.3.1:47380/artifacts/mirror/mirror/maven/central":         "http://10.0.3.1:47380/artifacts/mirror/mirror/maven/central",
		"http://172.17.0.1:47380/artifacts/mirror/mirror/maven/central/":      "http://172.17.0.1:47380/artifacts/mirror/mirror/maven/central",
		"http://192.168.1.2:47380/artifacts/mirror/mirror/maven/central":      "http://192.168.1.2:47380/artifacts/mirror/mirror/maven/central",
		"http://127.0.0.1:47380/artifacts/mirror/mirror/maven/central":        "http://127.0.0.1:47380/artifacts/mirror/mirror/maven/central",
		"http://169.254.1.1:47380/artifacts/mirror/mirror/maven/central":      "http://169.254.1.1:47380/artifacts/mirror/mirror/maven/central",
	} {
		t.Setenv("QITS_MAVEN_CENTRAL_URL", raw)
		u, platform, err := mavenCentral()
		if err != nil || u.String() != want || platform != strings.HasPrefix(raw, "https://") {
			t.Errorf("%s: %v %v %v", raw, u, platform, err)
		}
	}
	for _, raw := range []string{
		"https://repo1.maven.org/maven2", "http://mirror.qits.example.test/x", "https://qits.example.test.evil/x",
		"https://u:p@mirror.qits.example.test/x", "https://mirror.qits.example.test/x?q=1", "https://mirror.qits.example.test/x#f",
		// node mirror look-alikes
		"http://10.0.3.1/artifacts/mirror/mirror/maven/central",         // no port
		"http://10.0.3.1:0/artifacts/mirror/x",                          // port 0
		"http://10.0.3.1:99999/artifacts/mirror/x",                      // port out of range
		"http://gateway:47380/artifacts/mirror/mirror/maven/central",    // a name, not an address
		"http://8.8.8.8:47380/artifacts/mirror/mirror/maven/central",    // a public address
		"http://100.96.0.1:47380/artifacts/mirror/mirror/maven/central", // shared address space, not private
		"http://0.0.0.0:47380/artifacts/mirror/mirror/maven/central",    // unspecified
		"http://[::1]:47380/artifacts/mirror/mirror/maven/central",      // IPv6
		"http://[::ffff:10.0.3.1]:47380/artifacts/mirror/mirror/maven/central",
		"https://10.0.3.1:47380/artifacts/mirror/mirror/maven/central",     // https to an address: not the platform
		"http://10.0.3.1:47380/artifacts/registry",                         // no path after it
		"http://10.0.3.1:47380/artifacts/other/artifacts/maven/maven",      // not an artifacts prefix
		"http://10.0.3.1:47380/artifacts/mirror",                           // no path after it
		"http://10.0.3.1:47380/artifacts/mirror/../registry/x",             // not clean
		"http://10.0.3.1:47380/artifacts/mirror/a%2Fb",                     // encoded
		"http://u:p@10.0.3.1:47380/artifacts/mirror/mirror/maven/central",  // user information
		"http://10.0.3.1:47380/artifacts/mirror/mirror/maven/central?x=1",  // query
		"http://10.0.3.1:47380/artifacts/mirror/mirror/maven/central?",     // empty query
		"http://10.0.3.1:47380/artifacts/mirror/mirror/maven/central#frag", // fragment
		"ftp://10.0.3.1:47380/artifacts/mirror/x",
		"http:10.0.3.1:47380/artifacts/mirror/x",
	} {
		t.Setenv("QITS_MAVEN_CENTRAL_URL", raw)
		_, _, err := mavenCentral()
		if err == nil {
			t.Errorf("%s accepted", raw)
		} else if !strings.Contains(err.Error(), "https address under qits.$QITS_DOMAIN") || !strings.Contains(err.Error(), "http://<IPv4>:<port>/artifacts/(registry|mirror)/<path>") {
			t.Errorf("%s: the error does not name both forms: %v", raw, err)
		}
	}
	t.Setenv("QITS_DOMAIN", "")
	if _, _, err := mavenCentral(); err == nil {
		t.Fatal("no error without QITS_DOMAIN")
	}
}

// A node mirror gets no credential, whatever GOAUTH or a netrc would answer
// for it; the platform's mirror still gets the platform's.
func TestTheNodeMirrorGetsNoCredential(t *testing.T) {
	a := artifact{os: "linux", arch: "amd64", version: "18.6.0"}
	t.Setenv("QITS_DOMAIN", "example.test")
	dir := t.TempDir()
	script := filepath.Join(dir, "goauth")
	os.WriteFile(script, []byte("#!/bin/sh\nprintf 'http://10.0.3.1:47380\\nhttps://registry.qits.example.test\\n\\nAuthorization: Bearer tok\\n\\n'\n"), 0o700)
	netrc := filepath.Join(dir, "netrc")
	os.WriteFile(netrc, []byte("machine 10.0.3.1 login oauth2 password secret\nmachine registry.qits.example.test login oauth2 password secret\n"), 0o600)
	t.Setenv("NETRC", netrc)
	node := "http://10.0.3.1:47380/artifacts/mirror/mirror/maven/central"
	for _, goauth := range []string{script, "netrc", script + ";netrc", "netrc;" + script} {
		t.Setenv("GOAUTH", goauth)
		t.Setenv("QITS_MAVEN_CENTRAL_URL", node)
		base, header, err := source(a)
		if err != nil || base.String() != node || len(header) != 0 {
			t.Errorf("GOAUTH %q, node mirror: %v %v %v", goauth, base, header, err)
		}
		// credential itself answers nothing for an http target either.
		if h, err := credential(node + "/" + a.path()); err != nil || len(h) != 0 {
			t.Errorf("GOAUTH %q, credential for http: %v %v", goauth, h, err)
		}
		t.Setenv("QITS_MAVEN_CENTRAL_URL", "")
		if _, header, err := source(a); err != nil || header.Get("Authorization") == "" {
			t.Errorf("GOAUTH %q, platform mirror: %v %v", goauth, header, err)
		}
	}
	t.Setenv("QITS_MAVEN_CENTRAL_URL", "http://example.org/x")
	if _, _, err := source(a); err == nil {
		t.Fatal("source took a refused address")
	}
	t.Setenv("QITS_MAVEN_CENTRAL_URL", "")
	t.Setenv("GOAUTH", filepath.Join(dir, "no-such-command"))
	if _, _, err := source(a); err == nil || !strings.Contains(err.Error(), "GOAUTH command") {
		t.Fatalf("a failing GOAUTH: %v", err)
	}
}

const target = "https://registry.qits.example.test/artifacts/maven/central/io/zonky/x.jar"

func TestGOAUTHCommandIsAskedAsGoAsksIt(t *testing.T) {
	// CI's /tmp/qits-goauth, in shape.
	script := filepath.Join(t.TempDir(), "goauth")
	os.WriteFile(script, []byte("#!/bin/sh\nprintf 'https://registry.qits.example.test\\nhttps://registry.qits.example.test\\n\\nAuthorization: Bearer tok\\n\\n'\n"), 0o700)
	t.Setenv("GOAUTH", script)
	h, err := credential(target)
	if err != nil || h.Get("Authorization") != "Bearer tok" {
		t.Fatalf("%v %v", h, err)
	}
	if h, _ := credential("https://registry.qits.example.test.evil/x"); h.Get("Authorization") != "" {
		t.Fatalf("another host got %v", h)
	}
}

func TestGOAUTHNetrcIsTheDefault(t *testing.T) {
	t.Setenv("GOAUTH", "") // restored after the test
	os.Unsetenv("GOAUTH")
	path := filepath.Join(t.TempDir(), "netrc")
	os.WriteFile(path, []byte("machine other.qits.example.test login a password b\nmachine registry.qits.example.test\n  login oauth2\n  password secret\n"), 0o600)
	t.Setenv("NETRC", path)
	h, err := credential(target)
	req := http.Request{Header: h}
	if user, pass, ok := req.BasicAuth(); err != nil || !ok || user != "oauth2" || pass != "secret" {
		t.Fatalf("%q %q %v %v", user, pass, ok, err)
	}
	t.Setenv("GOAUTH", "off")
	if h, _ := credential(target); len(h) != 0 {
		t.Fatalf("off sent %v", h)
	}
}

// takePortOnceInitdbRan takes 127.0.0.1:port, and only that address, once the
// data directory under dir holds a PG_VERSION: after the library's own
// port check, before Postgres binds. It takes it as qargs-rr-30's thief did
// (qits-4070): as the local end of an outgoing connection, so nothing listens
// there. Postgres then started on ::1 alone, the library's health check
// passed over ::1, and the tests were refused on 127.0.0.1. Closing what it
// returns frees the port.
func takePortOnceInitdbRan(t *testing.T, dir string, port int) <-chan io.Closer {
	t.Helper()
	peer, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	taken := make(chan io.Closer, 1)
	go func() {
		deadline := time.Now().Add(time.Minute)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(filepath.Join(chooseData(dir), "PG_VERSION")); err == nil {
				d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}}
				conn, err := d.Dial("tcp", peer.Addr().String())
				if err != nil {
					t.Errorf("taking 127.0.0.1:%d: %v", port, err)
					taken <- peer
					return
				}
				taken <- closers{conn, peer}
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Error("no pgtest data directory appeared")
		taken <- peer
	}()
	return taken
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	return names
}

type closers []io.Closer

func (cs closers) Close() error {
	for _, c := range cs {
		c.Close()
	}
	return nil
}

// A port another process takes between the pick and the start is not kept:
// start takes a new port, and the DSN it returns answers.
func TestStartLeavesAPortTakenBeforePostgresBinds(t *testing.T) {
	dir := t.TempDir()
	stolen, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	var picks atomic.Int32
	saved := pickPort
	pickPort = func() (int, error) {
		if picks.Add(1) == 1 {
			return stolen, nil
		}
		return freePort()
	}
	t.Cleanup(func() { pickPort = saved })
	taken := takePortOnceInitdbRan(t, dir, stolen)

	var logs bytes.Buffer
	s, err := start(dir, &logs)
	defer (<-taken).Close()
	if err != nil {
		t.Fatal(err)
	}
	defer stopServer(dir)
	if picks.Load() != 2 {
		t.Fatalf("%d ports picked, want 2", picks.Load())
	}
	// The first attempt failed in Postgres itself, at once, and on no
	// other address: not after a health check gave up on it.
	if !strings.Contains(logs.String(), "could not create any TCP/IP sockets") || strings.Contains(logs.String(), "IPv6") {
		t.Fatalf("the taken port did not fail Postgres's start:\n%s", logs.String())
	}
	if s.port == stolen {
		t.Fatalf("the server took the taken port %d", stolen)
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, s.admin)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close(ctx)
	// The first attempt left nothing behind.
	for _, entry := range dirNames(t, dir) {
		if entry != "runtime" && entry != "binaries" && filepath.Join(dir, entry) != s.data {
			t.Errorf("the server directory holds %s", entry)
		}
	}
}

// When every port start picks is taken, start fails; it never returns a
// server the DSN cannot reach.
func TestStartFailsWhenEveryPortIsTaken(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var picks atomic.Int32
	saved := pickPort
	pickPort = func() (int, error) { picks.Add(1); return l.Addr().(*net.TCPAddr).Port, nil }
	t.Cleanup(func() { pickPort = saved })
	dir := t.TempDir()
	if _, err := start(dir, io.Discard); err == nil {
		stopServer(dir)
		t.Fatal("started on a taken port")
	}
	if picks.Load() != attempts {
		t.Fatalf("%d ports picked, want %d", picks.Load(), attempts)
	}
}

// reachable refuses a DSN nothing answers, and a DSN that reaches a
// Postgres other than the server's own: another instance, or another data
// directory.
func TestReachableChecksTheServerIsItsOwn(t *testing.T) {
	refused, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(t.TempDir(), t.TempDir(), refused, "x")
	s.admin += "&connect_timeout=5"
	if err := s.reachable(); err == nil || !strings.Contains(err.Error(), "does not answer its DSN") {
		t.Fatal(err)
	}
	AdminDSN(t)
	mu.Lock()
	own := *current
	mu.Unlock()
	if err := own.reachable(); err != nil {
		t.Fatal(err)
	}
	other := own
	other.instance = "another"
	if err := other.reachable(); err == nil || !strings.Contains(err.Error(), `instance "`+own.instance+`", not "another"`) {
		t.Fatal(err)
	}
	other = own
	other.data = t.TempDir()
	if err := other.reachable(); err == nil || !strings.Contains(err.Error(), "reaches another Postgres, with data directory") {
		t.Fatal(err)
	}
}
