package contracts

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
)

// writeIndexPublishes holds the index in dir (raw, as committed) to the events
// each replayed request published, published by "<state slug>/<operationId>",
// as the Java recorders write them: "publishesRecorded": true after
// "provider", and per operation a sorted "publishes" list of distinct names,
// last among its keys and left out when the request published nothing. An
// operation that was not replayed, or failed before its answer was read,
// keeps what the index records. Everything else is kept as it is, key order
// included. Under QITS_GOLDEN_UPDATE=true the index is rewritten; otherwise an
// index that does not record publishes yet fails as stale, and one that does
// was held to them per interaction already.
func writeIndexPublishes(t *testing.T, dir string, raw []byte, recordedBefore bool, published map[string][]string) {
	t.Helper()
	if recordedBefore && !Updating() {
		return
	}
	actual, err := indexWithPublishes(raw, published)
	if err != nil {
		t.Fatalf("contracts: the golden-masters index: %v", err)
	}
	if failure := checkFile(filepath.Join(dir, "index.json"), actual); failure != "" {
		t.Error(failure)
	}
}

// indexWithPublishes is the index raw with the publishes recorded, printed.
func indexWithPublishes(raw []byte, published map[string][]string) (string, error) {
	v, err := parseJSON(raw)
	if err != nil {
		return "", err
	}
	index, ok := v.(*object)
	if !ok {
		return "", errors.New("it is no JSON object")
	}
	putAfter(index, "publishesRecorded", true, "provider", "formatVersion")
	states, _ := index.vals["states"].([]any)
	for _, s := range states {
		state, ok := s.(*object)
		if !ok {
			continue
		}
		slug, _ := state.vals["slug"].(string)
		operations, _ := state.vals["operations"].([]any)
		for _, o := range operations {
			op, ok := o.(*object)
			if !ok {
				continue
			}
			id, _ := op.vals["operationId"].(string)
			names, ok := published[slug+"/"+id]
			if !ok {
				continue
			}
			names = eventNames(names)
			if len(names) == 0 {
				op.del("publishes")
				continue
			}
			list := make([]any, len(names))
			for i, name := range names {
				list[i] = name
			}
			op.set("publishes", list)
		}
	}
	return printJSON(index), nil
}

// putAfter sets key to v in o; a new key goes right after the first of after
// that o holds, or first when it holds none.
func putAfter(o *object, key string, v any, after ...string) {
	if _, ok := o.vals[key]; ok {
		o.vals[key] = v
		return
	}
	at := 0
	for _, a := range after {
		if i := slices.Index(o.keys, a); i >= 0 {
			at = i + 1
			break
		}
	}
	o.keys = slices.Insert(o.keys, at, key)
	o.vals[key] = v
}
