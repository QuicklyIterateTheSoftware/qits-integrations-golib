package toggles

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"
)

// fakeToggles is a stand-in qits-toggles: it answers each slug from values.
type fakeToggles struct {
	srv    *httptest.Server
	mu     sync.Mutex
	values map[string]string // slug → raw answer body; missing: 400
	// bySubject answers a slug per X-Qits-On-Behalf-Of, as a USER rule does:
	// slug → subject → raw answer body.
	bySubject map[string]map[string]string
	status    int // when set, every answer has this status
	calls     []*http.Request
}

func newFake(t *testing.T) *fakeToggles {
	f := &fakeToggles{values: map[string]string{"on": "true", "off": "false"}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.calls = append(f.calls, r)
		status := f.status
		f.mu.Unlock()
		slug, ok := strings.CutPrefix(r.URL.Path, "/toggles/api/toggle/")
		slug, ok2 := strings.CutSuffix(slug, "/boolean")
		if !ok || !ok2 || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		v, ok := f.values[slug]
		if per, has := f.bySubject[slug][r.Header.Get("X-Qits-On-Behalf-Of")]; has {
			v, ok = per, true
		}
		if !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"no toggle is declared as '`+slug+`'","position":null}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, v)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeToggles) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeToggles) last() *http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

type tokens struct {
	n           atomic.Int32
	invalidated atomic.Int32
}

func (t *tokens) Token(context.Context) (string, error) {
	return "tok-" + string(rune('0'+t.n.Add(1))), nil
}
func (t *tokens) Invalidate() { t.invalidated.Add(1) }

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newClient(t *testing.T, f *fakeToggles, mod func(*Options)) (*Client, *clock) {
	t.Helper()
	clk := &clock{t: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	o := Options{URL: f.srv.URL, Tokens: &tokens{}, AllowedHosts: []string{f.srv.URL}, Now: clk.now,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if mod != nil {
		mod(&o)
	}
	c, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return c, clk
}

func withTrace(ctx context.Context, b byte) context.Context {
	var tid trace.TraceID
	var sid trace.SpanID
	tid[0], sid[0] = b, 1
	return trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid}))
}

func TestBoolAsksQitsToggles(t *testing.T) {
	f := newFake(t)
	// The given client is the one that calls: here it stamps a chain header,
	// as httpx's transport does.
	chain := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		r.Header.Set("X-Qits-On-Behalf-Of", "user-1")
		return http.DefaultTransport.RoundTrip(r)
	})}
	c, _ := newClient(t, f, func(o *Options) { o.HTTP = chain })
	ctx := context.Background()
	if v, err := c.Bool(ctx, "on"); err != nil || !v {
		t.Fatalf("on: %v %v", v, err)
	}
	r := f.last()
	if r.URL.Path != "/toggles/api/toggle/on/boolean" || r.Header.Get("Authorization") != "Bearer tok-1" ||
		r.Header.Get("Accept") != "application/json" || r.Header.Get("X-Qits-On-Behalf-Of") != "user-1" {
		t.Errorf("request %s %v", r.URL.Path, r.Header)
	}
	if v, err := c.Bool(ctx, "off"); err != nil || v {
		t.Fatalf("off: %v %v", v, err)
	}
	if chain.CheckRedirect != nil {
		t.Error("the caller's client was changed")
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAnswersAreKeptPerSlugTraceAndSubject(t *testing.T) {
	f := newFake(t)
	subject := "user-1"
	c, clk := newClient(t, f, func(o *Options) {
		o.OnBehalfOf = func(context.Context) string { return subject }
	})
	ctx := withTrace(context.Background(), 1)
	for range 3 {
		if v, err := c.Bool(ctx, "on"); err != nil || !v {
			t.Fatal(v, err)
		}
	}
	if f.count() != 1 {
		t.Fatalf("%d calls within the cache time, want 1", f.count())
	}
	_, _ = c.Bool(withTrace(context.Background(), 2), "on")
	if f.count() != 2 {
		t.Error("another trace got the first trace's answer")
	}
	subject = "user-2"
	_, _ = c.Bool(ctx, "on")
	if f.count() != 3 {
		t.Error("another subject got the first subject's answer")
	}
	_, _ = c.Bool(ctx, "off")
	if f.count() != 4 {
		t.Error("another slug got the first slug's answer")
	}
	clk.advance(DefaultCacheFor)
	_, _ = c.Bool(ctx, "off")
	if f.count() != 5 {
		t.Error("an answer was kept past the cache time")
	}
}

func TestCacheTimeIsSettable(t *testing.T) {
	f := newFake(t)
	c, clk := newClient(t, f, func(o *Options) { o.CacheFor = time.Minute })
	ctx := withTrace(context.Background(), 1)
	_, _ = c.Bool(ctx, "on")
	clk.advance(59 * time.Second)
	_, _ = c.Bool(ctx, "on")
	if f.count() != 1 {
		t.Errorf("%d calls within a minute, want 1", f.count())
	}

	f2 := newFake(t)
	none, _ := newClient(t, f2, func(o *Options) { o.CacheFor = -1 })
	_, _ = none.Bool(ctx, "on")
	_, _ = none.Bool(ctx, "on")
	if f2.count() != 2 {
		t.Errorf("%d calls with no cache, want 2", f2.count())
	}
}

func TestErrorsAreReturnedAndNotKept(t *testing.T) {
	f := newFake(t)
	f.values["junk"] = `"yes"`
	c, _ := newClient(t, f, nil)
	ctx := context.Background()
	if _, err := c.Bool(ctx, "nope"); !errors.Is(err, ErrUndeclared) {
		t.Errorf("undeclared: %v", err)
	}
	if _, err := c.Bool(ctx, "junk"); err == nil || !strings.Contains(err.Error(), "not true or false") {
		t.Errorf("junk: %v", err)
	}
	f.mu.Lock()
	f.status = http.StatusServiceUnavailable
	f.mu.Unlock()
	if _, err := c.Bool(ctx, "on"); err == nil || !strings.Contains(err.Error(), "answered 503") {
		t.Errorf("503: %v", err)
	}
	f.mu.Lock()
	f.status = 0
	f.mu.Unlock()
	if v, err := c.Bool(ctx, "on"); err != nil || !v {
		t.Errorf("a failure was kept: %v %v", v, err)
	}
	for _, bad := range []string{"", " ", "a/b", "a?b", "..", "a%2F"} {
		if _, err := c.Bool(ctx, bad); err == nil {
			t.Errorf("slug %q was accepted", bad)
		}
	}
}

func TestUnreachableIsAnError(t *testing.T) {
	f := newFake(t)
	c, _ := newClient(t, f, nil)
	f.srv.Close()
	if _, err := c.Bool(context.Background(), "on"); err == nil {
		t.Fatal("an unreachable qits-toggles gave no error")
	}
}

func TestTimeoutBoundsTheCall(t *testing.T) {
	hang := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(hang)
	c, err := New(Options{URL: srv.URL, Tokens: &tokens{}, AllowedHosts: []string{srv.URL}, Timeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := c.Bool(context.Background(), "on"); err == nil {
		t.Fatal("a hung call gave no error")
	}
	if time.Since(start) > 5*time.Second {
		t.Error("the timeout did not end the call")
	}
}

func TestBoolOrTakesTheFallbackAndSaysSo(t *testing.T) {
	f := newFake(t)
	var logs bytes.Buffer
	c, clk := newClient(t, f, func(o *Options) { o.Logger = slog.New(slog.NewTextHandler(&logs, nil)) })
	ctx := context.Background()
	if !c.BoolOr(ctx, "on", false) || c.BoolOr(ctx, "off", true) {
		t.Fatal("BoolOr did not answer the toggle")
	}
	if logs.Len() != 0 {
		t.Errorf("a read that worked logged: %s", logs.String())
	}
	if !c.BoolOr(ctx, "nope", true) || c.BoolOr(ctx, "nope", false) {
		t.Fatal("BoolOr did not answer the fallback")
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Errorf("%d warnings within a minute, want 1:\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "slug=nope") {
		t.Errorf("the warning does not name the slug: %s", logs.String())
	}
	clk.advance(time.Minute)
	c.BoolOr(ctx, "nope", false)
	if n := strings.Count(logs.String(), "level=WARN"); n != 2 {
		t.Errorf("%d warnings after a minute, want 2", n)
	}
}

func TestRefusedBearerIsRenewedOnce(t *testing.T) {
	var calls atomic.Int32
	var refuseAll atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 || refuseAll.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, "true")
	}))
	defer srv.Close()
	tok := &tokens{}
	c, err := New(Options{URL: srv.URL, Tokens: tok, AllowedHosts: []string{srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	if v, err := c.Bool(context.Background(), "on"); err != nil || !v {
		t.Fatalf("%v %v", v, err)
	}
	if calls.Load() != 2 || tok.invalidated.Load() != 1 {
		t.Errorf("calls %d, invalidated %d", calls.Load(), tok.invalidated.Load())
	}

	refuseAll.Store(true)
	if _, err := c.Bool(withTrace(context.Background(), 9), "on"); err == nil || !strings.Contains(err.Error(), "answered 401") {
		t.Errorf("a second 401: %v", err)
	}
}

func TestBearerDoesNotFollowARedirectElsewhere(t *testing.T) {
	var got atomic.Value
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Store(r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, "true")
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	c, err := New(Options{URL: srv.URL, Tokens: &tokens{}, AllowedHosts: []string{srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Bool(context.Background(), "on")
	if v, _ := got.Load().(string); v != "" {
		t.Errorf("the bearer followed the redirect: %q", v)
	}
}

func TestNewRefusesAMissingOrForeignAddress(t *testing.T) {
	t.Setenv(EnvURL, "")
	t.Setenv("QITS_DOMAIN", "")
	for _, c := range []struct {
		name string
		o    Options
		want string
	}{
		{"no tokens", Options{URL: "https://toggles.qits.example.org"}, "Tokens is required"},
		{"no address", Options{Tokens: &tokens{}}, "neither QITS_TOGGLES_URL nor QITS_DOMAIN"},
		{"not a URL", Options{Tokens: &tokens{}, URL: "http://[::1"}, "not a URL"},
		{"no scheme", Options{Tokens: &tokens{}, URL: "toggles.qits.example.org"}, "needs http or https"},
		{"credentials", Options{Tokens: &tokens{}, URL: "https://u:p@toggles.qits.example.org"}, "must not carry credentials"},
		{"a path", Options{Tokens: &tokens{}, URL: "https://toggles.qits.example.org/toggles"}, "must be an origin"},
		{"a foreign host", Options{Tokens: &tokens{}, URL: "https://toggles.example.com"}, "the bearer may not go to https://toggles.example.com"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := New(c.o)
			if err == nil || !strings.Contains(err.Error(), c.want) || got != nil {
				t.Fatalf("got %v, want an error with %q", err, c.want)
			}
			if strings.Contains(err.Error(), "u:p") {
				t.Error("the error shows the credentials")
			}
		})
	}
}

func TestAddressFromTheEnvironment(t *testing.T) {
	t.Setenv(EnvURL, "")
	t.Setenv("QITS_DOMAIN", "example.org")
	c, err := New(Options{Tokens: &tokens{}})
	if err != nil || c.base != "https://toggles.qits.example.org" {
		t.Fatalf("from the domain: %v %v", c, err)
	}
	if c.opts.CacheFor != DefaultCacheFor || c.opts.Timeout != DefaultTimeout {
		t.Errorf("defaults %+v", c.opts)
	}
	t.Setenv(EnvURL, "https://toggles.qits.example.org:443/")
	if c, err = New(Options{Tokens: &tokens{}}); err != nil || c.base != "https://toggles.qits.example.org:443" {
		t.Fatalf("from %s: %v %v", EnvURL, c, err)
	}
}

func TestPactBoolRunsTheRealCall(t *testing.T) {
	f := newFake(t)
	ctx := context.Background()
	if v, err := PactBool(ctx, http.DefaultClient, f.srv.URL+"/", "Bearer contract", "on"); err != nil || !v {
		t.Fatalf("%v %v", v, err)
	}
	if r := f.last(); r.Header.Get("Authorization") != "Bearer contract" || r.URL.Path != "/toggles/api/toggle/on/boolean" {
		t.Errorf("request %s %v", r.URL.Path, r.Header)
	}
	if _, err := PactBool(ctx, http.DefaultClient, f.srv.URL, "Bearer contract", "nope"); !errors.Is(err, ErrUndeclared) {
		t.Errorf("undeclared: %v", err)
	}
	if _, err := PactBool(ctx, http.DefaultClient, f.srv.URL, "Basic x", "on"); err == nil {
		t.Error("a non-bearer authorization was sent")
	}
	if _, err := PactBool(ctx, http.DefaultClient, f.srv.URL, "Bearer x", "a/b"); err == nil {
		t.Error("a bad slug was sent")
	}
}

func TestCacheStaysBounded(t *testing.T) {
	f := newFake(t)
	c, clk := newClient(t, f, nil)
	for i := range maxEntries {
		c.store(cacheKey{slug: "s", trace: string(rune(i))}, true)
	}
	clk.advance(DefaultCacheFor)
	c.store(cacheKey{slug: "fresh"}, true)
	if len(c.cache) != 1 {
		t.Errorf("%d entries after the expired ones went, want 1", len(c.cache))
	}
	for i := range maxEntries {
		c.store(cacheKey{slug: "t", trace: string(rune(i))}, true)
	}
	if len(c.cache) > maxEntries {
		t.Errorf("%d entries, more than %d", len(c.cache), maxEntries)
	}
}

// A USER rule answers per person: two subjects with the same slug, and no
// trace, each get their own answer, also from the cache.
func TestTwoSubjectsGetTheirOwnAnswers(t *testing.T) {
	f := newFake(t)
	f.bySubject = map[string]map[string]string{"beta": {"alice": "true", "bob": "false"}}
	type subjectKey struct{}
	c, _ := newClient(t, f, func(o *Options) {
		o.OnBehalfOf = func(ctx context.Context) string { s, _ := ctx.Value(subjectKey{}).(string); return s }
		// The transport stamps its own subject; the client's must win.
		o.HTTP = &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("X-Qits-On-Behalf-Of") == "" {
				r.Header.Set("X-Qits-On-Behalf-Of", "alice")
			}
			return http.DefaultTransport.RoundTrip(r)
		})}
	})
	alice := context.WithValue(context.Background(), subjectKey{}, "alice")
	bob := context.WithValue(context.Background(), subjectKey{}, "bob")
	for range 2 {
		if v, err := c.Bool(alice, "beta"); err != nil || !v {
			t.Fatalf("alice: %v %v", v, err)
		}
		if v, err := c.Bool(bob, "beta"); err != nil || v {
			t.Fatalf("bob got %v %v, want false", v, err)
		}
	}
	if f.count() != 2 {
		t.Errorf("%d calls, want one per subject", f.count())
	}
	if got := f.last().Header.Get("X-Qits-On-Behalf-Of"); got != "bob" {
		t.Errorf("the request carried %q, not the subject of the key", got)
	}
}

// With neither a trace id nor a subject, nothing tells one caller from the
// next, so nothing is kept: also when the transport adds a subject the client
// cannot see.
func TestNoIdentityIsNotCached(t *testing.T) {
	f := newFake(t)
	f.bySubject = map[string]map[string]string{"beta": {"alice": "true", "bob": "false"}}
	subject := "alice"
	c, _ := newClient(t, f, func(o *Options) {
		o.HTTP = &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			r.Header.Set("X-Qits-On-Behalf-Of", subject)
			return http.DefaultTransport.RoundTrip(r)
		})}
	})
	ctx := context.Background()
	if v, _ := c.Bool(ctx, "beta"); !v {
		t.Fatal("alice got false")
	}
	subject = "bob"
	if v, _ := c.Bool(ctx, "beta"); v {
		t.Error("bob got alice's answer")
	}
	if f.count() != 2 || len(c.cache) != 0 {
		t.Errorf("%d calls and %d kept answers, want 2 and 0", f.count(), len(c.cache))
	}

	// OnBehalfOf set but empty: the same.
	empty, _ := newClient(t, f, func(o *Options) { o.OnBehalfOf = func(context.Context) string { return " " } })
	_, _ = empty.Bool(ctx, "on")
	_, _ = empty.Bool(ctx, "on")
	if len(empty.cache) != 0 {
		t.Error("an answer without trace or subject was kept")
	}
}
