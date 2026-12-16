package tlscert

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// answerWith is a certificates API that answers every call with fn.
func answerWith(t *testing.T, fn http.HandlerFunc) (*httptest.Server, string) {
	t.Helper()
	srv := httptest.NewTLSServer(fn)
	t.Cleanup(srv.Close)
	return srv, srv.URL + "/certificates/api/public-certificate"
}

// clientHolder is a Holder that calls srv through the test's own client.
func clientHolder(t *testing.T, srv *httptest.Server, u string, tokens TokenSource) *Holder {
	t.Helper()
	h, err := New(Options{StartWithoutFiles: true, URL: u, Tokens: tokens, Client: srv.Client(), ServedHosts: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func writeAnswer(w http.ResponseWriter, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func TestNewDefaultsAndRefusals(t *testing.T) {
	clearEnv(t)
	t.Setenv("QITS_ENVIRONMENT", "prod")
	t.Setenv(EnvServedHosts, " CI.qits.example.test. ,, git.qits.example.test")
	h, err := New(Options{StartWithoutFiles: true, Tokens: token{}})
	if err != nil {
		t.Fatal(err)
	}
	if h.url != "https://certificates.qits.example.test/certificates/api/public-certificate" {
		t.Fatalf("url %s", h.url)
	}
	if strings.Join(h.served, ",") != "ci.qits.example.test,git.qits.example.test" {
		t.Fatalf("served %v", h.served)
	}
	// The placeholder names the served hosts.
	c, _ := h.GetCertificate(nil)
	if strings.Join(c.Leaf.DNSNames, ",") != "ci.qits.example.test,git.qits.example.test" {
		t.Fatalf("placeholder names %v", c.Leaf.DNSNames)
	}
	if _, err := New(Options{StartWithoutFiles: true, URL: "https://x.qits.example.test/c"}); err == nil || !strings.Contains(err.Error(), "Options.Tokens") {
		t.Fatalf("no tokens: %v", err)
	}
}

func TestThePlaceholderWithoutServedNamesNamesNothingReal(t *testing.T) {
	clearEnv(t)
	h, err := New(Options{StartWithoutFiles: true, URL: "https://x.qits.example.test/c", Tokens: token{}, ServedHosts: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	c, _ := h.GetCertificate(nil)
	if len(c.Leaf.DNSNames) != 1 || c.Leaf.DNSNames[0] != placeholderName {
		t.Fatalf("names %v", c.Leaf.DNSNames)
	}
}

func TestTheClockAndTheLogAreTheOptions(t *testing.T) {
	c := issue(t, 0xc1, time.Now().Add(60*24*time.Hour), "*.qits.example.test")
	handOver(t, c.chainPEM, c.keyPE, "")
	var logged bytes.Buffer
	now := time.Now()
	h, err := New(Options{StartWithoutFiles: true, URL: "https://x.qits.example.test/c", Tokens: token{},
		Now: func() time.Time { return now }, Log: slog.New(slog.NewTextHandler(&logged, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logged.String(), "taken from the deployment") {
		t.Fatalf("log %q", logged.String())
	}
	if !h.Ready() {
		t.Fatal("not ready before notAfter")
	}
	// The injected clock past notAfter makes the certificate unready.
	now = c.notAfter.Add(time.Second)
	if h.Ready() {
		t.Fatal("ready after notAfter by the injected clock")
	}
}

func TestUntilDeadline(t *testing.T) {
	clearEnv(t)
	now := time.Now()
	h, _ := New(Options{StartWithoutFiles: true, URL: "https://x.qits.example.test/c", Tokens: token{}, ServedHosts: []string{},
		Now: func() time.Time { return now }})
	if got := h.untilDeadline(); got != afterDeadline {
		t.Fatalf("placeholder: %v", got)
	}
	c := issue(t, 7, now.Add(RenewBefore+48*time.Hour), "*.qits.example.test")
	got, err := build([]byte(c.chainPEM), []byte(c.keyPE), "")
	if err != nil {
		t.Fatal(err)
	}
	h.held.Store(got)
	if w := h.untilDeadline(); w <= 47*time.Hour || w > 48*time.Hour {
		t.Fatalf("before the deadline: %v", w)
	}
	now = got.notAfter.Add(-time.Hour) // past notAfter − RenewBefore
	if w := h.untilDeadline(); w != afterDeadline {
		t.Fatalf("past the deadline: %v", w)
	}
}

// rotating is a TokenSource that hands out a new token after Invalidate.
type rotating struct {
	generation atomic.Int32
	failWith   error
}

func (r *rotating) Token(context.Context) (string, error) {
	if r.failWith != nil {
		return "", r.failWith
	}
	return "tok-" + string(rune('0'+r.generation.Load())), nil
}

func (r *rotating) Invalidate() { r.generation.Add(1) }

func TestA401GetsANewBearerAndAsksOnce(t *testing.T) {
	clearEnv(t)
	c := issue(t, 0x41, time.Now().Add(60*24*time.Hour), "*.qits.example.test")
	var seen []string
	srv, u := answerWith(t, func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer tok-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		writeAnswer(w, map[string]any{"kind": "public", "serial": c.hex(), "chain": c.chainPEM, "key": c.keyPE})
	})
	tokens := &rotating{}
	h := clientHolder(t, srv, u, tokens)
	if err := h.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Join(seen, ",") != "Bearer tok-0,Bearer tok-1" || h.Serial() != "41" {
		t.Fatalf("seen %v serial %s", seen, h.Serial())
	}
}

func TestA401WithoutAnInvalidatorIsAnError(t *testing.T) {
	clearEnv(t)
	calls := 0
	srv, u := answerWith(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusUnauthorized)
	})
	h := clientHolder(t, srv, u, token{})
	err := h.Fetch(context.Background())
	if err == nil || !strings.Contains(err.Error(), "answered 401") || calls != 1 {
		t.Fatalf("err %v calls %d", err, calls)
	}
}

func TestA304WhileHoldingThePlaceholderIsAnError(t *testing.T) {
	clearEnv(t)
	srv, u := answerWith(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotModified) })
	h := clientHolder(t, srv, u, token{})
	if err := h.Fetch(context.Background()); err == nil || !strings.Contains(err.Error(), "304 while no certificate") {
		t.Fatalf("err %v", err)
	}
	if h.Ready() {
		t.Fatal("ready on a 304")
	}
}

func TestBadAnswersKeepThePlaceholder(t *testing.T) {
	clearEnv(t)
	c := issue(t, 0x51, time.Now().Add(60*24*time.Hour), "*.qits.example.test")
	other := issue(t, 0x52, time.Now().Add(60*24*time.Hour), "*.qits.example.test")
	for name, tc := range map[string]struct {
		body any
		want string
	}{
		"private kind":    {map[string]any{"kind": "private", "serial": c.hex(), "chain": c.chainPEM, "key": c.keyPE}, `"private" certificate`},
		"no JSON":         {"{not json", "not the certificate JSON"},
		"key of another":  {map[string]any{"kind": "public", "serial": c.hex(), "chain": c.chainPEM, "key": other.keyPE}, "do not load"},
		"another serial":  {map[string]any{"kind": "public", "serial": "ff", "chain": c.chainPEM, "key": c.keyPE}, "names serial ff"},
		"nothing in it":   {map[string]any{"kind": "public"}, "do not load"},
		"quoted, matches": {map[string]any{"kind": "public", "serial": `"51"`, "chain": c.chainPEM, "key": c.keyPE}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			srv, u := answerWith(t, func(w http.ResponseWriter, r *http.Request) {
				if s, ok := tc.body.(string); ok {
					_, _ = w.Write([]byte(s))
					return
				}
				writeAnswer(w, tc.body.(map[string]any))
			})
			h := clientHolder(t, srv, u, token{})
			err := h.Fetch(context.Background())
			if tc.want == "" {
				if err != nil || h.Serial() != "51" {
					t.Fatalf("err %v serial %q", err, h.Serial())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
			if h.Ready() {
				t.Fatal("a bad answer was taken")
			}
			// The key never shows in the error.
			if strings.Contains(err.Error(), "PRIVATE KEY") {
				t.Fatal("the error quotes the key")
			}
		})
	}
}

func TestTheCertificateFieldStandsInForAnEmptyChain(t *testing.T) {
	clearEnv(t)
	c := issue(t, 0x61, time.Now().Add(60*24*time.Hour), "*.qits.example.test")
	srv, u := answerWith(t, func(w http.ResponseWriter, r *http.Request) {
		writeAnswer(w, map[string]any{"kind": "public", "serial": c.hex(), "chain": "  ", "certificate": c.chainPEM, "key": c.keyPE})
	})
	h := clientHolder(t, srv, u, token{})
	if err := h.Fetch(context.Background()); err != nil || h.Serial() != "61" {
		t.Fatalf("err %v serial %q", err, h.Serial())
	}
}

func TestTheSameSerialAgainIsKeptWithoutASwap(t *testing.T) {
	clearEnv(t)
	c := issue(t, 0x71, time.Now().Add(60*24*time.Hour), "*.qits.example.test")
	// A server that ignores If-None-Match and answers 200 each time.
	srv, u := answerWith(t, func(w http.ResponseWriter, r *http.Request) {
		writeAnswer(w, map[string]any{"kind": "public", "serial": c.hex(), "chain": c.chainPEM, "key": c.keyPE})
	})
	h := clientHolder(t, srv, u, token{})
	if err := h.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	first, _ := h.GetCertificate(nil)
	if err := h.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	second, _ := h.GetCertificate(nil)
	if first != second {
		t.Fatal("the same serial was swapped in again")
	}
}

func TestNoBearerNoCall(t *testing.T) {
	clearEnv(t)
	calls := 0
	srv, u := answerWith(t, func(w http.ResponseWriter, r *http.Request) { calls++ })
	h := clientHolder(t, srv, u, &rotating{failWith: errors.New("idp down")})
	err := h.Fetch(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no bearer: idp down") || calls != 0 {
		t.Fatalf("err %v calls %d", err, calls)
	}
}

func TestWithoutAnchorsTheTrustAnchorsVariableIsUsed(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	f.set(issue(t, 0x81, time.Now().Add(60*24*time.Hour), "*.qits.example.test"))
	u := f.srv.URL + "/certificates/api/public-certificate"
	opts := Options{StartWithoutFiles: true, URL: u, Tokens: token{}, AllowedHosts: []string{f.srv.URL}, ServedHosts: []string{}}

	t.Setenv("QITS_TRUST_ANCHORS", "")
	h, _ := New(opts)
	if err := h.Fetch(context.Background()); err == nil {
		t.Fatal("the test server was trusted without an anchor")
	}

	t.Setenv("QITS_TRUST_ANCHORS", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw})))
	h, _ = New(opts)
	if err := h.Fetch(context.Background()); err != nil || h.Serial() != "81" {
		t.Fatalf("err %v serial %q", err, h.Serial())
	}
}

func TestRunStopsWhileBackingOff(t *testing.T) {
	clearEnv(t)
	srv, u := answerWith(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	logged := &lockedBuffer{}
	h, _ := New(Options{StartWithoutFiles: true, URL: u, Tokens: token{}, Client: srv.Client(), ServedHosts: []string{},
		Log: slog.New(slog.NewTextHandler(logged, nil))})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.Run(ctx); close(done) }()
	eventually(t, "the first failure reported", func() bool { return strings.Contains(logged.String(), "could not be fetched") })
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run kept going after its context ended")
	}
	if !strings.Contains(logged.String(), "answered 500") {
		t.Fatalf("log %q", logged.String())
	}
}

// lockedBuffer is a log sink the test reads while Run writes to it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestHandleEventEdges(t *testing.T) {
	clearEnv(t)
	h := newFake(t).holder(t, "ci.qits.example.test")
	if err := h.HandleEvent(EventExpiring, []byte("not json")); err == nil {
		t.Fatal("a broken expiring payload passed")
	}
	// A private certificate is not this holder's business.
	if err := h.HandleEvent(EventIssued, []byte(`{"kind":"private","serial":"9","names":["ci.qits.example.test"]}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-h.wake:
		t.Fatal("a private certificate woke Run")
	default:
	}
	// While the placeholder is held, every public certificate is wanted.
	if err := h.HandleEvent(EventIssued, []byte(`{"kind":"public","serial":"9","names":["other.example.test"]}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-h.wake:
	default:
		t.Fatal("a public certificate did not wake Run while the placeholder is held")
	}
	// The held serial again is not wanted.
	c := issue(t, 0x91, time.Now().Add(60*24*time.Hour), "*.qits.example.test")
	got, _ := build([]byte(c.chainPEM), []byte(c.keyPE), "")
	h.held.Store(got)
	if h.wants("91", []string{"ci.qits.example.test", "new.example.test"}) {
		t.Fatal("the held serial is wanted again")
	}
}

func TestRedactURL(t *testing.T) {
	if got := redactURL("https://user:secret@x.qits.example.test/c"); strings.Contains(got, "secret") {
		t.Fatalf("not redacted: %s", got)
	}
	if got := redactURL("https://[::1"); got != "(an address that does not parse)" {
		t.Fatalf("unparsable: %s", got)
	}
}

func TestPactFetchRefusals(t *testing.T) {
	ctx := context.Background()
	if err := PactFetch(ctx, http.DefaultClient, "https://x/c", "Basic abc", ""); err == nil || !strings.Contains(err.Error(), "is no bearer") {
		t.Fatalf("basic: %v", err)
	}
	if err := PactFetch(ctx, http.DefaultClient, "https://x/%zz", "Bearer t", ""); err == nil || !strings.Contains(err.Error(), "not usable") {
		t.Fatalf("bad address: %v", err)
	}
	srv, u := answerWith(t, func(w http.ResponseWriter, r *http.Request) {
		writeAnswer(w, map[string]any{"kind": "public", "serial": "1"})
	})
	if err := PactFetch(ctx, srv.Client(), u, "Bearer t", ""); err == nil || !strings.Contains(err.Error(), "lacks") {
		t.Fatalf("incomplete answer: %v", err)
	}
	srv.Close()
	if err := PactFetch(ctx, srv.Client(), u, "Bearer t", ""); err == nil || !strings.Contains(err.Error(), "tlscert: GET") {
		t.Fatalf("closed server: %v", err)
	}
}

func TestAServedNameNoCertificateCanCarryFailsNew(t *testing.T) {
	clearEnv(t)
	// A DNS name must be IA5 (ASCII); the placeholder can not be made.
	_, err := New(Options{StartWithoutFiles: true, URL: "https://x.qits.example.test/c", Tokens: token{}, ServedHosts: []string{"bücher.qits.example.test"}})
	if err == nil {
		t.Fatal("a placeholder was made for a name no certificate can carry")
	}
}
