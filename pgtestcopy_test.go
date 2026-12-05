package golib

import (
	"os"
	"strings"
	"testing"
)

// TestPgtestCopyIsEqual: db and entitydocs carry a test-only copy of pgtest,
// because the packages never import each other. The copies must not drift
// apart.
func TestPgtestCopyIsEqual(t *testing.T) {
	body := func(path, pkg string) string {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		_, rest, ok := strings.Cut(string(raw), "\npackage "+pkg+"\n")
		if !ok {
			t.Fatalf("%s has no package %s line", path, pkg)
		}
		return rest
	}
	for path, pkg := range map[string]string{"db/pgtest_test.go": "db", "entitydocs/pgtest_test.go": "entitydocs"} {
		if body("pgtest/pgtest.go", "pgtest") != body(path, pkg) {
			t.Errorf("%s differs from pgtest/pgtest.go", path)
		}
	}
}
