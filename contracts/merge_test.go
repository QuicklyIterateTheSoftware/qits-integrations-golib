package contracts

import (
	"strings"
	"testing"
)

// Two pacts of one consumer and provider through one library share a file;
// Merge joins them, so a service adds a kit's rows to its own pact without
// copying them by hand.
func TestMergeJoinsPactsOfOneFile(t *testing.T) {
	fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease})
	t.Setenv(UpdateEnv, "true")
	whole := IdpPact(t, idpMasters, fakeIdpCalls)
	whole.Run(t)
	if t.Failed() {
		return
	}
	t.Setenv(UpdateEnv, "")

	first, second := IdpPact(t, idpMasters, fakeIdpCalls), IdpPact(t, idpMasters, fakeIdpCalls)
	first.Rows, second.Rows = first.Rows[:1], second.Rows[1:]
	first.Listeners, second.Listeners = []string{"a"}, []string{"b"}
	other := EventsPact(t, eventsMasters, fakeEventsCalls)
	if shared := sharedFiles([]ConsumerPact{first, other, second}); len(shared) != 1 || shared[0] != whole.File() {
		t.Fatalf("shared files %v", shared)
	}

	merged := Merge(t, first, other, second)
	if len(merged) != 2 || merged[0].File() != whole.File() || merged[1].File() != other.File() {
		t.Fatalf("merged into %d pacts", len(merged))
	}
	if len(merged[0].Rows) != len(whole.Rows) || strings.Join(merged[0].Listeners, ",") != "a,b" {
		t.Fatalf("rows %d listeners %v", len(merged[0].Rows), merged[0].Listeners)
	}
	if len(first.Rows) != 1 {
		t.Fatal("Merge changed a pact it was given")
	}
	// The merged pact is the committed file of the whole, byte for byte.
	merged[0].Run(t)

	moved := second
	via := *second.Via
	via.Version = "v0.20261205.1"
	moved.Via = &via
	if _, err := mergePacts([]ConsumerPact{first, moved}); err == nil || !strings.Contains(err.Error(), "cannot be merged") {
		t.Fatalf("two library versions merged: %v", err)
	}
}
