package golib

import (
	"os"
	"strings"
	"testing"
)

// TestBearerHostCopiesAreEqual: httpx, telemetry, trust, tlscert and toggles each carry the
// bearer host rule, because the packages never import each other. The copies
// must not drift apart, and neither may their tests in bearerrules_test.go.
func TestBearerHostCopiesAreEqual(t *testing.T) {
	for _, file := range []string{"bearerhost.go", "bearerrules_test.go"} {
		var first string
		for _, pkg := range []string{"httpx", "telemetry", "trust", "tlscert", "toggles"} {
			raw, err := os.ReadFile(pkg + "/" + file)
			if err != nil {
				t.Fatal(err)
			}
			_, body, _ := strings.Cut(string(raw), "\n")
			if first == "" {
				first = body
			} else if body != first {
				t.Errorf("%s/%s differs from httpx/%s", pkg, file, file)
			}
		}
	}
}
