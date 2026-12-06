package golib

import (
	"os"
	"strings"
	"testing"
)

// TestOriginCopiesAreEqual: auth and cors each carry the origin rule, because
// the packages never import each other. The copies must not drift apart.
func TestOriginCopiesAreEqual(t *testing.T) {
	var first string
	for _, pkg := range []string{"auth", "cors"} {
		raw, err := os.ReadFile(pkg + "/origin.go")
		if err != nil {
			t.Fatal(err)
		}
		_, body, _ := strings.Cut(string(raw), "\n")
		if first == "" {
			first = body
		} else if body != first {
			t.Errorf("%s/origin.go differs from auth/origin.go", pkg)
		}
	}
}
