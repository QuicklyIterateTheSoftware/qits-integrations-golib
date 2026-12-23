package httpx

// CallerGone tells a request its caller cancelled from every other failure
// (qits-4800).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestOnlyTheCallersOwnCancellationIsACallerGone(t *testing.T) {
	left := func(ctx context.Context) context.Context {
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		return ctx
	}
	waits := func(ctx context.Context) context.Context { return ctx }
	wrapped := fmt.Errorf("read a row: %w", fmt.Errorf("timeout: %w", context.Canceled))
	for _, c := range []struct {
		name string
		ctx  func(context.Context) context.Context
		err  error
		want bool
	}{
		{"the caller left", left, context.Canceled, true},
		{"the caller left, the error is wrapped", left, wrapped, true},
		{"the caller left below a deadline of the server", func(ctx context.Context) context.Context {
			ctx, cancel := context.WithTimeout(left(ctx), time.Hour)
			t.Cleanup(cancel)
			return ctx
		}, context.Canceled, true},
		{"the call beneath was cancelled, the caller waits", waits, wrapped, false},
		{"the call beneath timed out, the caller waits", waits, context.DeadlineExceeded, false},
		{"the call beneath timed out, then the caller left", left, context.DeadlineExceeded, false},
		{"a real failure, and the caller left", left, errors.New("refused"), false},
		{"an error that only prints the cancellation", left, fmt.Errorf("x: %v", context.Canceled), false},
		{"no error", left, nil, false},
		{"the server's own deadline passed", func(ctx context.Context) context.Context {
			ctx, cancel := context.WithDeadline(ctx, time.Unix(1, 0))
			t.Cleanup(cancel)
			return ctx
		}, context.DeadlineExceeded, false},
		{"the server cancelled it and says why", func(ctx context.Context) context.Context {
			ctx, cancel := context.WithCancelCause(ctx)
			cancel(errors.New("shutting down"))
			return ctx
		}, context.Canceled, false},
		{"the body was too large, and the caller left", left, &http.MaxBytesError{Limit: 1}, false},
		{"the body broke off", waits, io.ErrUnexpectedEOF, false},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		if got := CallerGone(r.WithContext(c.ctx(r.Context())), c.err); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// verdict is what a door saw when its request ended.
type verdict struct {
	err    error
	gone   bool
	ctxErr error
}

// serveDoor runs door behind Middleware, over HTTP/1 or HTTP/2.
func serveDoor(t *testing.T, h2 bool, door func(*http.Request) error) (*httptest.Server, <-chan verdict) {
	t.Helper()
	seen := make(chan verdict, 1)
	srv := httptest.NewUnstartedServer(Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := door(r)
		seen <- verdict{err, CallerGone(r, err), r.Context().Err()}
	})))
	if h2 {
		srv.EnableHTTP2 = true
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	return srv, seen
}

func await[T any](t *testing.T, c <-chan T) (v T) {
	t.Helper()
	select {
	case v = <-c:
	case <-time.After(30 * time.Second):
		t.Fatal("nothing came")
	}
	return v
}

// A caller hangs up over a real connection while the door waits for a call
// beneath, made with this library's client.
func TestACallerWhoHangsUpDuringACallBeneath(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("http2=%v", h2), func(t *testing.T) {
			reached := make(chan struct{}, 1)
			beneath := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached <- struct{}{}
				<-r.Context().Done()
			}))
			t.Cleanup(beneath.Close)
			srv, seen := serveDoor(t, h2, func(r *http.Request) error {
				req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, beneath.URL, nil)
				res, err := NewClient(nil).Do(req)
				if err == nil {
					res.Body.Close()
				}
				return err
			})
			ctx, hangUp := context.WithCancel(context.Background())
			defer hangUp()
			go func() {
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
				if res, err := srv.Client().Do(req); err == nil {
					res.Body.Close()
				}
			}()
			await(t, reached)
			hangUp()
			if v := await(t, seen); !v.gone {
				t.Fatalf("the caller hung up, and it reads as a fault: %v (context %v)", v.err, v.ctxErr)
			}
		})
	}
}

// A caller who leaves in the middle of its body is a read error of net/http,
// not a cancellation: the door that reads the body answers it.
func TestABodyThatBreaksOffIsNoCancellation(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("http2=%v", h2), func(t *testing.T) {
			reading := make(chan struct{})
			srv, seen := serveDoor(t, h2, func(r *http.Request) error {
				if _, err := io.ReadFull(r.Body, make([]byte, 4)); err != nil {
					return err
				}
				close(reading)
				_, err := io.Copy(io.Discard, r.Body)
				return err
			})
			body, feed := io.Pipe()
			ctx, hangUp := context.WithCancel(context.Background())
			defer hangUp()
			go func() {
				req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, body)
				if res, err := srv.Client().Do(req); err == nil {
					res.Body.Close()
				}
			}()
			if _, err := feed.Write([]byte("some")); err != nil {
				t.Fatal(err)
			}
			await(t, reading)
			hangUp()
			v := await(t, seen)
			if v.err == nil || v.gone {
				t.Fatalf("err %v, gone %v (context %v)", v.err, v.gone, v.ctxErr)
			}
		})
	}
}

// Shutdown lets a request finish: it cancels none.
func TestAShutdownCancelsNoRequest(t *testing.T) {
	running, finish := make(chan struct{}), make(chan struct{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	seen := make(chan error, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(running)
		<-finish
		seen <- r.Context().Err()
	})}
	go srv.Serve(ln)
	defer srv.Close()
	go func() {
		if res, err := http.Get("http://" + ln.Addr().String()); err == nil {
			res.Body.Close()
		}
	}()
	await(t, running)
	stop, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := srv.Shutdown(stop); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the shutdown did not wait: %v", err)
	}
	close(finish)
	if err := await(t, seen); err != nil {
		t.Fatalf("the shutdown cancelled a running request: %v", err)
	}
}
