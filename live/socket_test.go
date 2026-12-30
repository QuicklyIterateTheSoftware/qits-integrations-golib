package live

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// pipe is a socket whose client is the test. Its network holds one message.
type pipe struct {
	in, out chan string
	over    chan error // what ServeSocket returned
	closed  chan struct{}
	cut     bool // a Read was cancelled, and the connection with it
}

func (p *pipe) Read(ctx context.Context) ([]byte, error) {
	select {
	case <-p.closed:
		return nil, errors.New("closed")
	case <-ctx.Done():
		p.cut = true
		return nil, ctx.Err()
	case m, ok := <-p.in:
		if !ok {
			return nil, errors.New("the client is gone")
		}
		return []byte(m), nil
	}
}

func (p *pipe) Write(ctx context.Context, m []byte) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case p.out <- string(m):
		return nil
	}
}

// openSocket opens a socket whose messages are ids with a blank between them, out of state. A number is that of the list.
func openSocket(t *testing.T, hub *Hub, until time.Time, state func() []Frame) *pipe {
	p := &pipe{in: make(chan string), out: make(chan string, 1), over: make(chan error, 1), closed: make(chan struct{})}
	ctx, leave := context.WithCancel(t.Context())
	t.Cleanup(func() { leave(); <-p.closed })
	go func() {
		err := hub.ServeSocket(ctx, p, SocketOptions{Until: until, Subscribe: func(_ context.Context, m []byte) (Subscription, error) {
			if string(m) == "nonsense" {
				return Subscription{}, errNonsense
			}
			wanted := map[string]bool{}
			var list int64
			for _, id := range strings.Fields(string(m)) {
				if n, err := strconv.ParseInt(id, 10, 64); err == nil {
					list = n
				}
				wanted[id] = true
			}
			return Subscription{Sees: func(f Frame) bool { return wanted[f.ID] }, List: list, State: func(ctx context.Context) ([]Frame, error) { return state(), nil }}, nil
		}})
		time.Sleep(time.Millisecond) // whoever closes it takes a moment
		close(p.closed)
		p.over <- err
	}()
	return p
}

var errNonsense = errors.New("nonsense")

func (p *pipe) want(t *testing.T, frames ...string) {
	t.Helper()
	for _, want := range frames {
		synctest.Wait()
		select {
		case got := <-p.out:
			if got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		default:
			t.Fatalf("got nothing, want %s", want)
		}
	}
	synctest.Wait()
	select {
	case got := <-p.out:
		t.Fatalf("got %s too", got)
	default:
	}
}

func (p *pipe) ends(t *testing.T, want error) {
	t.Helper()
	time.Sleep(2 * time.Millisecond)
	synctest.Wait()
	if p.cut {
		t.Fatal("it cut the connection, so no close code arrives")
	}
	select {
	case err := <-p.over:
		if !errors.Is(err, want) {
			t.Fatalf("it ended with %v, want %v", err, want)
		}
	default:
		t.Fatal("it goes on")
	}
}

const ready = `{"kind":"ready"}`

func box(id string, v int) string { return fmt.Sprintf(`{"kind":"box","id":%q,"row":%d}`, id, v) }

func TestASocketChangesItsListWithoutANewConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{})
		present := []Frame{row("box", "a", 1), row("box", "b", 1), row("box", "c", 1)}
		p := openSocket(t, hub, time.Time{}, func() []Frame { return present })
		synctest.Wait()
		if hub.Open() != 0 {
			t.Fatal("it counts before it has asked for anything")
		}
		p.in <- "a b"
		p.want(t, box("a", 1), box("b", 1), ready)
		hub.Publish(row("box", "a", 2), row("box", "c", 2))
		p.want(t, box("a", 2))

		present = []Frame{row("box", "a", 2), row("box", "b", 1), row("box", "c", 2)}
		p.in <- "a c" // a is not sent again
		p.want(t, box("c", 2), `{"kind":"box","id":"b","gone":true}`, ready)
		hub.Publish(row("box", "b", 3), row("box", "c", 3))
		p.want(t, box("c", 3))
		p.in <- ""
		synctest.Wait()
		got := []string{<-p.out, <-p.out}
		if !strings.Contains(strings.Join(got, ""), `"a","gone"`) || !strings.Contains(strings.Join(got, ""), `"c","gone"`) {
			t.Fatalf("got %v", got)
		}
		p.want(t, ready)
		close(p.in)
		p.ends(t, nil)
		if hub.Open() != 0 {
			t.Fatal("a client that is gone is not forgotten")
		}
	})
}

// What was not sent when the list changed is not taken for what the client has.
func TestAListThatChangesWhileTheClientIsSlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{})
		present := []Frame{row("box", "a", 1), row("box", "b", 1), row("box", "c", 1)}
		p := openSocket(t, hub, time.Time{}, func() []Frame { return present })
		p.in <- "a"
		p.want(t, box("a", 1), ready)
		for v := 2; v <= 9; v++ {
			hub.Publish(row("box", "a", v))
			synctest.Wait()
		}
		// 2 is in the network, 3 is being written and the newest waits.
		present[0] = row("box", "a", 9)
		p.in <- "a b"
		p.want(t, box("a", 2), box("a", 3), box("a", 9), box("b", 1), ready)
	})
}

func TestASocketThatIsNotReadEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{})
		p := openSocket(t, hub, time.Time{}, func() []Frame { return []Frame{row("box", "a", 1), row("box", "b", 1)} })
		p.in <- "a b"
		quick := openSocket(t, hub, time.Time{}, func() []Frame { return nil })
		quick.in <- "b"
		quick.want(t, ready)
		hub.Publish(row("box", "b", 2)) // does not wait for p
		quick.want(t, box("b", 2))
		time.Sleep(Stall + time.Second)
		p.ends(t, nil)
	})
}

func TestTheEndsOfASocket(t *testing.T) {
	none := func() []Frame { return nil }
	for name, one := range map[string]struct {
		want error
		do   func(t *testing.T, p *pipe, shutdown func())
	}{
		"no list":  {ErrNothingAsked, func(_ *testing.T, _ *pipe, _ func()) { time.Sleep(SubscribeWithin + time.Second) }},
		"nonsense": {errNonsense, func(_ *testing.T, p *pipe, _ func()) { p.in <- "nonsense" }},
		"the token": {nil, func(t *testing.T, p *pipe, _ func()) {
			p.in <- "a"
			p.want(t, ready)
			p.pings(t, 2)
			time.Sleep(20 * time.Second)
		}},
		"a shutdown":    {ErrClosed, func(t *testing.T, p *pipe, shutdown func()) { p.in <- "a"; p.want(t, ready); shutdown() }},
		"no room":       {ErrTooMany, func(_ *testing.T, p *pipe, _ func()) { p.in <- "a" }},
		"later rubbish": {errNonsense, func(t *testing.T, p *pipe, _ func()) { p.in <- "a"; p.want(t, ready); p.in <- "nonsense" }},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, shutdown := context.WithCancel(t.Context())
				defer shutdown()
				hub := NewHub(ctx, Options{MaxStreams: 1})
				if name == "no room" {
					first := openSocket(t, hub, time.Time{}, none)
					first.in <- "a"
					first.want(t, ready)
				}
				p := openSocket(t, hub, time.Now().Add(time.Minute), none)
				one.do(t, p, shutdown)
				p.ends(t, one.want)
			})
		})
	}
}

func (p *pipe) pings(t *testing.T, n int) {
	t.Helper()
	for range n {
		time.Sleep(PingEvery)
		p.want(t, `{"kind":"ping"}`)
	}
}

func TestAStateThatFailsEndsTheSocket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broken := errors.New("no database")
		p := &pipe{in: make(chan string, 1), out: make(chan string, 1), over: make(chan error, 1), closed: make(chan struct{})}
		defer close(p.closed)
		p.in <- "a"
		p.over <- NewHub(t.Context(), Options{}).ServeSocket(t.Context(), p, SocketOptions{Subscribe: func(context.Context, []byte) (Subscription, error) {
			return Subscription{Sees: all, State: func(context.Context) ([]Frame, error) { return nil, broken }}, nil
		}})
		p.ends(t, broken)
	})
}

// Ids of the list before are not told after the ready of the next one, which has them as they are if it has them at all.
func TestATouchOfTheListBefore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{})
		p := openSocket(t, hub, time.Time{}, func() []Frame { return nil })
		p.in <- "a b"
		p.want(t, ready)
		hub.Touch("boxes", nil, "a")
		p.want(t, `{"kind":"boxes","ids":["a"]}`)
		hub.Touch("boxes", nil, "a", "b") // waits for the second to pass
		p.in <- "b"
		p.want(t, ready)
		time.Sleep(2 * TouchEvery)
		p.want(t)
		hub.Touch("boxes", nil, "a", "b")
		p.want(t, `{"kind":"boxes","ids":["b"]}`)
		close(p.in)
		p.ends(t, nil)
	})
}

// A touch while a large new list is on its way comes after its ready.
func TestATouchWaitsForReady(t *testing.T) {
	s := newSubscriber(all)
	s.load(nil)
	s.take(time.Now())
	s.again(all)
	s.load([]*entry{{Frame: Frame{Kind: "box", ID: "a"}, wire: make([]byte, batch)}})
	s.touch("boxes", "a")
	if out, _ := s.take(time.Now()); len(out) != batch {
		t.Fatalf("%s came before ready", out[batch:])
	}
}

func TestAnEmptyMessageIsNoEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &pipe{out: make(chan string, 1), over: make(chan error, 1), closed: make(chan struct{})}
		messages := make(chan []byte)
		go func() {
			p.over <- NewHub(t.Context(), Options{}).ServeSocket(t.Context(), nothing{p, messages}, SocketOptions{Subscribe: func(_ context.Context, m []byte) (Subscription, error) {
				if m == nil {
					return Subscription{}, errNonsense
				}
				return Subscription{Sees: all}, nil
			}})
		}()
		messages <- []byte("a")
		p.want(t, ready)
		messages <- nil
		p.ends(t, errNonsense)
		close(messages)
	})
}

// nothing passes nil on as a message, as an adapter may for a binary one.
type nothing struct {
	*pipe
	messages chan []byte
}

func (n nothing) Read(context.Context) ([]byte, error) {
	m, ok := <-n.messages
	if !ok {
		return nil, errors.New("closed")
	}
	return m, nil
}

// A row that is published while the state is read, which does not have it, is there. Also when the client has it already.
func TestARowThatIsPublishedWhileTheStateIsRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{})
		state := func() []Frame { return []Frame{row("box", "a", 1)} }
		p := openSocket(t, hub, time.Time{}, func() []Frame { return state() })
		p.in <- "a"
		p.want(t, box("a", 1), ready)
		state = func() []Frame {
			hub.Publish(row("box", "a", 1), row("box", "b", 1))
			return nil
		}
		p.in <- "a b"
		p.want(t, box("b", 1), ready)
		close(p.in)
		p.ends(t, nil)
	})
}

func TestReadySaysWhichList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := openSocket(t, NewHub(t.Context(), Options{}), time.Time{}, func() []Frame { return nil })
		p.in <- "a 7"
		p.want(t, `{"kind":"ready","list":7}`)
		p.in <- "a b 8"
		p.want(t, `{"kind":"ready","list":8}`)
		p.in <- "a"
		p.want(t, ready)
		close(p.in)
		p.ends(t, nil)
	})
}

// A message that is on its way when the service ends still arrives, and is not broken off with the connection.
func TestTheLastMessageIsNotBrokenOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, shutdown := context.WithCancel(t.Context())
		p := openSocket(t, NewHub(ctx, Options{}), time.Time{}, func() []Frame { return []Frame{row("box", "a", 1), row("box", "b", 1), row("box", "c", 1)} })
		p.in <- "a b c"
		synctest.Wait() // one is in the network, and one is being written
		shutdown()
		time.Sleep(time.Second / 2)
		p.want(t, box("a", 1), box("b", 1))
		p.ends(t, ErrClosed)
	})
}
