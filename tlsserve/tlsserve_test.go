package tlsserve

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writePair writes a self-signed certificate for *.qits.example.test with
// serial into dir, through a temporary name and a rename, as a deployer
// would swap it.
func writePair(t *testing.T, dir string, serial int64) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "*.qits.example.test"},
		DNSNames:     []string{"*.qits.example.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalPKCS8PrivateKey(key)
	for name, block := range map[string]*pem.Block{
		"tls.crt": {Type: "CERTIFICATE", Bytes: der},
		"tls.key": {Type: "PRIVATE KEY", Bytes: kd},
	} {
		tmp := filepath.Join(dir, name+".tmp")
		if err := os.WriteFile(tmp, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
}

type server struct {
	tlsAddr, plainAddr string
	done               chan error
	cancel             context.CancelFunc
}

func start(t *testing.T, opts Options) *server {
	t.Helper()
	tl, _ := net.Listen("tcp", "127.0.0.1:0")
	pl, _ := net.Listen("tcp", "127.0.0.1:0")
	opts.TLSListener, opts.PlainListener = tl, pl
	if opts.ShutdownDelay == 0 {
		opts.ShutdownDelay = -1
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &server{tlsAddr: tl.Addr().String(), plainAddr: pl.Addr().String(), done: make(chan error, 1), cancel: cancel}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto+" "+r.URL.Path)
	})
	go func() { s.done <- Serve(ctx, h, opts) }()
	t.Cleanup(func() {
		cancel()
		if err := <-s.done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return s
}

// handshake returns the serial the server presents and the negotiated protocol.
func handshake(t *testing.T, addr string) (string, string) {
	t.Helper()
	c, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true, ServerName: "ci.qits.example.test", NextProtos: []string{"h2", "http/1.1"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	st := c.ConnectionState()
	return st.PeerCertificates[0].SerialNumber.String(), st.NegotiatedProtocol
}

func get(t *testing.T, url, host string) (int, string) {
	t.Helper()
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	defer tr.CloseIdleConnections()
	req, _ := http.NewRequest("GET", url, nil)
	if host != "" {
		req.Host = host
	}
	res, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func TestACertificateSwapIsServedWithoutARestart(t *testing.T) {
	dir := t.TempDir()
	writePair(t, dir, 1)
	src, err := FileSource(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		t.Fatal(err)
	}
	src.Every = 10 * time.Millisecond
	s := start(t, Options{Source: src})
	if serial, proto := handshake(t, s.tlsAddr); serial != "1" || proto != "h2" {
		t.Fatalf("serial %s, protocol %q", serial, proto)
	}
	writePair(t, dir, 2)
	deadline := time.Now().Add(5 * time.Second)
	for {
		serial, _ := handshake(t, s.tlsAddr)
		if serial == "2" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still serial %s after the swap", serial)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestASymlinkSwapWithEqualSizeAndTimeIsSeen writes the edges' layout,
// current -> versions/<gen>/ holding lets-encrypt.crt and .key, and moves
// current to a new generation whose files have the same size and
// modification time as the old ones.
func TestASymlinkSwapWithEqualSizeAndTimeIsSeen(t *testing.T) {
	root := t.TempDir()
	stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
	gens := []string{filepath.Join(root, "versions", "1"), filepath.Join(root, "versions", "2")}
	for i, dir := range gens {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		writePair(t, dir, int64(i+1))
		for _, n := range []string{"tls.crt", "tls.key"} {
			if err := os.Rename(filepath.Join(dir, n), filepath.Join(dir, "lets-encrypt"+filepath.Ext(n))); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Pad each pair of files to the same size (PEM ignores trailing lines).
	for _, n := range []string{"lets-encrypt.crt", "lets-encrypt.key"} {
		a, _ := os.ReadFile(filepath.Join(gens[0], n))
		b, _ := os.ReadFile(filepath.Join(gens[1], n))
		size := max(len(a), len(b))
		for i, raw := range [][]byte{a, b} {
			raw = append(raw, []byte(strings.Repeat("\n", size-len(raw)))...)
			if err := os.WriteFile(filepath.Join(gens[i], n), raw, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(filepath.Join(gens[i], n), stamp, stamp); err != nil {
				t.Fatal(err)
			}
		}
	}
	point := func(gen string) {
		tmp := filepath.Join(root, "current.tmp")
		if err := os.Symlink(filepath.Join("versions", gen), tmp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, filepath.Join(root, "current")); err != nil {
			t.Fatal(err)
		}
	}
	point("1")
	src, err := FileSource(filepath.Join(root, "current", "lets-encrypt.crt"), filepath.Join(root, "current", "lets-encrypt.key"))
	if err != nil {
		t.Fatal(err)
	}
	point("2")
	if changed, err := src.Reload(); err != nil || !changed {
		t.Fatalf("the swap was missed: changed=%v err=%v", changed, err)
	}
	if c, _ := src.GetCertificate(nil); c.Leaf.SerialNumber.Int64() != 2 {
		t.Fatalf("serial %v", c.Leaf.SerialNumber)
	}
	if changed, _ := src.Reload(); changed {
		t.Fatal("reloaded with nothing changed")
	}
}

func TestABrokenPairKeepsTheOneHeld(t *testing.T) {
	dir := t.TempDir()
	writePair(t, dir, 7)
	src, err := FileSource(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.key"), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := src.Reload(); err == nil {
		t.Fatal("a broken key loaded")
	}
	c, _ := src.GetCertificate(nil)
	if c.Leaf.SerialNumber.Int64() != 7 {
		t.Fatalf("held serial %v", c.Leaf.SerialNumber)
	}
}

func TestAForeignHostIsMisdirected(t *testing.T) {
	dir := t.TempDir()
	writePair(t, dir, 1)
	src, _ := FileSource(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	s := start(t, Options{Source: src, Hosts: []string{"ci.qits.example.test"}})
	if code, _ := get(t, "https://"+s.tlsAddr+"/x", "ci.qits.example.test"); code != 200 {
		t.Fatalf("own host: %d", code)
	}
	if code, _ := get(t, "https://"+s.tlsAddr+"/x", "ci.qits.example.test:443"); code != 200 {
		t.Fatalf("own host with port: %d", code)
	}
	if code, _ := get(t, "https://"+s.tlsAddr+"/x", "projects.qits.example.test"); code != http.StatusMisdirectedRequest {
		t.Fatalf("foreign host: %d", code)
	}
}

func TestServedHostsComeFromTheEnvironment(t *testing.T) {
	t.Setenv("QITS_SERVED_HOSTS", "ci.qits.example.test, CI.other.test")
	got := hosts(nil)
	if len(got) != 2 || !got["ci.qits.example.test"] || !got["ci.other.test"] {
		t.Fatalf("hosts = %v", got)
	}
	t.Setenv("QITS_SERVED_HOSTS", "")
	if got := hosts(nil); len(got) != 0 {
		t.Fatalf("hosts = %v", got)
	}
}

func TestThePlainPortServesEverythingWhileTheEdgeRoutes(t *testing.T) {
	s := start(t, Options{})
	if code, body := get(t, "http://"+s.plainAddr+"/githost/api/x", ""); code != 200 || body != "HTTP/1.1 /githost/api/x" {
		t.Fatalf("%d %s", code, body)
	}
}

func TestThePlainPortServesHealthOnlyWhenDirect(t *testing.T) {
	s := start(t, Options{Ingress: IngressDirect, HealthPaths: []string{"/q/health/ready", "/githost/q/health/live"}})
	for path, want := range map[string]int{
		"/q/health/ready": 200, "/githost/q/health/live": 200,
		"/q/health": 404, "/githost/api/x": 404, "/q/metrics": 404,
		// spellings of another path that a pattern or prefix match would pass
		"/api/x/q/health/ready":           404,
		"/q/health/ready/../../secret":    404,
		"/q/health/ready/x":               404,
		"/q/health/ready/":                404,
		"//q/health/ready":                404,
		"/./q/health/ready":               404,
		"/q/health%2Fready":               404,
		"/githost/q/health/live%2F..%2Fx": 404,
	} {
		if code, _ := get(t, "http://"+s.plainAddr+path, ""); code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
	}
}

func TestDirectWithNoHealthPathsServesNothing(t *testing.T) {
	s := start(t, Options{Ingress: IngressDirect})
	if code, _ := get(t, "http://"+s.plainAddr+"/q/health/ready", ""); code != 404 {
		t.Fatalf("%d", code)
	}
}

func TestIsHealthPathMatchesExactlyAndOnlyCleanPaths(t *testing.T) {
	paths := []string{"/svc/q/health/ready"}
	for raw, want := range map[string]bool{
		"/svc/q/health/ready": true, "/svc/q/health/ready/": false, "/svc/q/health/ready/x": false,
		"/x/svc/q/health/ready": false, "/svc/q/health/../health/ready": false, "/svc%2Fq/health/ready": false,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := IsHealthPath(u, paths); got != want {
			t.Errorf("%s: %v", raw, got)
		}
	}
}

func TestShutdownWaitsForTheDelayAndReturns(t *testing.T) {
	pl, _ := net.Listen("tcp", "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, http.NotFoundHandler(), Options{PlainListener: pl, ShutdownDelay: 100 * time.Millisecond})
	}()
	time.Sleep(20 * time.Millisecond)
	began := time.Now()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(began); waited < 100*time.Millisecond {
		t.Fatalf("returned after %v", waited)
	}
}

func TestFileSourceFromEnv(t *testing.T) {
	t.Setenv(EnvCertFile, "")
	t.Setenv(EnvKeyFile, "")
	if src, err := FileSourceFromEnv(); src != nil || err != nil {
		t.Fatalf("unset: %v %v", src, err)
	}
	t.Setenv(EnvCertFile, "/x")
	if _, err := FileSourceFromEnv(); err == nil || !strings.Contains(err.Error(), "together") {
		t.Fatalf("one set: %v", err)
	}
	dir := t.TempDir()
	writePair(t, dir, 3)
	t.Setenv(EnvCertFile, filepath.Join(dir, "tls.crt"))
	t.Setenv(EnvKeyFile, filepath.Join(dir, "tls.key"))
	if src, err := FileSourceFromEnv(); err != nil || src == nil {
		t.Fatalf("both set: %v", err)
	}
}

func TestANilFileSourceServesPlainOnly(t *testing.T) {
	t.Setenv(EnvCertFile, "")
	t.Setenv(EnvKeyFile, "")
	src, _ := FileSourceFromEnv()
	pl, _ := net.Listen("tcp", "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, http.NotFoundHandler(), Options{Source: src, PlainListener: pl, TLSAddr: "127.0.0.1:1", ShutdownDelay: -1})
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
