package contracts

import (
	"sync"
	"testing"
	"time"

	"github.com/pact-foundation/pact-go/v2/models"
)

// DefaultRequestTimeout is the verifier's limit for one request when
// Options.Request.RequestTimeout is zero; pact-go's own default is 10 s.
//
// The limit is one for the provider-state set-ups (the verifier's /__setup
// request, which runs the StateHandlers) and the provider requests alike:
// pact_ffi takes a single timeout, so a set-up cannot be given a longer one
// alone. Set-ups that start a database or seed records outgrow 10 s on a busy
// CI node, and pact-go then fails with "the verifier failed to execute (this
// is most likely a defect in the framework)", which names neither the set-up
// nor the limit. Verify therefore waits longer by default, and names a slow
// set-up itself (see Verify).
const DefaultRequestTimeout = 60 * time.Second

// setUpWatch times the provider-state set-ups of one interaction's
// verification. The handlers run on pact-go's proxy goroutine, possibly after
// the verifier gave up on them and the subtest finished, so they never touch
// the test: they only record, and report reads the record on the subtest's
// own goroutine once the verification returned.
type setUpWatch struct {
	limit time.Duration

	mu       sync.Mutex
	next     int
	running  map[int]startedSetUp
	finished []finishedSetUp
}

type startedSetUp struct {
	state string
	at    time.Time
}

type finishedSetUp struct {
	state string
	took  time.Duration
}

// watchSetUps wraps every handler of handlers so that its set-up call is
// timed against limit. Teardown calls (setup == false) pass through untimed:
// the verifier's limit is about getting the provider ready for the request.
// handlers itself is not changed; nil stays nil.
func watchSetUps(handlers models.StateHandlers, limit time.Duration) (models.StateHandlers, *setUpWatch) {
	w := &setUpWatch{limit: limit, running: map[int]startedSetUp{}}
	if handlers == nil {
		return nil, w
	}
	wrapped := make(models.StateHandlers, len(handlers))
	for name, handler := range handlers {
		if handler == nil {
			wrapped[name] = nil
			continue
		}
		wrapped[name] = func(setup bool, state models.ProviderState) (models.ProviderStateResponse, error) {
			if !setup {
				return handler(setup, state)
			}
			id := w.start(state.Name)
			defer w.finish(id)
			return handler(setup, state)
		}
	}
	return wrapped, w
}

func (w *setUpWatch) start(state string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	id := w.next
	w.next++
	w.running[id] = startedSetUp{state, time.Now()}
	return id
}

func (w *setUpWatch) finish(id int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s, ok := w.running[id]
	if !ok {
		return // already reported as still running
	}
	delete(w.running, id)
	w.finished = append(w.finished, finishedSetUp{s.state, time.Since(s.at)})
}

// report fails t for every set-up that took longer than the limit or is
// still running (the verifier returned without waiting for it), and logs the
// ones past half of it. Call it on t's own goroutine after the verification
// returned.
func (w *setUpWatch) report(t *testing.T) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, s := range w.finished {
		switch {
		case s.took > w.limit:
			t.Errorf("contracts: setting up the provider state %q took %v, past the verifier's limit of %v for one request (Options.Request.RequestTimeout); the verifier gave up on it",
				s.state, s.took.Round(time.Millisecond), w.limit)
		case s.took > w.limit/2:
			t.Logf("contracts: setting up the provider state %q took %v, more than half the verifier's limit of %v for one request (Options.Request.RequestTimeout)",
				s.state, s.took.Round(time.Millisecond), w.limit)
		}
	}
	for _, s := range w.running {
		t.Errorf("contracts: setting up the provider state %q was still running after %v when the verifier returned; its limit for one request is %v (Options.Request.RequestTimeout), so it gave up on the set-up",
			s.state, time.Since(s.at).Round(time.Millisecond), w.limit)
	}
	w.finished = nil
	w.running = map[int]startedSetUp{}
}
