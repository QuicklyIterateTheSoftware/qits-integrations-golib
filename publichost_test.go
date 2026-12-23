package golib

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// publicHostRule is the one line that names the label of the public hosts
// (qits-3523, qits-5005). The packages never import each other, so each file that
// decides whether a host is the platform's carries it.
const publicHostRule = `const publicHostLabel = "public"`

// TestThePublicHostIsNamedOnce: every file that decides "is this host ours"
// carries publicHostRule and the same isPublicHost, and no Go file writes a
// public host any other way.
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
	const from, to = "// isPublicHost reports", "\n}\n"
	rule := ""
	for _, f := range want {
		if f == "publicclaim/publicclaim.go" {
			continue // it dials qits-public and decides nothing
		}
		raw, _ := os.ReadFile(f)
		_, body, _ := strings.Cut(string(raw), from)
		body, _, ok := strings.Cut(body, to)
		if rule == "" {
			rule = body
		}
		if !ok || body != rule {
			t.Errorf("isPublicHost in %s differs from %s", f, want[0])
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
		if strings.Contains(string(raw), `"public.`) {
			t.Errorf("%s writes a public host; use publicHostLabel", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
