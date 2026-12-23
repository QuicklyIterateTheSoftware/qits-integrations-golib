package golib

import (
	"os"
	"strings"
	"testing"
)

// TestCallerGoneCopiesAreEqual: httpx and auth each carry the rule that says a
// request's caller has gone, because the packages never import each other
// (qits-4800).
func TestCallerGoneCopiesAreEqual(t *testing.T) {
	var first string
	for _, pkg := range []string{"httpx", "auth"} {
		raw, err := os.ReadFile(pkg + "/callergone.go")
		if err != nil {
			t.Fatal(err)
		}
		_, body, _ := strings.Cut(string(raw), "\n")
		if first == "" {
			first = body
		} else if body != first {
			t.Errorf("%s/callergone.go differs from httpx/callergone.go", pkg)
		}
	}
}
