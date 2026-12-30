package live

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"
)

// Subscription is what one stream carries.
type Subscription struct {
	// Sees decides which frames this subscriber may have. It is asked for
	// every frame, those of State too, and there is no stream without it. It
	// runs while the hub is locked: it only compares, and does not call the
	// hub.
	Sees func(Frame) bool
	// State reads the present rows. It is called once the stream is
	// subscribed, so that no change falls between. Nil: there are none, as for
	// a stream of touched kinds only.
	State func(ctx context.Context) ([]Frame, error)
	// Until ends the stream: the expiry of the caller's token. Zero: it goes
	// on. The reader dials again, with a new token.
	Until time.Time
	// List is a number that the client of ServeSocket gave with this list. Its
	// ready says it again, as "list", so that the client knows which one is
	// complete. Zero is not sent, and Serve has no use for it.
	List int64
}

// Serve answers r with the stream and returns when it is over: the reader is
// gone or does not read, Until has come, or the hub's context has ended.
//
// An error means that nothing is written yet, and the caller answers:
// ErrTooMany, ErrClosed (both 503), or what State returned.
func (h *Hub) Serve(w http.ResponseWriter, r *http.Request, sub Subscription) error {
	if sub.Sees == nil {
		return errors.New("live: a subscription without Sees")
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(h.ctx, cancel)()

	s, err := h.subscribe(sub.Sees)
	if err != nil {
		return err
	}
	defer h.unsubscribe(s)
	if err := h.load(ctx, s, sub.State); err != nil {
		if h.ctx.Err() != nil {
			return ErrClosed
		}
		return err
	}
	if !sub.Until.IsZero() {
		var stop context.CancelFunc
		ctx, stop = context.WithDeadline(ctx, sub.Until)
		defer stop()
	}

	out := open(ctx, w, r)
	defer out.close()
	if r.Method == http.MethodHead {
		return nil
	}
	// What a browser waits before it dials again. Not the same for all, since
	// a deployment ends all streams at once.
	if err := out.write(fmt.Appendf(nil, "retry:%d\n\n", 1000+rand.IntN(2000))); err != nil {
		if errors.Is(err, http.ErrNotSupported) {
			h.opts.Log.Error("a live stream cannot be flushed: a middleware's ResponseWriter has no Unwrap", "path", r.URL.Path)
		}
		return nil
	}
	h.stream(ctx, out, s)
	return nil
}

func (h *Hub) load(ctx context.Context, s *subscriber, read func(context.Context) ([]Frame, error)) error {
	var state []*entry
	if read != nil {
		frames, err := read(ctx)
		if err != nil {
			return err
		}
		for _, f := range frames {
			e, err := h.encode(f)
			if err != nil {
				return err // a state without the row would say that it ended
			}
			state = append(state, e)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s.load(state)
	return nil
}

func (h *Hub) stream(ctx context.Context, out *writer, s *subscriber) {
	ping := time.Now().Add(PingEvery)
	timer := time.NewTimer(PingEvery)
	defer timer.Stop()
	for ctx.Err() == nil {
		now := time.Now()
		h.mu.Lock()
		frames, again := s.take(now)
		h.mu.Unlock()
		if !now.Before(ping) {
			frames = append(frames, wire(envelope{Kind: kindPing})...)
			ping = now.Add(PingEvery)
		}
		if len(frames) > 0 {
			if out.write(frames) != nil {
				return
			}
			continue
		}
		if again.IsZero() || ping.Before(again) {
			again = ping
		}
		timer.Reset(again.Sub(now))
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-timer.C:
		}
	}
}

// writer writes to one reader, with a deadline for each write, and breaks a
// write off when the stream's context ends.
type writer struct {
	w    http.ResponseWriter
	rc   *http.ResponseController
	ctx  context.Context
	stop func()

	mu      sync.Mutex
	writing bool
	failed  bool
}

// open answers 200 with the stream's headers.
func open(ctx context.Context, w http.ResponseWriter, r *http.Request) *writer {
	head := w.Header()
	head.Set("Content-Type", "text/event-stream")
	head.Set("Cache-Control", "no-cache, no-transform") // no proxy compresses it, and so holds it back
	head.Set("X-Accel-Buffering", "no")
	if r.ProtoMajor == 1 {
		// The write deadlines stay on the connection, so no other request may
		// use it. On HTTP/2 they are the stream's.
		head.Set("Connection", "close")
	}
	w.WriteHeader(http.StatusOK)
	out := &writer{w: w, rc: http.NewResponseController(w), ctx: ctx}
	broken := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(broken)
		out.mu.Lock()
		defer out.mu.Unlock()
		if out.writing {
			deadline := time.Now()
			if r.ProtoMajor >= 2 {
				// On HTTP/2, an already-elapsed write deadline immediately resets
				// the stream (RST_STREAM INTERNAL_ERROR), even when Flush has
				// already succeeded. Leave a second for a healthy write to finish
				// and close with EOF while still aborting a stuck write.
				deadline = deadline.Add(time.Second)
			}
			_ = out.rc.SetWriteDeadline(deadline)
		}
	})
	out.stop = func() {
		if !stop() {
			<-broken // it must not use w once the handler has returned
		}
	}
	return out
}

func (o *writer) write(b []byte) error {
	o.mu.Lock()
	if err := o.ctx.Err(); err != nil {
		o.mu.Unlock()
		return err
	}
	o.writing = true
	_ = o.rc.SetWriteDeadline(time.Now().Add(Stall))
	o.mu.Unlock()

	_, err := o.w.Write(b)
	if err == nil {
		err = o.rc.Flush()
	}

	o.mu.Lock()
	defer o.mu.Unlock()
	o.writing, o.failed = false, err != nil
	if err == nil {
		// HTTP/2 ends the stream when the deadline passes, also with nothing to write.
		_ = o.rc.SetWriteDeadline(time.Time{})
	}
	return err
}

// close leaves the server a second to end the answer.
func (o *writer) close() {
	o.stop()
	if !o.failed {
		_ = o.rc.SetWriteDeadline(time.Now().Add(time.Second))
	}
}
