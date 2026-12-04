// Package pgtest starts an embedded Postgres for a test package, as the Java
// services' tests start zonky's: the same binaries (io.zonky.test.postgres,
// the same major version), fetched from Maven Central through qits-mirror.
// A test that cannot have its database fails; it never skips.
//
//	func TestMain(m *testing.M) { os.Exit(pgtest.Run(m)) }
//
//	func TestSomething(t *testing.T) {
//		dsn := pgtest.DSN(t)
//		…
//	}
package pgtest

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
)

// Version is the Postgres the Java services' embedded Postgres uses
// (zonky.postgres-binaries.version in their poms). Change both together.
const Version = "18.6.0"

var (
	mu       sync.Mutex
	inRun    bool
	current  *server
	startErr error
)

type server struct {
	pg  *embeddedpostgres.EmbeddedPostgres
	dsn string
	dir string
}

// Run runs the package's tests and then stops its Postgres, if one was
// started. Call it from TestMain: os.Exit(pgtest.Run(m)).
func Run(m *testing.M) int {
	mu.Lock()
	inRun = true
	mu.Unlock()
	code := m.Run()
	mu.Lock()
	defer mu.Unlock()
	if current != nil {
		if err := current.stop(); err != nil {
			fmt.Fprintln(os.Stderr, "pgtest:", err)
			if code == 0 {
				code = 1
			}
		}
		current = nil
	}
	return code
}

// DSN returns the connection string of the package's Postgres (user,
// password and database postgres), starting it on first use. It fails t when
// Postgres cannot start, and when Run is not in TestMain, because the server
// would then outlive the tests.
func DSN(t testing.TB) string {
	t.Helper()
	mu.Lock()
	defer mu.Unlock()
	if !inRun {
		t.Fatal("pgtest: call os.Exit(pgtest.Run(m)) from TestMain, so the server stops with the tests")
	}
	if current == nil && startErr == nil {
		var logs io.Writer = io.Discard
		if testing.Verbose() {
			logs = os.Stderr
		}
		current, startErr = start(logs)
	}
	if startErr != nil {
		t.Fatalf("pgtest: no Postgres for this test: %v", startErr)
	}
	return current.dsn
}

func start(logs io.Writer) (*server, error) {
	upstream, err := mavenCentral()
	if err != nil {
		return nil, err
	}
	proxy := httptest.NewServer(&fetcher{upstream: upstream, auth: credential(upstream)})
	defer proxy.Close()

	var last error
	for attempt := 0; attempt < 3; attempt++ {
		port, err := freePort()
		if err != nil {
			return nil, err
		}
		dir, err := os.MkdirTemp("", "pgtest-")
		if err != nil {
			return nil, err
		}
		pg := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
			Version(embeddedpostgres.PostgresVersion(Version)).
			Port(uint32(port)).
			RuntimePath(filepath.Join(dir, "runtime")).
			DataPath(filepath.Join(dir, "data")).
			BinariesPath(filepath.Join(dir, "binaries")).
			BinaryRepositoryURL(proxy.URL).
			StartTimeout(60 * time.Second).
			Logger(logs))
		if last = pg.Start(); last == nil {
			return &server{
				pg:  pg,
				dsn: fmt.Sprintf("postgres://postgres:postgres@127.0.0.1:%d/postgres?sslmode=disable", port),
				dir: dir,
			}, nil
		}
		_ = os.RemoveAll(dir)
	}
	return nil, last
}

func (s *server) stop() error {
	err := s.pg.Stop()
	if rmErr := os.RemoveAll(s.dir); err == nil {
		err = rmErr
	}
	return err
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// mavenCentral is where the binaries come from: QITS_MAVEN_CENTRAL_URL (the
// Java steps' variable), else qits-mirror's Maven Central under QITS_DOMAIN.
func mavenCentral() (*url.URL, error) {
	raw := strings.TrimSpace(os.Getenv("QITS_MAVEN_CENTRAL_URL"))
	if raw == "" {
		domain := strings.TrimSpace(os.Getenv("QITS_DOMAIN"))
		if domain == "" {
			return nil, errors.New("QITS_DOMAIN is not set: the Postgres binaries come from Maven Central through qits-mirror")
		}
		raw = "https://mirror.qits." + domain + "/mirror/maven/central"
	}
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Host == "" {
		return nil, errors.New("QITS_MAVEN_CENTRAL_URL is not an absolute URL")
	}
	return u, nil
}

// platformHost reports a host the platform credential may go to: https
// under qits.$QITS_DOMAIN.
func platformHost(u *url.URL) bool {
	domain := strings.TrimSpace(os.Getenv("QITS_DOMAIN"))
	return domain != "" && u.Scheme == "https" && strings.HasSuffix(u.Hostname(), ".qits."+domain)
}

// credential is the Authorization value for upstream: the run's QITS_TOKEN
// as a bearer, else the netrc entry for its host (what go itself uses for
// GOPROXY), else none. It is never sent to a host outside the platform.
func credential(upstream *url.URL) string {
	if !platformHost(upstream) {
		return ""
	}
	if token := strings.TrimSpace(os.Getenv("QITS_TOKEN")); token != "" {
		return "Bearer " + token
	}
	login, password, ok := netrc(upstream.Hostname())
	if !ok {
		return ""
	}
	req := http.Request{Header: http.Header{}}
	req.SetBasicAuth(login, password)
	return req.Header.Get("Authorization")
}

func netrc(host string) (login, password string, ok bool) {
	path := os.Getenv("NETRC")
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", false
		}
		path = filepath.Join(home, ".netrc")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", "", false
	}
	defer f.Close()
	var words []string
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		words = append(words, strings.Fields(scan.Text())...)
	}
	match := false
	for i := 0; i+1 < len(words); i += 2 {
		switch words[i] {
		case "machine":
			if match && login != "" {
				return login, password, true
			}
			match, login, password = words[i+1] == host, "", ""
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
	return login, password, match && login != ""
}

// fetcher serves the library's plain GETs from upstream, with the
// credential. The library sends no credential of its own, and the mirror
// answers 401 without one.
type fetcher struct {
	upstream *url.URL
	auth     string
}

var client = &http.Client{
	Timeout: 5 * time.Minute,
	// Never carry the credential to another host.
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Host != via[0].URL.Host {
			return http.ErrUseLastResponse
		}
		return nil
	},
}

func (f *fetcher) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/io/zonky/test/postgres/") {
		http.NotFound(w, r)
		return
	}
	target := *f.upstream
	target.Path = f.upstream.Path + r.URL.Path
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target.String(), nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if f.auth != "" {
		req.Header.Set("Authorization", f.auth)
	}
	res, err := client.Do(req)
	if err != nil {
		http.Error(w, "upstream unreachable", http.StatusBadGateway)
		return
	}
	defer res.Body.Close()
	if res.ContentLength >= 0 {
		w.Header().Set("Content-Length", fmt.Sprint(res.ContentLength))
	}
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, res.Body)
}
