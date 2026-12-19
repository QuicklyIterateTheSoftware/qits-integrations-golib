package contracts

import (
	"testing"
)

func TestFilterListRootArray(t *testing.T) {
	v, err := parseJSON([]byte(`[{"id":"keep-1"},{"id":"drop-2"}]`))
	if err != nil {
		t.Fatal(err)
	}
	got := filterList(t, v, "$", map[string]string{"runId": "keep-1"})
	list, ok := got.([]any)
	if !ok {
		t.Fatalf("expected []any, got %T", got)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 filtered element, got %d", len(list))
	}
}
