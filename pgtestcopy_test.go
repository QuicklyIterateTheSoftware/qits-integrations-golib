package golib

import (
	"os"
	"strings"
	"testing"
)

// TestPgtestCopyIsEqual: db carries a test-only copy of pgtest, because the
// packages never import each other. The copy must not drift apart.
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
	if body("pgtest/pgtest.go", "pgtest") != body("db/pgtest_test.go", "db") {
		t.Error("db/pgtest_test.go differs from pgtest/pgtest.go")
	}
}
