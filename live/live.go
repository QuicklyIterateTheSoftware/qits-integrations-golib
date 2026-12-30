// Package live is a service's live event stream: what it holds in rows, told
// to whoever has a connection open, as it changes (qits-5566). A Hub serves
// the stream, Listen reads one from another service.
//
// It is for progress and measurements: the steps of a build, the memory of a
// lease. What another part or a person acts on later belongs on qits-events,
// which keeps it; this stream keeps nothing.
//
// # What a subscriber gets
//
// First the present rows, then ready, then each change. There is no replay and
// no cursor: after a reconnect the same comes again, and a row the reader held
// that is not in the state any more has ended.
//
// For each connection the Hub keeps the newest unsent frame of a row, not a
// queue. A slow reader misses states in between, never the last one, takes no
// more memory than there are rows, and holds nobody up who publishes.
//
// # On the wire
//
// Server-sent events without an event name, since the web app's event source
// (@qits/angular) passes on no others. The data is one JSON object:
//
//	{"kind":"lease","id":"l-1","row":{…}}   a row, new or changed
//	{"kind":"lease","id":"l-1","gone":true} the row ended, or left the subscriber's scope
//	{"kind":"requests","ids":["a","b"]}     these changed: read them (Hub.Touch)
//	{"kind":"ready"}                        the present state is complete
//	{"kind":"ping"}                         every 25 seconds
//
// # Serving every change of a row, by owner
//
// The operation has x-qits-raw in the API document, so its handler gets the
// ResponseWriter:
//
//	hub := live.NewHub(ctx, live.Options{}) // ctx: the service's, ended by SIGTERM
//
//	// after the commit, wherever a lease is written:
//	hub.Publish(live.Frame{Kind: "lease", ID: l.ID, Row: l, Rev: l.Version, Scope: l.OwnerApp})
//
//	func (a API) StreamLive(w http.ResponseWriter, r *http.Request) {
//		claims := auth.ClaimsFrom(r.Context())
//		err := a.Hub.Serve(w, r, live.Subscription{
//			Until: claims.ExpiresAt.Time,
//			Sees:  func(f live.Frame) bool { return f.Scope == ownerOf(claims) },
//			State: func(ctx context.Context) ([]live.Frame, error) { return a.liveLeases(ctx, claims) },
//		})
//		if err != nil {
//			refuse(w, err) // nothing is written yet: 503 for ErrTooMany and ErrClosed, else 500
//		}
//	}
//
// # Serving one page, or a list that is told which rows to read
//
//	type scope struct{ request, project string }
//
//	hub.Publish(live.Frame{Kind: "step", ID: s.ID, Row: s, Rev: s.Rev, Scope: scope{s.Request, s.Project}})
//	hub.Touch("requests", scope{project: s.Project}, s.Request, movedInTheQueue...)
//
//	// ?request=…  every change of one request
//	Sees: func(f live.Frame) bool { return f.Scope.(scope).request == request }
//	// ?project=…  at most one frame a second, with the ids
//	Sees: func(f live.Frame) bool { return f.Kind == "requests" && f.Scope.(scope).project == project }
//
// # Listening to another service
//
//	go live.Listen(ctx, live.ListenOptions{
//		URL:   system + "/system/api/live",
//		HTTP:  httpx.NewClient(tokens),
//		Frame: func(m live.Message) { views.put(m) },
//		Ready: func(s live.State) { views.endAllBut(s) },
//		Lost:  func(error) { views.markStale() },
//	})
package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"log/slog"
	"sync"
	"time"
)

const (
	// PingEvery is how often a stream carries a ping.
	PingEvery = 25 * time.Second
	// Stall is how long one write may take. A reader that is slower loses the
	// connection.
	Stall = 10 * time.Second
	// TouchEvery is the shortest time between two frames of a touched kind on
	// one connection.
	TouchEvery = time.Second
	// DefaultMaxStreams bounds the open streams of a hub.
	DefaultMaxStreams = 1024
	// DefaultLookEvery is how often Options.Look is called.
	DefaultLookEvery = 5 * time.Second

	// lookOverlap is how far a look reaches back before the last one: a row's
	// time is taken when its transaction writes, and is seen when it commits.
	lookOverlap = 10 * time.Second
	// lookTimeout bounds one look.
	lookTimeout = 30 * time.Second
	// tombFor is how long the hub remembers the Rev of a row that is gone.
	tombFor = time.Minute
)

// The kinds the stream itself uses. A Frame cannot have them.
const (
	kindReady = "ready"
	kindPing  = "ping"
)

var (
	// ErrTooMany is Serve's answer when Options.MaxStreams are open.
	ErrTooMany = errors.New("live: too many streams are open")
	// ErrClosed is Serve's answer when the hub's context has ended.
	ErrClosed = errors.New("live: the service is shutting down")
)

// Frame is one row as it is now, or its end.
type Frame struct {
	// Kind and ID name the row. "ready" and "ping" are no kinds.
	Kind, ID string
	// Row is the row as the service's read door answers it. It is turned into
	// JSON before Publish returns.
	Row any
	// Gone says that the row ended. A subscriber that holds the row is told,
	// and no other, so Scope is not needed. It replaces a row frame that is
	// not sent yet: do not send it behind a last state that readers must see.
	Gone bool
	// Rev orders the frames of a row: a frame with a lower Rev than one that
	// went out is dropped. It must grow with each change of the row, for
	// example a version column, or the time of the change in microseconds.
	// Zero: no order, the frame published last counts. A row that is published
	// from more than one goroutine, or by Options.Look too, needs it.
	Rev int64
	// Scope is what Subscription.Sees decides by, such as the row's owner. It
	// is never sent.
	Scope any
}

// Options configure NewHub. The zero value works.
type Options struct {
	// MaxStreams bounds the open streams; DefaultMaxStreams when zero.
	MaxStreams int
	// Look, when set, publishes what changed in the database since the given
	// time. It is for a service of which two instances run at once, as during
	// a deployment: Publish reaches only the streams of its own instance. It
	// is called while somebody is connected, one call at a time. A time is
	// repeated until a call succeeds, and the calls overlap by 10 seconds;
	// a row that did not change is not sent again. Its frames need a Rev.
	Look func(ctx context.Context, since time.Time) error
	// LookEvery is the time between two calls; DefaultLookEvery when zero.
	LookEvery time.Duration
	// Log defaults to slog.Default().
	Log *slog.Logger
}

// Hub passes the changes of a service's rows to the open streams. Create it
// with NewHub; it is safe for concurrent use.
type Hub struct {
	ctx  context.Context
	opts Options
	seed maphash.Seed

	mu       sync.Mutex
	subs     map[*subscriber]struct{}
	stopLook context.CancelFunc
	tombs    map[key]tomb
	swept    time.Time
}

type key struct{ kind, id string }

// tomb is the Rev a row had when it ended, so that a frame that was read
// before and published after does not bring it back.
type tomb struct {
	rev int64
	at  time.Time
}

// NewHub returns a hub whose streams end with ctx, at once: give it the
// context the service shuts down with, so that no deployment waits for a
// stream.
func NewHub(ctx context.Context, opts Options) *Hub {
	if opts.MaxStreams <= 0 {
		opts.MaxStreams = DefaultMaxStreams
	}
	if opts.LookEvery <= 0 {
		opts.LookEvery = DefaultLookEvery
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	return &Hub{ctx: ctx, opts: opts, seed: maphash.MakeSeed(),
		subs: map[*subscriber]struct{}{}, tombs: map[key]tomb{}}
}

// Open is how many streams are open.
func (h *Hub) Open() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// Publish tells the subscribers that see them that these rows changed. Call it
// after the commit: a stream that opens in between reads the row itself. It
// waits for no reader. A frame that cannot be sent (no kind, no id, a row that
// is no JSON) is logged and left out.
func (h *Hub) Publish(frames ...Frame) {
	listened := h.Open() > 0
	for _, f := range frames {
		if !listened && !f.Gone {
			continue // whoever subscribes from now on reads the committed row
		}
		e, err := h.encode(f)
		if err != nil {
			h.opts.Log.Error("a live frame was not sent", "kind", f.Kind, "id", f.ID, "error", err)
			continue
		}
		h.offer(e)
	}
}

func (h *Hub) offer(e *entry) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.buried(e) {
		return
	}
	for s := range h.subs {
		s.offer(e)
	}
}

// buried keeps the Revs of the rows that ended, and reports whether e is a
// frame of such a row from before its end.
func (h *Hub) buried(e *entry) bool {
	if e.Rev == 0 {
		return false
	}
	k := e.key()
	t, dead := h.tombs[k]
	if !e.Gone {
		if dead && e.Rev <= t.rev {
			return true
		}
		delete(h.tombs, k)
		return false
	}
	now := time.Now()
	if now.Sub(h.swept) > tombFor {
		h.swept = now
		for k, t := range h.tombs {
			if now.Sub(t.at) > tombFor {
				delete(h.tombs, k)
			}
		}
	}
	h.tombs[k] = tomb{rev: max(e.Rev, t.rev), at: now}
	return false
}

// Touch tells the subscribers that see them that something of these ids
// changed, without saying what: they get one frame of the kind with all the
// ids touched since the last, at most once a second. Sees is asked for each id,
// with a Frame that has the kind, the id and scope. A touched kind is not used
// for rows.
func (h *Hub) Touch(kind string, scope any, ids ...string) {
	if err := checkKind(kind); err != nil {
		h.opts.Log.Error("a live frame was not sent", "kind", kind, "error", err)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		for _, id := range ids {
			if id != "" && s.sees(Frame{Kind: kind, ID: id, Scope: scope}) {
				s.touch(kind, id)
			}
		}
	}
}

// subscribe starts the looks with the first subscriber.
func (h *Hub) subscribe(sees func(Frame) bool) (*subscriber, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case h.ctx.Err() != nil:
		return nil, ErrClosed
	case len(h.subs) >= h.opts.MaxStreams:
		return nil, ErrTooMany
	}
	s := newSubscriber(sees)
	h.subs[s] = struct{}{}
	if h.opts.Look != nil && h.stopLook == nil {
		ctx, stop := context.WithCancel(h.ctx)
		h.stopLook = stop
		go h.look(ctx, time.Now())
	}
	return s, nil
}

func (h *Hub) unsubscribe(s *subscriber) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.subs, s)
	if len(h.subs) == 0 && h.stopLook != nil {
		h.stopLook()
		h.stopLook = nil
	}
}

func (h *Hub) look(ctx context.Context, since time.Time) {
	tick := time.NewTicker(h.opts.LookEvery)
	defer tick.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		began := time.Now()
		one, cancel := context.WithTimeout(ctx, lookTimeout)
		err := h.opts.Look(one, since.Add(-lookOverlap))
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if !failing {
				h.opts.Log.Warn("the live streams miss what other instances change until this read succeeds", "error", err)
			}
			failing = true
			continue
		}
		failing, since = false, began
	}
}

// entry is a frame ready to be written; the subscribers share it.
type entry struct {
	Frame
	wire []byte
	sum  uint64
}

func (e *entry) key() key { return key{e.Kind, e.ID} }

// envelope is the JSON object of one frame.
type envelope struct {
	Kind string          `json:"kind"`
	ID   string          `json:"id,omitempty"`
	Row  json.RawMessage `json:"row,omitempty"`
	Gone bool            `json:"gone,omitempty"`
	IDs  []string        `json:"ids,omitempty"`
	List int64           `json:"list,omitempty"`
}

func (h *Hub) encode(f Frame) (*entry, error) {
	if err := checkKind(f.Kind); err != nil {
		return nil, err
	}
	if f.ID == "" {
		return nil, errors.New("live: a frame needs an id")
	}
	e := &entry{Frame: f}
	if f.Gone {
		return e, nil
	}
	row, err := json.Marshal(f.Row)
	if err != nil {
		return nil, fmt.Errorf("live: %s %s: %w", f.Kind, f.ID, err)
	}
	e.wire = wire(envelope{Kind: f.Kind, ID: f.ID, Row: row})
	e.sum = maphash.Bytes(h.seed, e.wire)
	return e, nil
}

func checkKind(kind string) error {
	if kind == "" || kind == kindReady || kind == kindPing {
		return fmt.Errorf("live: %q is no kind for a frame", kind)
	}
	return nil
}

// wire is one server-sent event. Marshalled JSON has no line break.
func wire(e envelope) []byte {
	raw, err := json.Marshal(e)
	if err != nil {
		panic(err) // strings, and a row that is JSON already
	}
	return append(append([]byte("data:"), raw...), "\n\n"...)
}
