package contracts

import (
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestShallowLines(t *testing.T) {
	for doc, want := range map[string][]int{
		"a:\n  b: [x,\n    y]\n":           nil,
		"a:\n  b: [x,\n  y]\n":             {3},
		"a:\n  b: [x, y]\n  c: { d: e }\n": nil,
		"a:\n- b: { x: [1,\n  2] }\n":      {3},
		"a: &l [x]\nb: *l\n":               nil,
	} {
		var node yaml.Node
		if err := yaml.Unmarshal([]byte(doc), &node); err != nil {
			t.Fatal(err)
		}
		if got := shallowLines(&node); !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", doc, got, want)
		}
	}
}
