package publishes

import (
	"context"
	"slices"
	"sync"
	"testing"
)

func TestTheWindowKeepsTheSortedDistinctNamesPublishedInsideIt(t *testing.T) {
	var r Recorder
	ctx := context.Background()
	r.Observe(ctx, "Before")
	r.Start()
	r.Observe(ctx, "WorkChanged")
	r.Observe(ctx, "EntityBlockChanged")
	r.Observe(ctx, "WorkChanged")
	got := r.Stop()
	r.Observe(ctx, "After")
	if want := []string{"EntityBlockChanged", "WorkChanged"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestAWindowForgetsTheOneBeforeIt(t *testing.T) {
	var r Recorder
	ctx := context.Background()
	r.Start()
	r.Observe(ctx, "First")
	r.Start()
	r.Observe(ctx, "Second")
	if got := r.Stop(); !slices.Equal(got, []string{"Second"}) {
		t.Fatalf("got %v", got)
	}
	r.Start()
	if got := r.Stop(); got == nil || len(got) != 0 {
		t.Fatalf("an empty window answers %#v, want an empty list", got)
	}
}

func TestNoWindowRecordsNothing(t *testing.T) {
	var r Recorder
	r.Observe(context.Background(), "Outside")
	if got := r.Stop(); got == nil || len(got) != 0 {
		t.Fatalf("got %#v", got)
	}
	var nilRecorder *Recorder
	nilRecorder.Observe(context.Background(), "Nobody") // does not panic
}

func TestPublishesFromOtherGoroutinesInsideTheWindowCount(t *testing.T) {
	var r Recorder
	r.Start()
	var wg sync.WaitGroup
	for _, name := range []string{"C", "A", "B", "A"} {
		wg.Go(func() { r.Observe(context.Background(), name) })
	}
	wg.Wait()
	if got := r.Stop(); !slices.Equal(got, []string{"A", "B", "C"}) {
		t.Fatalf("got %v", got)
	}
}

func TestAPublishAfterTheWindowClosedIsNotRecorded(t *testing.T) {
	var r Recorder
	r.Start()
	late := make(chan struct{})
	done := make(chan struct{})
	go func() { // an async publish the request spawned, landing after the answer was read
		<-late
		r.Observe(context.Background(), "Late")
		close(done)
	}()
	r.Observe(context.Background(), "InTime")
	got := r.Stop()
	close(late)
	<-done
	if !slices.Equal(got, []string{"InTime"}) {
		t.Fatalf("got %v", got)
	}
	r.Start()
	if got := r.Stop(); len(got) != 0 {
		t.Fatalf("the late publish leaked into the next window: %v", got)
	}
}

func TestObserveIsAnObserver(t *testing.T) {
	var r Recorder
	var o Observer = r.Observe
	r.Start()
	o(context.Background(), "X")
	if got := r.Stop(); !slices.Equal(got, []string{"X"}) {
		t.Fatalf("got %v", got)
	}
}
