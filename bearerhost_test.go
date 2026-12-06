package golib

import (
	"os"
	"strings"
	"testing"
)

// TestBearerHostCopiesAreEqual: httpx, telemetry, trust and tlscert each carry the
// bearer host rule, because the packages never import each other. The copies
// must not drift apart.
func TestBearerHostCopiesAreEqual(t *testing.T) {
	var first string
	for _, pkg := range []string{"httpx", "telemetry", "trust", "tlscert"} {
		raw, err := os.ReadFile(pkg + "/bearerhost.go")
		if err != nil {
			t.Fatal(err)
		}
		_, body, _ := strings.Cut(string(raw), "\n")
		if first == "" {
			first = body
		} else if body != first {
			t.Errorf("%s/bearerhost.go differs from httpx/bearerhost.go", pkg)
		}
	}
}
