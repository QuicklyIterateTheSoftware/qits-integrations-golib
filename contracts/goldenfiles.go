package contracts

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// UpdateEnv set to "true" rewrites committed golden files and pacts instead of
// comparing them, as -Dgolden.update=true or QITS_GOLDEN_UPDATE=true does in
// the Java tooling. `git diff` is then the review.
const UpdateEnv = "QITS_GOLDEN_UPDATE"

// Updating reports whether UpdateEnv asks for a rewrite.
func Updating() bool { return strings.EqualFold(os.Getenv(UpdateEnv), "true") }

// checkFile compares actual with the committed file at path, or writes it when
// updating. It returns a failure text, or "" when the file is current.
func checkFile(path, actual string) string {
	if Updating() {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err.Error()
		}
		if err := os.WriteFile(path, []byte(actual), 0o644); err != nil {
			return err.Error()
		}
		return ""
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Sprintf("%s is not committed yet: run once with %s=true and review what it wrote", path, UpdateEnv)
	}
	if err != nil {
		return err.Error()
	}
	if string(raw) == actual {
		return ""
	}
	return fmt.Sprintf("%s is stale: run with %s=true and review the diff.\n%s", path, UpdateEnv, diffLines(string(raw), actual))
}

// diffLines shows the first lines where two texts differ, with context.
func diffLines(committed, actual string) string {
	a, b := strings.Split(committed, "\n"), strings.Split(actual, "\n")
	first := 0
	for first < len(a) && first < len(b) && a[first] == b[first] {
		first++
	}
	from := max(0, first-3)
	var out strings.Builder
	for i := from; i < first; i++ {
		fmt.Fprintf(&out, "  %s\n", a[i])
	}
	for i := first; i < min(len(a), first+12); i++ {
		fmt.Fprintf(&out, "- %s\n", a[i])
	}
	for i := first; i < min(len(b), first+12); i++ {
		fmt.Fprintf(&out, "+ %s\n", b[i])
	}
	return out.String()
}
