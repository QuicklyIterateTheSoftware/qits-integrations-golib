package pgtest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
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

func TestTheCredentialGoesOnlyToThePlatform(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.test")
	t.Setenv("QITS_TOKEN", "tok")
	mirror, _ := url.Parse("https://mirror.qits.example.test/mirror/maven/central")
	if got := credential(mirror); got != "Bearer tok" {
		t.Fatalf("mirror: %q", got)
	}
	for _, raw := range []string{"https://repo1.maven.org/maven2", "http://mirror.qits.example.test/x", "https://qits.example.test.evil/x"} {
		u, _ := url.Parse(raw)
		if got := credential(u); got != "" {
			t.Errorf("%s got %q", raw, got)
		}
	}
}

func TestNetrcIsTheFallback(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.test")
	t.Setenv("QITS_TOKEN", "")
	path := filepath.Join(t.TempDir(), "netrc")
	os.WriteFile(path, []byte("machine registry.qits.example.test login a password b\nmachine mirror.qits.example.test\n  login oauth2\n  password secret\n"), 0o600)
	t.Setenv("NETRC", path)
	mirror, _ := url.Parse("https://mirror.qits.example.test/mirror/maven/central")
	req := http.Request{Header: http.Header{"Authorization": {credential(mirror)}}}
	if user, pass, ok := req.BasicAuth(); !ok || user != "oauth2" || pass != "secret" {
		t.Fatalf("%q %q %v", user, pass, ok)
	}
}

func TestTheFetcherServesOnlyTheBinariesWithTheCredential(t *testing.T) {
	var got *http.Request
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		w.Write([]byte("jar"))
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL + "/mirror/maven/central")
	f := httptest.NewServer(&fetcher{upstream: u, auth: "Bearer tok"})
	defer f.Close()
	res, err := http.Get(f.URL + "/io/zonky/test/postgres/x.jar")
	if err != nil || res.StatusCode != 200 || got.URL.Path != "/mirror/maven/central/io/zonky/test/postgres/x.jar" || got.Header.Get("Authorization") != "Bearer tok" {
		t.Fatalf("%v %v %+v", err, res, got)
	}
	if res, _ := http.Get(f.URL + "/org/other/x.jar"); res.StatusCode != 404 {
		t.Fatalf("other path: %d", res.StatusCode)
	}
}

func TestMavenCentralNeedsADomainOrAURL(t *testing.T) {
	t.Setenv("QITS_MAVEN_CENTRAL_URL", "")
	t.Setenv("QITS_DOMAIN", "")
	if _, err := mavenCentral(); err == nil {
		t.Fatal("no error without QITS_DOMAIN")
	}
	t.Setenv("QITS_DOMAIN", "example.test")
	if u, _ := mavenCentral(); u.String() != "https://mirror.qits.example.test/mirror/maven/central" {
		t.Fatal(u)
	}
}
