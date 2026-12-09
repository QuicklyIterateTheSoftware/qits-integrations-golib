package golib

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// publicHostRule is the one line that names qits-public's host label
// (qits-3523). The packages never import each other, so each file that
// decides whether a host is the platform's carries it.
const publicHostRule = `const publicHostLabel = "public"`

// TestThePublicHostIsNamedOnce: every file that decides "is this host ours"
// carries publicHostRule, and no Go file writes qits-public's host any other
// way.
func TestThePublicHostIsNamedOnce(t *testing.T) {
	want := []string{
		"auth/origin.go", "cors/origin.go", "publicclaim/publicclaim.go",
		"httpx/bearerhost.go", "telemetry/bearerhost.go", "trust/bearerhost.go",
		"tlscert/bearerhost.go", "toggles/bearerhost.go",
	}
	for _, f := range want {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(raw), publicHostRule) != 1 {
			t.Errorf("%s does not carry %s once", f, publicHostRule)
		}
	}
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(raw), `"public.qits.`) {
			t.Errorf("%s writes qits-public's host; use publicHostLabel", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
