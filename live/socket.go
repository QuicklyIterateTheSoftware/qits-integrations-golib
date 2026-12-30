package live

import (
	"bytes"
	"context"
	"errors"
	"time"
)

// Socket is a WebSocket that was accepted, for ServeSocket: a small part of what
// a WebSocket library has, so that this module needs none. Read and Write may run
// at the same time, and end with their context.
type Socket interface {
	// Read returns the next text message.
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
// It returns when the stream is over, and leaves the socket for the caller to
// close: nil when the client is gone or does not read, or Until has come;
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

	asked, read := make(chan []byte, 1), make(chan struct{})
	defer func() { // it must not use the socket once this has returned
		cancel()
		<-read
	}()
	go func() {
		defer close(read)
		defer cancel()
		for {
			message, err := socket.Read(ctx)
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
		} else {
			h.mu.Lock()
			s.again(sub.Sees)
			h.mu.Unlock()
		}
		if err := h.load(ctx, s, sub.State); err != nil {
			return over(err)
		}
		if message = h.send(ctx, socket, s, asked); message == nil {
			return over(nil)
		}
	}
}

// send writes what s gets until the client asks for something else, and returns
// that. It is nil when the stream is over.
func (h *Hub) send(ctx context.Context, socket Socket, s *subscriber, asked <-chan []byte) []byte {
	ping := time.NewTicker(PingEvery)
	defer ping.Stop()
	timer := time.NewTimer(PingEvery)
	defer timer.Stop()
	for {
		select { // a new list comes before the rows of the old one
		case message := <-asked:
			return message
		default:
		}
		now := time.Now()
		h.mu.Lock()
		frames, again := s.take(now)
		h.mu.Unlock()
		if len(frames) > 0 {
			if write(ctx, socket, frames) != nil {
				return nil
			}
			continue
		}
		if !again.IsZero() {
			timer.Reset(again.Sub(now))
		}
		select {
		case <-ctx.Done():
			return nil
		case message := <-asked:
			return message
		case <-s.wake:
		case <-timer.C:
		case <-ping.C:
			if write(ctx, socket, wire(envelope{Kind: kindPing})) != nil {
				return nil
			}
		}
	}
}

// write sends each of the events in frames as a message.
func write(ctx context.Context, socket Socket, frames []byte) error {
	for event := range bytes.SplitSeq(bytes.TrimSuffix(frames, []byte("\n\n")), []byte("\n\n")) {
		one, cancel := context.WithTimeout(ctx, Stall)
		err := socket.Write(one, bytes.TrimPrefix(event, []byte("data:")))
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}
