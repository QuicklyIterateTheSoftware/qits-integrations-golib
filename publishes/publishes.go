// Package publishes records which events a piece of a test published, by
// name: the Go side of qits-eventstream-javalib's PublishObserver and
// PublishedEvents (qits-3313, qits-3411). For tests only; a production process
// registers no observer, and a bus with none does nothing extra.
//
// A Recorder is the observer: hand Recorder.Observe to the event bus as its
// publish observer, and the recorder hears the name of every event the bus is
// asked to publish. It keeps names only inside a window, between Start and
// Stop; outside one it keeps nothing, so a recorder shared by a whole test
// package cannot leak one test's events into the next.
//
// The window is the recorder's, not a request's: every publish inside it
// counts, on whatever goroutine it happens, as Java's PublishedEvents holds
// one monitor for all threads. A publish from a goroutine the request spawned,
// or one made with a context that does not descend from the request's,
// counts as long as it happens before Stop; one after Stop is not recorded.
// Windows are meant to be opened one at a time, around one request, as the
// golden-master recording does (contracts.GoldenOptions.Publishes).
package publishes

import (
	"context"
	"slices"
	"sync"
)

// Observer is what a bus calls for every event it is asked to publish, before
// anything else happens to the event, and also while the bus is disabled:
// name is the event's name as its author gave it, the name a listener
// subscribes to. It runs on the publishing goroutine, so it must be quick and
// must not publish.
type Observer func(ctx context.Context, name string)

// Recorder collects the distinct names of the events published inside its
// window. The zero value is ready to use; it is safe for concurrent use.
type Recorder struct {
	mu    sync.Mutex
	open  bool
	names map[string]struct{}
}

// Start opens a window, forgetting whatever an earlier one recorded.
func (r *Recorder) Start() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.names = map[string]struct{}{}
	r.open = true
}

// Stop closes the window and returns the distinct names published inside it,
// sorted; empty (not nil) when none were, or when no window was open.
func (r *Recorder) Stop() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := []string{}
	if r.open {
		for name := range r.names {
			seen = append(seen, name)
		}
		slices.Sort(seen)
	}
	r.open = false
	r.names = nil
	return seen
}

// Observe records name when a window is open. It is an Observer: pass
// r.Observe to the bus. A nil recorder records nothing.
func (r *Recorder) Observe(_ context.Context, name string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.open {
		r.names[name] = struct{}{}
	}
}

var _ Observer = (*Recorder)(nil).Observe
