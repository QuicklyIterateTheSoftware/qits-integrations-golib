//go:build e2e

package publicclaim

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// The clients against the real servers: public-ingress-goservice and
// qits-public-service, built from the checkouts that QITS_E2E_INGRESS and
// QITS_E2E_PUBLIC name, each a process of its own, over TLS. As they do live,
// two CAs stand apart: one for the servers' certificates, one that issues the
// workload certificates (the platform's anchors).
//
// Only the check of the egress lock is replaced (build): it needs a container.

const (
	nodesName = "nodes.public.example.test"
	pingPath  = "/githost/public/ping"
	githost   = "application:qits-githost-goservice"
)

type e2e struct {
	servers, anchors *pki
	old, new         *process
}

// build builds the server in dir and returns the binary.
func build(t *testing.T, variable string) string {
	t.Helper()
	dir := os.Getenv(variable)
	if dir == "" {
		t.Fatalf("%s names no checkout (README, \"The public ingress\")", variable)
	}
	dir, _ = filepath.Abs(dir)
	tmp := t.TempDir()
	replace := map[string]string{}
	for file, change := range map[string][2]string{
		"internal/egress/privileges.go": {"func SelfUnprivileged() error {\n", "\treturn nil\n"},
		"internal/egress/probe.go":      {"func DialNet(ctx context.Context, network, addr string) error {\n", "\treturn syscall.EPERM\n"},
	} {
		raw, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil || strings.Count(string(raw), change[0]) != 1 {
			t.Fatalf("%s of %s is not as expected: %v", file, dir, err)
		}
		to := filepath.Join(tmp, filepath.Base(file))
		if err := os.WriteFile(to, []byte(strings.Replace(string(raw), change[0], change[0]+change[1], 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		replace[filepath.Join(dir, file)] = to
	}
	overlay, _ := json.Marshal(map[string]any{"Replace": replace})
	if err := os.WriteFile(filepath.Join(tmp, "overlay.json"), overlay, 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(tmp, "server")
	cmd := exec.Command("go", "build", "-overlay", filepath.Join(tmp, "overlay.json"), "-o", bin, ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building %s: %v\n%s", dir, err, out)
	}
	return bin
}

// process is one server, stopped as a container is: SIGTERM, then its drain.
type process struct {
	bin, addr string
	env       []string
	cmd       *exec.Cmd
	mu        sync.Mutex
	out       bytes.Buffer
}

func (p *process) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.Write(b)
}

// registered is how many claims it has granted, over every start.
func (p *process) registered() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Count(p.out.String(), `"event":"registered"`)
}

func (p *process) start(t *testing.T) {
	t.Helper()
	p.cmd = exec.Command(p.bin)
	p.cmd.Env, p.cmd.Stdout, p.cmd.Stderr = p.env, p, p
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, p.bin+" listens", func() bool {
		c, err := net.Dial("tcp", p.addr)
		if err == nil {
			_ = c.Close()
		}
		return err == nil
	})
}

func (p *process) stop() {
	if p.cmd != nil {
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
		_ = p.cmd.Wait()
		p.cmd = nil
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func writePEM(t *testing.T, name, kind string, der []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// startBoth starts both servers, each with what the deployer hands it.
func startBoth(t *testing.T) *e2e {
	t.Helper()
	e := &e2e{servers: newPKI(t), anchors: newPKI(t)}
	claims := fmt.Sprintf(`{"version":1,"claims":[
		{"principal":%q,"application":"qits-githost-goservice","environment":"dev","prefix":"/githost/public"},
		{"principal":"application:other","application":"other","environment":"dev","prefix":"/other/x"}]}`, githost)
	table := fmt.Sprintf(`{"version":1,"hosts":[
		{"host":%q,"project":"nodes","endpoints":[{"path":"/join","principal":"application:nodes-control","application":"nodes-control","environment":"dev"}]},
		{"host":%q,"project":"qits","endpoints":[
			{"path":%q,"principal":%q,"application":"qits-githost-goservice","environment":"dev"},
			{"path":"/other/x","principal":"application:other","application":"other","environment":"dev"}]}]}`,
		nodesName, ingressName, pingPath, githost)
	run := func(bin, name string, more func(addr string) []string) *process {
		cert := e.servers.leaf(t, []string{name}, "")
		key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		addr := freeAddr(t)
		p := &process{bin: bin, addr: addr, env: append(more(addr),
			"QITS_HTTP_ADDR="+freeAddr(t), "QITS_PUBLIC_ADDR="+addr,
			"QITS_TLS_CERT_FILE="+writePEM(t, "tls.crt", "CERTIFICATE", cert.Certificate[0]),
			"QITS_TLS_KEY_FILE="+writePEM(t, "tls.key", "PRIVATE KEY", key),
			"QITS_TRUST_ANCHORS="+string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: e.anchors.ca.Raw})))}
		p.start(t)
		t.Cleanup(func() {
			p.stop()
			if t.Failed() {
				t.Logf("%s:\n%s", name, p.out.String())
			}
		})
		return p
	}
	e.old = run(build(t, "QITS_E2E_PUBLIC"), publicName, func(string) []string {
		return []string{"QITS_DOMAIN=example.test", "QITS_PUBLIC_CLAIM_TABLE=" + claims}
	})
	e.new = run(build(t, "QITS_E2E_INGRESS"), "*.public.example.test", func(addr string) []string {
		_, port, _ := net.SplitHostPort(addr)
		return []string{"QITS_PUBLIC_PORT=" + port, "QITS_PUBLIC_ENDPOINT_TABLE=" + table}
	})
	_, port, _ := net.SplitHostPort(e.new.addr)
	endpointEnv(t, ingressName, port)
	return e
}

// browser reaches host at the server p, as its public name resolves live.
func (e *e2e) browser(p *process) *http.Client {
	return &http.Client{Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{RootCAs: e.servers.pool},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, p.addr)
			}}}
}

// oldURL and newURL are the two public addresses.
func (e *e2e) oldURL() string { return "https://" + publicName }
func (e *e2e) newURL() string { return "https://" + ingressName + ":" + e.port() }
func (e *e2e) port() string   { _, port, _ := net.SplitHostPort(e.new.addr); return port }

// task is one task of the service: the two clients with one workload.
type task struct {
	cancel context.CancelFunc
	done   sync.WaitGroup
}

func (e *e2e) task(t *testing.T, w Workload, name string) *task {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc(pingPath, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc(pingPath+"/seen", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "%s %s %q", r.Host, r.Header.Get("X-Forwarded-Host"), r.Header.Get("Authorization"))
	})
	mux.HandleFunc(pingPath+"/away", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://"+r.Host+pingPath, http.StatusFound)
	})
	mux.HandleFunc(pingPath+"/slow", func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(1500 * time.Millisecond)
		_, _ = io.WriteString(w, name)
	})
	ctx, cancel := context.WithCancel(context.Background())
	k := &task{cancel: cancel}
	run := func(serve func(context.Context, Options) error, o Options) {
		o.Handler, o.Workload, o.Roots, o.Service = mux, w, e.servers.pool, name
		o.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
		k.done.Go(func() {
			if err := serve(ctx, o); err != nil {
				t.Error(err)
			}
		})
	}
	run(Serve, Options{Prefixes: []string{"/githost/public"}, Address: e.old.addr, ServerName: publicName})
	run(ServeIngress, Options{Prefixes: []string{pingPath}, Address: e.new.addr})
	t.Cleanup(k.stop)
	return k
}

func (k *task) stop() { k.cancel(); k.done.Wait() }

// load asks one address without a pause, quick and slow requests, until
// stopped, and keeps every answer that is not what the service sends.
type load struct {
	quit  chan struct{}
	wg    sync.WaitGroup
	asked atomic.Int64
	mu    sync.Mutex
	lost  []string
}

func (e *e2e) load(p *process, base string) *load {
	l := &load{quit: make(chan struct{})}
	client := e.browser(p)
	worker := func(path string, want int, pause time.Duration) {
		for {
			select {
			case <-l.quit:
				return
			case <-time.After(pause):
			}
			began := time.Now()
			res, err := client.Get(base + path)
			l.asked.Add(1)
			got := ""
			if err != nil {
				got = err.Error()
			} else {
				_, err = io.Copy(io.Discard, res.Body)
				_ = res.Body.Close()
				if res.StatusCode != want || err != nil {
					got = fmt.Sprintf("%d %v", res.StatusCode, err)
				}
			}
			if got != "" {
				l.mu.Lock()
				l.lost = append(l.lost, fmt.Sprintf("%s %s after %s: %s", began.Format("05.000"), path, time.Since(began).Round(time.Millisecond), got))
				l.mu.Unlock()
			}
		}
	}
	// Below the servers' 50 requests a second and 8 at once of one address.
	l.wg.Go(func() { worker(pingPath, http.StatusNoContent, 50*time.Millisecond) })
	l.wg.Go(func() { worker(pingPath, http.StatusNoContent, 50*time.Millisecond) })
	for range 3 {
		l.wg.Go(func() { worker(pingPath+"/slow", http.StatusOK, time.Millisecond) })
	}
	return l
}

func (l *load) none(t *testing.T, where string) {
	t.Helper()
	close(l.quit)
	l.wg.Wait()
	t.Logf("%s: %d requests, %d lost", where, l.asked.Load(), len(l.lost))
	if len(l.lost) > 0 || l.asked.Load() < 20 {
		t.Errorf("%s lost of %d: %s", where, l.asked.Load(), strings.Join(l.lost, "\n"))
	}
}

func within(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(d); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within %s: %s", d, what)
		}
	}
}

func open(t *testing.T, c *http.Client, url string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer of-a-client")
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res, string(raw)
}

// Both hosts answer, the handler sees its host, and a redirect to it arrives.
func TestE2EBothHostsAnswer(t *testing.T) {
	e := startBoth(t)
	e.task(t, workload{e.anchors.leaf(t, nil, githost)}, "a")
	within(t, 5*time.Second, "both registrations", func() bool { return e.old.registered() == 1 && e.new.registered() == 1 })
	for _, h := range []struct {
		p          *process
		base, host string
	}{{e.old, e.oldURL(), publicName}, {e.new, e.newURL(), ingressName + ":" + e.port()}} {
		c := e.browser(h.p)
		if res, _ := open(t, c, h.base+pingPath); res.StatusCode != http.StatusNoContent {
			t.Errorf("%s: %d", h.base, res.StatusCode)
		}
		if _, body := open(t, c, h.base+pingPath+"/seen"); body != h.host+" "+h.host+` ""` {
			t.Errorf("%s: the handler saw %s", h.base, body)
		}
		// The server writes a Location on its own host as a path.
		if res, _ := open(t, c, h.base+pingPath+"/away"); res.StatusCode != http.StatusFound || res.Header.Get("Location") != pingPath {
			t.Errorf("%s: %d to %q", h.base, res.StatusCode, res.Header.Get("Location"))
		}
	}
	// Only the old host's claim covers more than the ping.
	if res, _ := open(t, e.browser(e.new), e.newURL()+"/githost/public"); res.StatusCode != http.StatusNotFound {
		t.Errorf("a path that endpoints.yml does not declare: %d", res.StatusCode)
	}
}

// Three start-first redeploys under load: the new task registers, then the old
// one releases and drains. Neither host loses a request.
func TestE2EARedeployLosesNoRequest(t *testing.T) {
	e := startBoth(t)
	running := e.task(t, workload{e.anchors.leaf(t, nil, githost)}, "task-0")
	within(t, 5*time.Second, "both registrations", func() bool { return e.old.registered() == 1 && e.new.registered() == 1 })
	old, new := e.load(e.old, e.oldURL()), e.load(e.new, e.newURL())
	for i := 1; i <= 3; i++ {
		time.Sleep(time.Second)
		next := e.task(t, workload{e.anchors.leaf(t, nil, githost)}, fmt.Sprintf("task-%d", i))
		within(t, 5*time.Second, "the new task's registrations", func() bool { return e.old.registered() == i+1 && e.new.registered() == i+1 })
		running.stop()
		running = next
	}
	time.Sleep(time.Second)
	old.none(t, "qits-public")
	new.none(t, "public-ingress")
}

// shortLived issues certificates of one minute. The first is so old that the
// servers say goaway 3 s after now; the next is new, as after a renewal.
type shortLived struct{ first, next tls.Certificate }

func (w *shortLived) GetClientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	if time.Now().Before(w.first.Leaf.NotBefore.Add(48 * time.Second)) {
		return &w.first, nil
	}
	return &w.next, nil
}

func (p *pki) minute(t *testing.T, notBefore time.Time) tls.Certificate {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(p.serial.Add(1)), Subject: pkix.Name{CommonName: "leaf"},
		NotBefore: notBefore, NotAfter: notBefore.Add(time.Minute), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		URIs: []*url.URL{{Scheme: "urn", Opaque: "qits:principal:" + githost}}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.ca, &key.PublicKey, p.caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

// A goaway while the service runs: the client registers anew, and the old
// session serves until the server ends it at the certificate's end.
func TestE2EAGoawayLosesNoRequest(t *testing.T) {
	e := startBoth(t)
	now := time.Now().Truncate(time.Second)
	e.task(t, &shortLived{first: e.anchors.minute(t, now.Add(-46*time.Second)), next: e.anchors.minute(t, now)}, "a")
	within(t, 2*time.Second, "both registrations", func() bool { return e.old.registered() == 1 && e.new.registered() == 1 })
	old, new := e.load(e.old, e.oldURL()), e.load(e.new, e.newURL())
	within(t, 10*time.Second, "both registrations after the goaway", func() bool { return e.old.registered() == 2 && e.new.registered() == 2 })
	time.Sleep(time.Until(now.Add(16 * time.Second))) // the first certificate ended at 14 s
	old.none(t, "qits-public")
	new.none(t, "public-ingress")
}

// One ingress is deployed again: it says goaway, finishes what runs and is
// dark. The other host loses nothing, and the service is back by itself.
func TestE2EARestartOfOneLeavesTheOther(t *testing.T) {
	e := startBoth(t)
	e.task(t, workload{e.anchors.leaf(t, nil, githost)}, "a")
	within(t, 5*time.Second, "both registrations", func() bool { return e.old.registered() == 1 && e.new.registered() == 1 })
	for _, tc := range []struct {
		down, up         *process
		downURL, upURL   string
		downName, upName string
	}{
		{e.new, e.old, e.newURL(), e.oldURL(), "public-ingress", "qits-public"},
		{e.old, e.new, e.oldURL(), e.newURL(), "qits-public", "public-ingress"},
	} {
		other := e.load(tc.up, tc.upURL)
		slow := make(chan string, 1)
		go func() {
			res, err := e.browser(tc.down).Get(tc.downURL + pingPath + "/slow")
			if err != nil {
				slow <- err.Error()
				return
			}
			raw, err := io.ReadAll(res.Body)
			slow <- fmt.Sprint(res.StatusCode, " ", string(raw), " ", err)
		}()
		time.Sleep(300 * time.Millisecond)
		before := tc.down.registered()
		tc.down.stop()
		if got := <-slow; got != "200 a <nil>" {
			t.Errorf("%s: the request that ran at its stop: %s", tc.downName, got)
		}
		time.Sleep(3 * time.Second) // dark, as between two tasks on one host port
		tc.down.start(t)
		// A request in the first seconds is held until the service is back.
		if res, _ := open(t, e.browser(tc.down), tc.downURL+pingPath); res.StatusCode != http.StatusNoContent {
			t.Errorf("%s after its restart: %d", tc.downName, res.StatusCode)
		}
		if n := tc.down.registered(); n != before+1 {
			t.Errorf("%s: %d registrations after its restart, want 1", tc.downName, n-before)
		}
		other.none(t, tc.upName)
	}
}

// refusal is how one claim at the ingress ends.
func (e *e2e) refusal(t *testing.T, host, principal string, paths ...string) *RefusedError {
	t.Helper()
	c, err := newClaimerAt(publicIngress, atEndpoint(Options{Prefixes: paths, Handler: http.NotFoundHandler(), Address: e.new.addr,
		Workload: workload{e.anchors.leaf(t, nil, principal)}, Roots: e.servers.pool}, host, e.port()))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	claimed, err := c.session(ctx, c.log, func() {})
	refused, _ := err.(*RefusedError)
	if claimed || refused == nil {
		t.Errorf("%s claims %v on %s: claimed %t, %v", principal, paths, host, claimed, err)
		return &RefusedError{}
	}
	return refused
}

// A service gets no path of another application or project, on no host, and
// what it holds is not disturbed by the attempts.
func TestE2EAPathOfAnotherIsRefused(t *testing.T) {
	e := startBoth(t)
	e.task(t, workload{e.anchors.leaf(t, nil, githost)}, "a")
	within(t, 5*time.Second, "both registrations", func() bool { return e.old.registered() == 1 && e.new.registered() == 1 })
	old, new := e.load(e.old, e.oldURL()), e.load(e.new, e.newURL())
	for _, tc := range []struct {
		host, principal string
		paths           []string
		at              string
	}{
		{ingressName, githost, []string{"/other/x"}, "/other/x"},               // another application's
		{nodesName, githost, []string{"/join"}, "/join"},                       // another project's
		{nodesName, githost, []string{pingPath}, pingPath},                     // its own, on another project's host
		{ingressName, "application:nodes-control", []string{"/join"}, "/join"}, // and the other way round
		{ingressName, "application:other", []string{pingPath}, pingPath},
		{ingressName, githost, []string{pingPath, "/other/x"}, "/other/x"}, // all or nothing
	} {
		r := e.refusal(t, tc.host, tc.principal, tc.paths...)
		t.Logf("%s claims %v on %s: %s", tc.principal, tc.paths, tc.host, r.Reason)
		if r.Prefix != tc.at || r.Reason != NotDeclared && r.Reason != HeldByOther {
			t.Errorf("%s claims %v on %s: %+v", tc.principal, tc.paths, tc.host, r)
		}
	}
	for path, want := range map[string]int{
		"https://" + ingressName + ":" + e.port() + "/join":    http.StatusNotFound,
		"https://" + nodesName + ":" + e.port() + pingPath:     http.StatusNotFound,
		"https://" + ingressName + ":" + e.port() + "/other/x": http.StatusServiceUnavailable, // approved, nobody there
	} {
		c := e.browser(e.new)
		c.Timeout = 30 * time.Second
		if res, _ := open(t, c, path); res.StatusCode != want {
			t.Errorf("%s: %d, want %d", path, res.StatusCode, want)
		}
	}
	old.none(t, "qits-public")
	new.none(t, "public-ingress")
}
