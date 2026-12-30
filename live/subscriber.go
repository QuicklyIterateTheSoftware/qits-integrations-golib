package live

import "time"

// batch is about how many bytes one write takes, so that a large state is no
// write of its own for each row.
const batch = 32 << 10

// readyKey marks in subscriber.order where the state ends.
var readyKey = key{kind: kindReady}

// subscriber is what one connection has yet to be told. The hub's lock guards
// it.
type subscriber struct {
	sees func(Frame) bool
	wake chan struct{} // holds one: there is something to take

	// loading: the state is being read. Until then rows collects what
	// changes, and what is not seen or gone, so that the state does not bring
	// back what it read before.
	loading bool
	ready   bool  // ready was taken
	list    int64 // what ready says: Subscription.List

	rows  map[key]pending // the newest unsent frame of each row
	order []key           // the rows in the order they are sent; a key without a row is passed over
	held  map[key]version // the rows the reader has, or gets with rows

	touched map[string]*touches
}

type pending struct {
	*entry
	gone bool
}

type version struct {
	rev int64
	sum uint64
}

type touches struct {
	ids  []string
	set  map[string]struct{}
	next time.Time // not sent before
}

func newSubscriber(sees func(Frame) bool) *subscriber {
	return &subscriber{sees: sees, wake: make(chan struct{}, 1), loading: true,
		rows: map[key]pending{}, held: map[key]version{}, touched: map[string]*touches{}}
}

// again begins a new list: sees decides from now on, and load has to follow. What the reader holds stays known, so that load
// sends only what is new to it, and what the new state does not have as gone. The ids of a Touch that were not sent are dropped:
// the reader may not see them any more, and whatever they are about is read after ready.
func (s *subscriber) again(sees func(Frame) bool) {
	for k := range s.rows {
		s.held[k] = version{} // which version of it the reader has is not known: it was not sent
	}
	s.sees, s.loading, s.ready, s.rows, s.order = sees, true, false, map[key]pending{}, nil
	for _, t := range s.touched {
		t.ids, t.set = nil, nil
	}
}

func (s *subscriber) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *subscriber) put(k key, p pending) {
	if _, waits := s.rows[k]; !waits {
		s.order = append(s.order, k)
	}
	s.rows[k] = p
}

// offer takes a published frame. A row the subscriber does not see is, for
// one that has it, gone.
func (s *subscriber) offer(e *entry) {
	k := e.key()
	p := pending{entry: e, gone: e.Gone || !s.sees(e.Frame)}
	if s.loading {
		if old, ok := s.rows[k]; !ok || !older(e.Rev, old.Rev) {
			s.put(k, p)
		}
		return
	}
	has, holds := s.held[k]
	switch {
	case !holds && p.gone:
		return
	case holds && older(e.Rev, has.rev):
		return
	case p.gone:
		delete(s.held, k)
	default:
		s.held[k] = version{rev: e.Rev, sum: e.sum}
		if holds && has.sum == e.sum {
			return // the reader has it, or it is in rows
		}
	}
	s.put(k, p)
	s.signal()
}

// older: Rev a is known to be from before b.
func older(a, b int64) bool { return a != 0 && b != 0 && a < b }

// load adds the present state. A frame that was published while it was read
// counts more than the state's, unless its Rev says otherwise.
func (s *subscriber) load(state []*entry) {
	there := map[key]struct{}{}
	for _, e := range state {
		if e.Gone || !s.sees(e.Frame) {
			continue
		}
		k := e.key()
		there[k] = struct{}{}
		if live, ok := s.rows[k]; !ok || older(live.Rev, e.Rev) {
			s.put(k, pending{entry: e})
		}
	}
	for k, p := range s.rows {
		if !p.gone {
			there[k] = struct{}{} // published while the state was read
		}
		has, holds := s.held[k]
		switch {
		case p.gone && holds:
			delete(s.held, k)
		case p.gone, holds && has.sum == p.sum:
			delete(s.rows, k) // the reader does not have it, or has it as it is
		}
		if !p.gone {
			s.held[k] = version{rev: p.Rev, sum: p.sum}
		}
	}
	for k := range s.held { // only of a list before this one
		_, present := there[k]
		if _, news := s.rows[k]; !present && !news {
			delete(s.held, k)
			s.put(k, pending{gone: true})
		}
	}
	s.loading = false
	s.order = append(s.order, readyKey)
	s.signal()
}

func (s *subscriber) touch(kind, id string) {
	t := s.touched[kind]
	if t == nil {
		t = &touches{}
		s.touched[kind] = t
	}
	if _, ok := t.set[id]; ok {
		return
	}
	if t.set == nil {
		t.set = map[string]struct{}{}
	}
	t.set[id] = struct{}{}
	t.ids = append(t.ids, id)
	s.signal()
}

// take returns the next frames to write, nil when there are none, and when to
// ask again without a signal: zero for never.
func (s *subscriber) take(now time.Time) (out []byte, again time.Time) {
	for len(s.order) > 0 && len(out) < batch {
		k := s.order[0]
		s.order = s.order[1:]
		if k == readyKey {
			s.ready = true
			out = append(out, wire(envelope{Kind: kindReady, List: s.list})...)
			continue
		}
		p, ok := s.rows[k]
		if !ok {
			continue
		}
		delete(s.rows, k)
		if p.gone {
			out = append(out, wire(envelope{Kind: k.kind, ID: k.id, Gone: true})...)
		} else {
			out = append(out, p.wire...)
		}
	}
	if len(s.order) == 0 {
		s.order = nil
	}
	if !s.ready {
		return out, again
	}
	for kind, t := range s.touched {
		switch {
		case len(t.ids) == 0:
		case now.Before(t.next):
			if again.IsZero() || t.next.Before(again) {
				again = t.next
			}
		default:
			out = append(out, wire(envelope{Kind: kind, IDs: t.ids})...)
			*t = touches{next: now.Add(TouchEvery)}
		}
	}
	return out, again
}
