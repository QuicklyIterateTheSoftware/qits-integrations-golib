package golib

import (
	"os"
	"strings"
	"testing"
)

// TestChainSeamCopiesAreEqual: httpx leaves the chain rule on the context and
// auth applies it (qits-3430). The packages never import each other, so each
// carries the key and the function type; a drifted copy would silently stop
// a plain service client's chain from being inherited.
func TestChainSeamCopiesAreEqual(t *testing.T) {
	var first string
	for _, pkg := range []string{"httpx", "auth"} {
		raw, err := os.ReadFile(pkg + "/chainseam.go")
		if err != nil {
			t.Fatal(err)
		}
		_, body, _ := strings.Cut(string(raw), "\n")
		if first == "" {
			first = body
		} else if body != first {
			t.Errorf("%s/chainseam.go differs from httpx/chainseam.go", pkg)
		}
	}
}
