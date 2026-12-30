package live

import (
	"bytes"
	"context"
	"errors"
	"time"
)

// Socket is a WebSocket that was accepted, for ServeSocket: a small part of what
// a WebSocket library has, so that this module needs none. Read and Write may run
// at the same time.
//
// Many libraries, github.com/coder/websocket too, cut the connection when the
// context of a Read or Write ends, and then no close code arrives. So the context of
// Read never ends, and that of Write only when the client does not take the message.
type Socket interface {
	// Read returns the next text message. One Read may still wait when ServeSocket has
	// returned: closing the socket has to end it with an error.
	Read(ctx context.Context) ([]byte, error)
	// Write sends one text message.
	Write(ctx context.Context, message []byte) error
}

// SocketOptions are what ServeSocket needs beside the socket.
type SocketOptions struct {
	// Subscribe reads a message of the client: the whole of what the stream
	// carries from now on, so also what the caller may see. The Until of the
	// answer is not used. An error ends the stream.
	Subscribe func(ctx context.Context, message []byte) (Subscription, error)
	// Until ends the stream: the expiry of the caller's token. Zero: it goes on.
	Until time.Time
}

// ErrNothingAsked is ServeSocket's answer when the client does not say within
// SubscribeWithin what it wants.
var ErrNothingAsked = errors.New("live: nothing was subscribed")

// SubscribeWithin is how long a new socket may be open without a subscription.
const SubscribeWithin = 10 * time.Second

// ServeSocket carries the stream over a WebSocket whose client says what it
// wants, and can say something else without a new connection. The frames are
// those of Serve, each a message of its own. After every message of the client
// come the rows of the new list that it does not have as they are, then gone for
// those it had that are not in the list any more, then ready. When it asks faster than
// the state can be read, only its newest message counts.
//
// It returns when the stream is over, and the caller then has to close the socket,
// with the close code that fits: nil when the client is gone or does not read, or Until has come;
// ErrClosed when the hub's context has ended; ErrTooMany; ErrNothingAsked; or what
// Subscribe or State returned.
func (h *Hub) ServeSocket(ctx context.Context, socket Socket, opts SocketOptions) error {
	if !opts.Until.IsZero() {
		var stop context.CancelFunc
		ctx, stop = context.WithDeadline(ctx, opts.Until)
		defer stop()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(h.ctx, cancel)()

	asked := make(chan []byte, 1)
	go func() { // until the socket is closed: the client's answer to that is to be read too
		defer cancel()
		for {
			message, err := socket.Read(context.WithoutCancel(ctx))
			if err != nil {
				return
			}
			select {
			case <-asked: // nobody took the one before
			default:
			}
			asked <- message
		}
	}()

	over := func(err error) error {
		switch {
		case h.ctx.Err() != nil:
			return ErrClosed
		case ctx.Err() != nil:
			return nil
		}
		return err
	}
	var message []byte
	first := time.NewTimer(SubscribeWithin)
	defer first.Stop()
	select {
	case <-ctx.Done():
		return over(nil)
	case <-first.C:
		return ErrNothingAsked
	case message = <-asked:
	}
	var s *subscriber
	for {
		sub, err := opts.Subscribe(ctx, message)
		if err == nil && sub.Sees == nil {
			err = errors.New("live: a subscription without Sees")
		}
		if err != nil {
			return over(err)
		}
		if s == nil {
			if s, err = h.subscribe(sub.Sees); err != nil {
				return err
			}
			defer h.unsubscribe(s)
			s.list = sub.List // nobody else looks at it before load
		} else {
			h.mu.Lock()
			s.again(sub.Sees)
			s.list = sub.List
			h.mu.Unlock()
		}
		if err := h.load(ctx, s, sub.State); err != nil {
			return over(err)
		}
		var more bool
		if message, more = h.send(ctx, socket, s, asked); !more {
			return over(nil)
		}
	}
}

// send writes what s gets until the client asks for something else, and returns
// that. It answers false when the stream is over.
func (h *Hub) send(ctx context.Context, socket Socket, s *subscriber, asked <-chan []byte) ([]byte, bool) {
	ping := time.NewTicker(PingEvery)
	defer ping.Stop()
	timer := time.NewTimer(PingEvery)
	defer timer.Stop()
	for {
		select { // a new list comes before the rows of the old one
		case message := <-asked:
			return message, true
		default:
		}
		now := time.Now()
		h.mu.Lock()
		frames, again := s.take(now)
		h.mu.Unlock()
		if len(frames) > 0 {
			if write(ctx, socket, frames) != nil {
				return nil, false
			}
			continue
		}
		if !again.IsZero() {
			timer.Reset(again.Sub(now))
		}
		select {
		case <-ctx.Done():
			return nil, false
		case message := <-asked:
			return message, true
		case <-s.wake:
		case <-timer.C:
		case <-ping.C:
			if write(ctx, socket, wire(envelope{Kind: kindPing})) != nil {
				return nil, false
			}
		}
	}
}

// write sends each of the events in frames as a message. When ctx ends, the message
// that is on its way has a second more, as one that is broken off can cost the close code.
func write(ctx context.Context, socket Socket, frames []byte) error {
	for event := range bytes.SplitSeq(bytes.TrimSuffix(frames, []byte("\n\n")), []byte("\n\n")) {
		if err := ctx.Err(); err != nil {
			return err
		}
		one, cancel := context.WithTimeout(context.WithoutCancel(ctx), Stall)
		stop := context.AfterFunc(ctx, func() {
			select {
			case <-one.Done():
			case <-time.After(time.Second):
				cancel()
			}
		})
		err := socket.Write(one, bytes.TrimPrefix(event, []byte("data:")))
		stop()
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}
