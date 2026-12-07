package pgtest

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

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
	// One server per package: a second call answers the same one.
	if DSN(t) != DSN(t) {
		t.Fatal("two servers")
	}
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

// The download asks for exactly the artifact's two URLs, with the
// credential, and caches the verified .txz where the library looks.
func TestFetchDownloadsVerifiesAndCaches(t *testing.T) {
	a := artifact{os: "linux", arch: "amd64", version: "18.6.0"}
	body := jar(t, []byte("the binaries"))
	sum := sha256.Sum256(body)
	var paths []string
	var auth atomic.Value
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		auth.Store(r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/mirror/maven/central/" + a.path():
			w.Write(body)
		case "/mirror/maven/central/" + a.path() + ".sha256":
			w.Write([]byte(hex.EncodeToString(sum[:])))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	base, _ := url.Parse(srv.URL + "/mirror/maven/central")
	cache := t.TempDir()
	if err := a.fetch(srv.Client(), base, http.Header{"Authorization": {"Bearer tok"}}, cache); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/mirror/maven/central/io/zonky/test/postgres/embedded-postgres-binaries-linux-amd64/18.6.0/embedded-postgres-binaries-linux-amd64-18.6.0.jar",
		"/mirror/maven/central/io/zonky/test/postgres/embedded-postgres-binaries-linux-amd64/18.6.0/embedded-postgres-binaries-linux-amd64-18.6.0.jar.sha256",
	}
	if strings.Join(paths, " ") != strings.Join(want, " ") || auth.Load() != "Bearer tok" {
		t.Fatalf("%v %v", paths, auth.Load())
	}
	got, err := os.ReadFile(filepath.Join(cache, "embedded-postgres-binaries-linux-amd64-18.6.0.txz"))
	if err != nil || string(got) != "the binaries" {
		t.Fatalf("%q %v", got, err)
	}
	if entries, _ := os.ReadDir(cache); len(entries) != 1 {
		t.Fatalf("cache holds %v", entries)
	}

	// A jar whose sum does not match leaves nothing in the cache.
	sum = [32]byte{}
	other := t.TempDir()
	if err := a.fetch(srv.Client(), base, nil, other); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("bad sum: %v", err)
	}
	if entries, _ := os.ReadDir(other); len(entries) != 0 {
		t.Fatalf("cache holds %v", entries)
	}
}

func TestTheMirrorMustBeAPlatformHostOrANodeMirror(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.test")
	t.Setenv("QITS_MAVEN_CENTRAL_URL", "")
	if u, platform, err := mavenCentral(); err != nil || !platform || u.String() != "https://mirror.qits.example.test/mirror/maven/central" {
		t.Fatal(u, platform, err)
	}
	for raw, want := range map[string]string{
		"https://mirror.qits.example.test/mirror/maven/central/":         "https://mirror.qits.example.test/mirror/maven/central",
		"http://10.0.3.1:47380/artifacts/mirror/mirror/maven/central":    "http://10.0.3.1:47380/artifacts/mirror/mirror/maven/central",
		"http://172.17.0.1:47380/artifacts/mirror/mirror/maven/central/": "http://172.17.0.1:47380/artifacts/mirror/mirror/maven/central",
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
		"http://10.0.3.1/artifacts/mirror/mirror/maven/central",      // no port
		"http://10.0.3.1:0/artifacts/mirror/x",                       // port 0
		"http://10.0.3.1:99999/artifacts/mirror/x",                   // port out of range
		"http://gateway:47380/artifacts/mirror/mirror/maven/central", // a name, not an address
		"http://[::1]:47380/artifacts/mirror/mirror/maven/central",   // IPv6
		"http://[::ffff:10.0.3.1]:47380/artifacts/mirror/mirror/maven/central",
		"https://10.0.3.1:47380/artifacts/mirror/mirror/maven/central",     // https to an address: not the platform
		"http://10.0.3.1:47380/artifacts/registry/artifacts/maven/maven",   // not the mirror part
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
		} else if !strings.Contains(err.Error(), "https address under qits.$QITS_DOMAIN") || !strings.Contains(err.Error(), "http://<IPv4>:<port>/artifacts/mirror/<path>") {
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
	os.WriteFile(script, []byte("#!/bin/sh\nprintf 'http://10.0.3.1:47380\\nhttps://mirror.qits.example.test\\n\\nAuthorization: Bearer tok\\n\\n'\n"), 0o700)
	netrc := filepath.Join(dir, "netrc")
	os.WriteFile(netrc, []byte("machine 10.0.3.1 login oauth2 password secret\nmachine mirror.qits.example.test login oauth2 password secret\n"), 0o600)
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

const target = "https://mirror.qits.example.test/mirror/maven/central/io/zonky/x.jar"

func TestGOAUTHCommandIsAskedAsGoAsksIt(t *testing.T) {
	// CI's /tmp/qits-goauth, in shape.
	script := filepath.Join(t.TempDir(), "goauth")
	os.WriteFile(script, []byte("#!/bin/sh\nprintf 'https://registry.qits.example.test\\nhttps://mirror.qits.example.test\\n\\nAuthorization: Bearer tok\\n\\n'\n"), 0o700)
	t.Setenv("GOAUTH", script)
	h, err := credential(target)
	if err != nil || h.Get("Authorization") != "Bearer tok" {
		t.Fatalf("%v %v", h, err)
	}
	if h, _ := credential("https://mirror.qits.example.test.evil/x"); h.Get("Authorization") != "" {
		t.Fatalf("another host got %v", h)
	}
}

func TestGOAUTHNetrcIsTheDefault(t *testing.T) {
	t.Setenv("GOAUTH", "") // restored after the test
	os.Unsetenv("GOAUTH")
	path := filepath.Join(t.TempDir(), "netrc")
	os.WriteFile(path, []byte("machine registry.qits.example.test login a password b\nmachine mirror.qits.example.test\n  login oauth2\n  password secret\n"), 0o600)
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
