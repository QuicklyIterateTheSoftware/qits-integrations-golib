package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func proxyTo(behind *httptest.Server) http.Handler {
	u, err := url.Parse(behind.URL)
	if err != nil {
		panic(err)
	}
	p := httputil.NewSingleHostReverseProxy(u)
	p.Transport = behind.Client().Transport
	return p
}

// view is what a listening service holds: the rows, and what it was told.
type view struct {
	mu    sync.Mutex
	rows  map[string]string
	lost  []error
	at    []time.Duration // of each loss
	ready int
	began time.Time
}

func (v *view) options(srv *httptest.Server) ListenOptions {
	v.rows, v.began = map[string]string{}, time.Now()
	return ListenOptions{
		URL:  "http://live.test/system/api/live",
		HTTP: srv.Client(),
		Frame: func(m Message) {
			v.mu.Lock()
			defer v.mu.Unlock()
			if m.Gone {
				delete(v.rows, m.ID)
			} else {
				v.rows[m.ID] = string(m.Row)
			}
		},
		Ready: func(s State) {
			v.mu.Lock()
			defer v.mu.Unlock()
			v.ready++
			for id := range v.rows {
				if !s.Has("lease", id) {
					delete(v.rows, id)
				}
			}
		},
		Lost: func(err error) {
			v.mu.Lock()
			defer v.mu.Unlock()
			v.lost, v.at = append(v.lost, err), append(v.at, time.Since(v.began))
		},
	}
}

func (v *view) has(t *testing.T, want map[string]string) {
	t.Helper()
	v.mu.Lock()
	defer v.mu.Unlock()
	if !maps.Equal(v.rows, want) {
		t.Fatalf("holds %v, not %v", v.rows, want)
	}
}

func (v *view) losses() []error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]error(nil), v.lost...)
}

// listen runs Listen until the returned stop, which checks that it ended well.
func listen(t *testing.T, o ListenOptions) (stop func()) {
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Listen(ctx, o) }()
	return func() {
		cancel()
		began := time.Now()
		if err := <-done; err != nil || time.Since(began) != 0 {
			t.Error(err, time.Since(began))
		}
	}
}

// What changes and what ends while the connection is away is there after the
// reconnect, whether the token ended the stream or the network.
func TestAReconnectLosesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		table := map[string]string{"a": "1", "b": "1"}
		hub := NewHub(t.Context(), Options{})
		var cut context.CancelFunc
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithCancel(r.Context())
			mu.Lock()
			cut = cancel
			mu.Unlock()
			err := hub.Serve(w, r.WithContext(ctx), Subscription{Sees: all, Until: time.Now().Add(10 * time.Minute), State: func(context.Context) ([]Frame, error) {
				mu.Lock()
				defer mu.Unlock()
				var out []Frame
				for id, v := range table {
					out = append(out, row("lease", id, json.RawMessage(v)))
				}
				return out, nil
			}})
			if err != nil {
				t.Error(err)
			}
			panic(http.ErrAbortHandler) // the connection breaks
		}))
		var v view
		stop := listen(t, v.options(srv))
		synctest.Wait()
		v.has(t, map[string]string{"a": "1", "b": "1"})
		for round := range 5 {
			mu.Lock()
			cut()
			mu.Unlock()
			synctest.Wait()
			mu.Lock()
			delete(table, "b")
			table["a"] = fmt.Sprint(round)
			table[fmt.Sprint("new", round)] = "1"
			want := maps.Clone(table)
			mu.Unlock()
			hub.Publish(row("lease", "a", round), gone("lease", "b")) // nobody hears it
			time.Sleep(time.Second)
			synctest.Wait()
			v.has(t, want)
		}
		time.Sleep(55 * time.Minute) // five tokens
		synctest.Wait()
		hub.Publish(row("lease", "a", 99))
		synctest.Wait()
		stop()
		if v.rows["a"] != "99" || v.ready != 1+5+5 || len(v.lost) != 5+5 {
			t.Fatal(v.rows, v.ready, v.lost)
		}
	})
}

func TestAnOlderServiceHasNoStreamYet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{})
		var calls atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch calls.Add(1) {
			case 1:
				http.NotFound(w, r)
			case 2:
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = io.WriteString(w, "<html>the web app's page</html>")
			default:
				_ = hub.Serve(w, r, Subscription{Sees: all, State: rows(row("lease", "a", 1))})
			}
		}))
		var v view
		stop := listen(t, v.options(srv))
		time.Sleep(29 * time.Second)
		synctest.Wait()
		if lost := v.losses(); calls.Load() != 1 || len(lost) != 1 || !errors.Is(lost[0], ErrNotSupported) {
			t.Fatal(calls.Load(), lost)
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		stop()
		if calls.Load() != 3 || !errors.Is(v.lost[1], ErrNotSupported) || v.ready != 1 {
			t.Fatal(calls.Load(), v.lost, v.ready)
		}
		v.has(t, map[string]string{"a": "1"})
	})
}

func TestASilentConnectionIsLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(wire(envelope{Kind: kindReady}))
			_ = http.NewResponseController(w).Flush()
			time.Sleep(40 * time.Second)
			_, _ = w.Write(wire(envelope{Kind: kindPing}))
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done() // the proxy between is gone, and nobody says so
		}))
		var v view
		stop := listen(t, v.options(srv))
		time.Sleep(100*time.Second - time.Millisecond)
		synctest.Wait()
		if lost := v.losses(); len(lost) != 0 {
			t.Fatal("left too early:", lost)
		}
		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		stop()
		if len(v.lost) != 1 || !errors.Is(v.lost[0], ErrSilent) {
			t.Fatal(v.lost, v.at)
		}
	})
}

// A stream that lives has no end of its own: not the client's Timeout, and
// not a callback that takes long.
func TestALivingStreamIsKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{})
		srv := httptest.NewTestServer(t, answers(hub, fixed(Subscription{Sees: all})))
		var v view
		o := v.options(srv)
		o.HTTP.Timeout = 30 * time.Second
		put := o.Frame
		o.Frame = func(m Message) { time.Sleep(2 * time.Minute); put(m) }
		stop := listen(t, o)
		synctest.Wait()
		hub.Publish(row("lease", "a", 1))
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		v.has(t, map[string]string{"a": "1"})
		stop()
		if len(v.lost) != 0 || o.HTTP.Timeout != 30*time.Second {
			t.Fatal(v.lost, v.at)
		}
	})
}

func TestTheWaitGrowsAndStartsAgainAfterAConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var at []time.Time
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			at = append(at, time.Now())
			if len(at) != 9 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(wire(envelope{Kind: kindReady}))
			_, _ = io.WriteString(w, `data:{"kind":"lease","id":"half","row":1}`+"\n") // it breaks off
		}))
		var v view
		stop := listen(t, v.options(srv))
		time.Sleep(10 * time.Minute)
		stop()
		for n, most := range []int{1, 2, 4, 8, 16, 30, 30, 30, 1, 2, 4} {
			longest := time.Duration(most) * time.Second
			if wait := at[n+1].Sub(at[n]); wait < longest/2 || wait >= longest {
				t.Errorf("wait %d is %v, not %v to %v", n+1, wait, longest/2, longest)
			}
		}
		if v.ready != 1 || !strings.Contains(v.lost[0].Error(), "503") || !errors.Is(v.lost[8], io.EOF) {
			t.Fatal(v.ready, v.lost)
		}
		v.has(t, map[string]string{})
	})
}

func TestListenRefusesWhatCannotWork(t *testing.T) {
	good := ListenOptions{URL: "https://system.test/live", HTTP: http.DefaultClient, Frame: func(Message) {}}
	noURL, noHTTP, noFrame := good, good, good
	noURL.URL, noHTTP.HTTP, noFrame.Frame = "system.test/live", nil, nil
	for _, o := range []ListenOptions{noURL, noHTTP, noFrame, {}} {
		if Listen(t.Context(), o) == nil {
			t.Errorf("%+v", o)
		}
	}
}
