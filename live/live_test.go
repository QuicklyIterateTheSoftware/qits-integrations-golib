package live

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// synctest gives these tests its clock, and fails one that leaves a goroutine
// behind.

func all(Frame) bool { return true }

func row(kind, id string, v any) Frame { return Frame{Kind: kind, ID: id, Row: v} }

func gone(kind, id string) Frame { return Frame{Kind: kind, ID: id, Gone: true} }

func rows(frames ...Frame) func(context.Context) ([]Frame, error) {
	return func(context.Context) ([]Frame, error) { return frames, nil }
}

// answers serves hub with the subscription sub, and answers its errors.
func answers(hub *Hub, sub func(*http.Request) Subscription) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch err := hub.Serve(w, r, sub(r)); {
		case errors.Is(err, ErrClosed), errors.Is(err, ErrTooMany):
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
		case err != nil:
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
}

func fixed(sub Subscription) func(*http.Request) Subscription {
	return func(*http.Request) Subscription { return sub }
}

// narrow gives the connections of srv's client a buffer of 64 KiB, as the
// network has one, so that a reader that does not read holds the writer up.
func narrow(t *testing.T, srv *httptest.Server) *httptest.Server {
	t.Helper()
	tr := srv.Client().Transport.(*http.Transport)
	connect := tr.DialContext
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := connect(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		b, ok := c.(interface{ SetReadBufferSize(int) })
		if !ok {
			return nil, errors.New("httptest's network has no SetReadBufferSize any more")
		}
		b.SetReadBufferSize(64 << 10)
		return c, nil
	}
	return srv
}

type reader struct {
	t     *testing.T
	res   *http.Response
	lines *bufio.Reader
	leave context.CancelFunc
}

func dial(t *testing.T, srv *httptest.Server, path string) *reader {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://live.test"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r := &reader{t: t, res: res, lines: bufio.NewReader(res.Body), leave: cancel}
	t.Cleanup(func() { cancel(); res.Body.Close() })
	return r
}

// next is the data of the next frame, "" at the end of the stream.
func (r *reader) next() string {
	r.t.Helper()
	for {
		line, err := r.lines.ReadString('\n')
		if err != nil {
			return ""
		}
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			return strings.TrimSpace(data)
		}
	}
}

func (r *reader) want(frames ...string) {
	r.t.Helper()
	for _, want := range frames {
		if got := r.next(); got != want {
			r.t.Fatalf("got  %.200s\nwant %.200s", got, want)
		}
	}
}

const (
	isReady = `{"kind":"ready"}`
	isPing  = `{"kind":"ping"}`
)

func TestAStreamHasTheStateThenReadyThenEachChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{})
		srv := httptest.NewTestServer(t, answers(hub, fixed(Subscription{Sees: all, State: rows(row("lease", "a", 1), row("lease", "b", 1))})))
		r := dial(t, srv, "/")
		r.want(`{"kind":"lease","id":"a","row":1}`, `{"kind":"lease","id":"b","row":1}`, isReady)
		hub.Publish(row("lease", "b", 2), row("lease", "c", map[string]string{"text": "two\nlines <&>"}))
		r.want(`{"kind":"lease","id":"b","row":2}`, `{"kind":"lease","id":"c","row":{"text":"two\nlines \u003c\u0026\u003e"}}`)
		hub.Publish(gone("lease", "a"))
		r.want(`{"kind":"lease","id":"a","gone":true}`)
		hub.Publish(row("lease", "b", 2)) // nothing new
		hub.Publish(row("lease", "b", 3))
		r.want(`{"kind":"lease","id":"b","row":3}`)
	})
}

// What is published while the state is read is not lost, and the older state
// does not cover it.
func TestAChangeDuringTheReadOfTheStateCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{})
		sees := func(f Frame) bool { return f.Scope != "other" }
		srv := httptest.NewTestServer(t, answers(hub, fixed(Subscription{Sees: sees, State: func(context.Context) ([]Frame, error) {
			hub.Publish(row("lease", "changed", "new"), gone("lease", "ended"), row("lease", "begun", "new"),
				Frame{Kind: "lease", ID: "moved", Row: "new", Scope: "other"},
				Frame{Kind: "lease", ID: "late", Row: "old", Rev: 4}, gone("lease", "never seen"))
			return []Frame{row("lease", "same", "old"), row("lease", "changed", "old"), row("lease", "ended", "old"),
				row("lease", "moved", "old"), {Kind: "lease", ID: "late", Row: "new", Rev: 5}}, nil
		}})))
		r := dial(t, srv, "/")
		r.want(`{"kind":"lease","id":"changed","row":"new"}`, `{"kind":"lease","id":"begun","row":"new"}`,
			`{"kind":"lease","id":"late","row":"new"}`, `{"kind":"lease","id":"same","row":"old"}`, isReady)
	})
}

func TestASubscriberGetsOnlyWhatItSees(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{})
		srv := httptest.NewTestServer(t, answers(hub, func(r *http.Request) Subscription {
			owner := r.URL.Query().Get("owner")
			return Subscription{
				Sees:  func(f Frame) bool { return f.Scope == owner },
				State: rows(Frame{Kind: "lease", ID: "a", Row: 1, Scope: "release"}, Frame{Kind: "lease", ID: "x", Row: 1, Scope: "secret"}),
			}
		}))
		r := dial(t, srv, "/?owner=release")
		r.want(`{"kind":"lease","id":"a","row":1}`, isReady)
		hub.Publish(Frame{Kind: "lease", ID: "y", Row: 1, Scope: "secret"}, Frame{Kind: "lease", ID: "z", Row: 1})
		hub.Publish(gone("lease", "x"), gone("lease", "y")) // not even that there was one
		hub.Touch("requests", "secret", "r-1")
		hub.Touch("requests", "release", "r-2")
		r.want(`{"kind":"requests","ids":["r-2"]}`)
		// A row that goes to another owner has ended for this one.
		hub.Publish(Frame{Kind: "lease", ID: "a", Row: "secret", Scope: "secret"})
		r.want(`{"kind":"lease","id":"a","gone":true}`)
		hub.Publish(Frame{Kind: "lease", ID: "a", Row: "secret", Scope: "secret"})
		hub.Publish(Frame{Kind: "lease", ID: "end", Row: 1, Scope: "release"})
		r.want(`{"kind":"lease","id":"end","row":1}`)
	})
}

func TestNoScopeNoStream(t *testing.T) {
	hub := NewHub(t.Context(), Options{})
	w := httptest.NewRecorder()
	if err := hub.Serve(w, httptest.NewRequest("GET", "/", nil), Subscription{}); err == nil || w.Body.Len() > 0 || hub.Open() != 0 {
		t.Fatal(err, w.Body)
	}
}

// A state that cannot be read, or has a row that cannot be sent, is an error
// and no stream: a stream would say that the rows ended.
func TestAStateThatFailsIsNoStream(t *testing.T) {
	hub := NewHub(t.Context(), Options{})
	for name, state := range map[string]func(context.Context) ([]Frame, error){
		"read":   func(context.Context) ([]Frame, error) { return nil, errors.New("no database") },
		"row":    rows(row("lease", "a", make(chan int))),
		"kind":   rows(row("ready", "a", 1)),
		"no id":  rows(row("lease", "", 1)),
		"noname": rows(row("", "a", 1)),
	} {
		w := httptest.NewRecorder()
		if err := hub.Serve(w, httptest.NewRequest("GET", "/", nil), Subscription{Sees: all, State: state}); err == nil || w.Body.Len() > 0 || hub.Open() != 0 {
			t.Errorf("%s: %v %s", name, err, w.Body)
		}
	}
}

func big(n int) string { return fmt.Sprintf("%06d", n) + strings.Repeat("x", 100_000) }

// A reader that does not read holds up no publisher, and gets the last state
// of every row when it reads again.
func TestASlowReaderGetsTheNewestOfEachRow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{})
		srv := narrow(t, httptest.NewTestServer(t, answers(hub, fixed(Subscription{Sees: all}))))
		r := dial(t, srv, "/")
		r.want(isReady)
		began := time.Now()
		for n := range 200 {
			hub.Publish(row("step", "hot", big(n)), row("step", fmt.Sprint("s", n%5), big(n)))
			synctest.Wait() // the stream writes as far as it can
		}
		hub.Publish(gone("step", "s0"))
		if took := time.Since(began); took != 0 {
			t.Fatalf("publishing waited %v", took)
		}
		time.Sleep(Stall / 2)
		frames, last := 0, map[string]string{}
		for {
			data := r.next()
			if data == isPing {
				break
			}
			var e envelope
			if err := json.Unmarshal([]byte(data), &e); err != nil {
				t.Fatal(err)
			}
			frames++
			if e.Gone {
				last[e.ID] = "gone"
			} else {
				last[e.ID] = string(e.Row[1:7])
			}
		}
		if frames > 40 {
			t.Fatalf("%d frames: the unsent ones were kept", frames)
		}
		if last["hot"] != "000199" {
			t.Errorf("the hot row ended as %s", last["hot"])
		}
		for n := range 5 {
			want := fmt.Sprintf("%06d", 195+n)
			if n == 0 {
				want = "gone"
			}
			if got := last[fmt.Sprint("s", n)]; got != want {
				t.Errorf("s%d ended as %s, not %s", n, got, want)
			}
		}
	})
}

// fill publishes until the reader's connection is full.
func fill(hub *Hub) {
	for n := range 100 {
		hub.Publish(row("step", fmt.Sprint(n), big(n)))
		synctest.Wait()
	}
}

func TestAReaderThatStallsLosesTheConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{})
		srv := narrow(t, httptest.NewTestServer(t, answers(hub, fixed(Subscription{Sees: all}))))
		dial(t, srv, "/").want(isReady)
		fill(hub)
		time.Sleep(Stall - time.Millisecond)
		synctest.Wait()
		if hub.Open() != 1 {
			t.Fatal("ended too early")
		}
		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		if hub.Open() != 0 {
			t.Fatal("a stalled stream is still open")
		}
	})
}

func TestAReaderThatVanishesIsForgotten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{MaxStreams: 1})
		srv := httptest.NewTestServer(t, answers(hub, fixed(Subscription{Sees: all})))
		r := dial(t, srv, "/")
		r.want(isReady)
		if second := dial(t, srv, "/"); second.res.StatusCode != http.StatusServiceUnavailable {
			t.Fatal(second.res.StatusCode)
		}
		r.leave()
		synctest.Wait()
		if hub.Open() != 0 {
			t.Fatal("still open")
		}
		dial(t, srv, "/").want(isReady)
	})
}

func TestTouchedIdsComeAtMostOnceASecond(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{})
		srv := httptest.NewTestServer(t, answers(hub, fixed(Subscription{Sees: all, State: func(context.Context) ([]Frame, error) {
			hub.Touch("requests", nil, "early")
			return nil, nil
		}})))
		r := dial(t, srv, "/")
		r.want(isReady, `{"kind":"requests","ids":["early"]}`)
		began := time.Now()
		time.Sleep(50 * time.Millisecond)
		for n := range 20 { // two seconds
			hub.Touch("requests", nil, "a", fmt.Sprint(n/10), "a")
			time.Sleep(100 * time.Millisecond)
			if n == 0 {
				hub.Publish(row("step", "s", 1)) // another kind does not wait
				r.want(`{"kind":"step","id":"s","row":1}`)
			}
		}
		r.want(`{"kind":"requests","ids":["a","0"]}`, `{"kind":"requests","ids":["a","1"]}`)
		if took := time.Since(began); took != 2050*time.Millisecond {
			t.Fatal(took)
		}
		hub.Touch("requests", nil) // names nothing
		hub.Touch("ping", nil, "a")
		time.Sleep(5 * time.Second)
		hub.Touch("requests", nil, "late")
		r.want(`{"kind":"requests","ids":["late"]}`)
		if took := time.Since(began); took != 7050*time.Millisecond {
			t.Fatal("after a quiet second it goes out at once, not after", took)
		}
	})
}

func TestAPingEvery25Seconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{})
		srv := httptest.NewTestServer(t, answers(hub, fixed(Subscription{Sees: all})))
		r := dial(t, srv, "/")
		r.want(isReady)
		began := time.Now()
		r.want(isPing, isPing)
		if took := time.Since(began); took != 2*PingEvery {
			t.Fatal(took)
		}
	})
}

func TestAStreamEndsWithTheToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{})
		began := time.Now()
		srv := httptest.NewTestServer(t, answers(hub, fixed(Subscription{Sees: all, Until: began.Add(70 * time.Second)})))
		r := dial(t, srv, "/")
		r.want(isReady, isPing, isPing)
		if _, err := io.ReadAll(r.lines); err != nil { // the end is a proper one
			t.Fatal(err)
		}
		if took := time.Since(began); took != 70*time.Second || hub.Open() != 0 || !r.res.Close {
			t.Fatal(took, hub.Open(), r.res.Close)
		}
	})
}

// A deployment waits neither for a quiet stream nor for one that is stuck in
// a write, and a new one is refused.
func TestShutdownEndsEveryStreamAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		hub := NewHub(ctx, Options{Look: func(context.Context, time.Time) error { return nil }})
		srv := narrow(t, httptest.NewTestServer(t, answers(hub, fixed(Subscription{Sees: all}))))
		stuck, quiet := dial(t, srv, "/"), (*reader)(nil)
		stuck.want(isReady)
		fill(hub)
		quiet = dial(t, srv, "/")
		quiet.want(isReady)
		time.Sleep(time.Second)
		stop()
		synctest.Wait()
		if hub.Open() != 0 {
			t.Fatalf("%d streams are open after the shutdown", hub.Open())
		}
		if _, err := io.ReadAll(quiet.lines); err != nil {
			t.Fatal(err)
		}
		if late := dial(t, srv, "/"); late.res.StatusCode != http.StatusServiceUnavailable {
			t.Fatal(late.res.StatusCode)
		}
		down, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Config.Shutdown(down); err != nil {
			t.Fatal(err)
		}
	})
}

func TestAnOlderFrameDoesNotCoverANewerOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{})
		srv := httptest.NewTestServer(t, answers(hub, fixed(Subscription{Sees: all, State: rows(Frame{Kind: "step", ID: "a", Row: "5", Rev: 5})})))
		at := func(rev int64) Frame { return Frame{Kind: "step", ID: "a", Row: fmt.Sprint(rev), Rev: rev} }
		r := dial(t, srv, "/")
		r.want(`{"kind":"step","id":"a","row":"5"}`, isReady)
		hub.Publish(at(4))
		hub.Publish(at(7))
		hub.Publish(at(6))
		r.want(`{"kind":"step","id":"a","row":"7"}`)
		hub.Publish(Frame{Kind: "step", ID: "a", Gone: true, Rev: 8})
		hub.Publish(at(7)) // read before the end, published after
		r.want(`{"kind":"step","id":"a","gone":true}`)
		hub.Publish(at(9))
		r.want(`{"kind":"step","id":"a","row":"9"}`)
	})
}

func TestTheEndsAreForgottenAfterAWhile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{})
		for n := range 100 {
			hub.Publish(Frame{Kind: "step", ID: fmt.Sprint(n), Gone: true, Rev: 1})
			time.Sleep(10 * time.Second)
		}
		if n := len(hub.tombs); n > 15 {
			t.Fatal(n)
		}
	})
}

// Two instances on one database: what the other one wrote comes with a look,
// what this one published does not come twice.
func TestALookFindsWhatAnotherInstanceChanged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var hub *Hub
		var mu sync.Mutex
		var looks []time.Duration
		var reach []time.Duration
		began, fail := time.Now(), false
		hub = NewHub(t.Context(), Options{Look: func(_ context.Context, since time.Time) error {
			mu.Lock()
			defer mu.Unlock()
			looks, reach = append(looks, time.Since(began)), append(reach, since.Sub(began))
			if fail {
				return errors.New("no database")
			}
			hub.Publish(Frame{Kind: "step", ID: "mine", Row: 1, Rev: 1}, Frame{Kind: "step", ID: "theirs", Row: 1, Rev: 1})
			return nil
		}})
		srv := httptest.NewTestServer(t, answers(hub, fixed(Subscription{Sees: all})))
		time.Sleep(time.Hour) // nobody is connected
		if len(looks) != 0 {
			t.Fatal("it looked for nobody")
		}
		mu.Lock()
		began = time.Now()
		mu.Unlock()
		failing := func(now bool) {
			mu.Lock()
			defer mu.Unlock()
			fail = now
		}
		r := dial(t, srv, "/")
		r.want(isReady)
		hub.Publish(Frame{Kind: "step", ID: "mine", Row: 1, Rev: 1})
		r.want(`{"kind":"step","id":"mine","row":1}`, `{"kind":"step","id":"theirs","row":1}`)
		time.Sleep(time.Second) // at 6 s
		failing(true)
		time.Sleep(10 * time.Second) // the looks at 10 and 15 s fail
		failing(false)
		r.want(isPing) // at 25 s: nothing came twice
		r.leave()
		synctest.Wait()
		time.Sleep(time.Hour)
		if got, want := fmt.Sprint(looks), "[5s 10s 15s 20s 25s]"; got != want && got != "[5s 10s 15s 20s]" {
			t.Fatal(got)
		}
		if got, want := fmt.Sprint(reach[:4]), "[-10s -5s -5s -5s]"; got != want {
			t.Fatal(got, "want", want)
		}
	})
}

// Through a reverse proxy, over real connections with HTTP/1.1 and HTTP/2:
// each frame arrives before the next is made.
func TestAStreamThroughAProxy(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(fmt.Sprint("http2=", h2), func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			hub := NewHub(ctx, Options{})
			start := func(h http.Handler) *httptest.Server {
				srv := httptest.NewUnstartedServer(h)
				srv.EnableHTTP2 = h2
				srv.StartTLS()
				t.Cleanup(srv.Close)
				return srv
			}
			behind := start(answers(hub, fixed(Subscription{Sees: all, State: rows(row("step", "a", 0))})))
			front := start(proxyTo(behind))
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, front.URL, nil)
			res, err := front.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if h2 != (res.ProtoMajor == 2) || res.Header.Get("Content-Type") != "text/event-stream" ||
				res.Header.Get("Cache-Control") != "no-cache, no-transform" || res.Header.Get("X-Accel-Buffering") != "no" {
				t.Fatal(res.Proto, res.Header)
			}
			r := &reader{t: t, res: res, lines: bufio.NewReader(res.Body)}
			r.want(`{"kind":"step","id":"a","row":0}`, isReady)
			for n := 1; n < 50; n++ {
				hub.Publish(row("step", "a", n))
				r.want(fmt.Sprintf(`{"kind":"step","id":"a","row":%d}`, n))
			}
			stop()
			if _, err := io.ReadAll(r.lines); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// On HTTP/2 the server ends a stream whose write deadline passes, also when
// nothing is being written: a quiet stream lives on until its ping.
func TestAQuietStreamOutlivesTheWriteDeadlineOnHTTP2(t *testing.T) {
	t.Parallel()
	hub := NewHub(t.Context(), Options{})
	srv := httptest.NewUnstartedServer(answers(hub, fixed(Subscription{Sees: all})))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	res, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	r := &reader{t: t, res: res, lines: bufio.NewReader(res.Body)}
	r.want(isReady)
	time.Sleep(Stall + time.Second)
	hub.Publish(row("step", "a", 1))
	r.want(`{"kind":"step","id":"a","row":1}`)
}

// A stuck write is broken off on HTTP/2 too, where the deadline is the
// stream's.
func TestShutdownBreaksAStuckWriteOnHTTP2(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	hub := NewHub(ctx, Options{})
	served := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(served)
		_ = hub.Serve(w, r, Subscription{Sees: all, State: rows(row("step", "a", strings.Repeat("x", 20<<20)))})
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	res, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	stop()
	select {
	case <-served:
	case <-time.After(Stall / 2):
		t.Fatal("the shutdown waits for the write")
	}
}

type flushCancelWriter struct {
	http.ResponseWriter
	flushes     int
	cancelling  atomic.Bool
	deadlineSet chan struct{}
	once        sync.Once
	cancel      context.CancelFunc
}

func (w *flushCancelWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *flushCancelWriter) SetWriteDeadline(d time.Time) error {
	err := http.NewResponseController(w.ResponseWriter).SetWriteDeadline(d)
	if w.cancelling.Load() {
		w.once.Do(func() { close(w.deadlineSet) })
	}
	return err
}

func (w *flushCancelWriter) Flush() {
	_ = http.NewResponseController(w.ResponseWriter).Flush()
	w.flushes++
	if w.flushes == 2 {
		w.cancelling.Store(true)
		w.cancel()
		select {
		case <-w.deadlineSet:
		case <-time.After(time.Second):
		}
	}
}

// On HTTP/2, ending the stream while a healthy write is finishing closes it
// cleanly with EOF rather than resetting it with RST_STREAM (INTERNAL_ERROR).
func TestShutdownDuringAWriteClosesCleanlyOnHTTP2(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	hub := NewHub(ctx, Options{})
	deadlineSet := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wrapped := &flushCancelWriter{
			ResponseWriter: w,
			deadlineSet:    deadlineSet,
			cancel:         stop,
		}
		_ = hub.Serve(wrapped, r, Subscription{Sees: all})
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	res, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.ProtoMajor != 2 {
		t.Fatalf("got %s, want HTTP/2", res.Proto)
	}
	r := &reader{t: t, res: res, lines: bufio.NewReader(res.Body)}
	r.want(isReady)
	if _, err := io.ReadAll(r.lines); err != nil {
		t.Fatal(err)
	}
}

// Many publishers and many readers: each reader ends with the last state of
// every row.
func TestManyPublishersAndReaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const publishers, ids, changes, readers = 8, 5, 200, 10
		ctx, stop := context.WithCancel(t.Context())
		hub := NewHub(ctx, Options{})
		srv := httptest.NewTestServer(t, answers(hub, fixed(Subscription{Sees: all})))
		last := make([]map[string]string, readers)
		var reading, publishing sync.WaitGroup
		for n := range readers {
			last[n] = map[string]string{}
			r := dial(t, srv, "/")
			r.want(isReady)
			reading.Go(func() {
				for {
					var e envelope
					if json.Unmarshal([]byte(r.next()), &e) != nil {
						return
					}
					last[n][e.ID] = string(e.Row)
				}
			})
		}
		for p := range publishers {
			publishing.Go(func() {
				for c := 1; c <= changes; c++ {
					for id := range ids {
						hub.Publish(row("step", fmt.Sprint(p, "-", id), c))
					}
				}
			})
		}
		publishing.Wait()
		synctest.Wait()
		stop()
		reading.Wait()
		for n, rows := range last {
			if len(rows) != publishers*ids {
				t.Fatalf("reader %d has %d rows", n, len(rows))
			}
			for id, v := range rows {
				if v != fmt.Sprint(changes) {
					t.Fatalf("reader %d: %s ended as %s", n, id, v)
				}
			}
		}
	})
}
