package golib

import (
	"os"
	"strings"
	"testing"
)

// TestOriginCopiesAreEqual: auth and cors each carry the origin rule, because
// the packages never import each other. The copies must not drift apart, and
// neither may their tests in originrules_test.go.
func TestOriginCopiesAreEqual(t *testing.T) {
	for _, file := range []string{"origin.go", "originrules_test.go"} {
		var first string
		for _, pkg := range []string{"auth", "cors"} {
			raw, err := os.ReadFile(pkg + "/" + file)
			if err != nil {
				t.Fatal(err)
			}
			_, body, _ := strings.Cut(string(raw), "\n")
			if first == "" {
				first = body
			} else if body != first {
				t.Errorf("%s/%s differs from auth/%s", pkg, file, file)
			}
		}
	}
}
