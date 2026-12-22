package golib

import (
	"os"
	"strings"
	"testing"
)

// TestActionsCopiesAreEqual: the CLI builds its commands with the reader in
// actions, and contracts checks a service's document with the same one
// (qits-4466). The packages never import each other, so contracts carries a
// copy; a drifted copy would pass a command the CLI cannot build.
func TestActionsCopiesAreEqual(t *testing.T) {
	var first string
	for _, path := range []string{"actions/actions.go", "contracts/actions.go"} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		_, body, _ := strings.Cut(string(raw), "\n")
		if first == "" {
			first = body
		} else if body != first {
			t.Errorf("%s differs from actions/actions.go", path)
		}
	}
}
