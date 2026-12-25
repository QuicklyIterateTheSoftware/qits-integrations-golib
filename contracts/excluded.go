package contracts

import (
	"bytes"
	"encoding/json"
	"os"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// ExcludedCallsFile is the conventional GuardOptions.Report: the committed
// excluded-calls report, relative to the repository root.
const ExcludedCallsFile = "docs/excluded-calls.json"

// ExcludedCallsReportCopy is where Guard also writes the report it built,
// relative to the repository root, beside the other reports a run leaves.
const ExcludedCallsReportCopy = ".qits-reports/excluded-calls.json"

// The kinds of an ExcludedCall.
const (
	// ExcludedCallSite is a call site named in GuardOptions.Excluded.
	ExcludedCallSite = "call-site"
	// ExcludedLibrary is a library use named in GuardOptions.Excluded.
	ExcludedLibrary = "library"
	// ExcludedLibraryExempt is a used Library whose Exempt says why it needs
	// no pact.
	ExcludedLibraryExempt = "library-exempt"
)

// ExcludedReport is the excluded-calls report (formatVersion 1): the outbound
// calls the code makes that no pact holds, and why.
type ExcludedReport struct {
	FormatVersion int `json:"formatVersion"`
	// Repository is the repository's name: the last element of the root
	// go.mod's module path.
	Repository string `json:"repository"`
	// Guard is the guard that wrote it: "go".
	Guard    string         `json:"guard"`
	Excluded []ExcludedCall `json:"excluded"`
}

// ExcludedCall is one exclusion or exempt library use.
type ExcludedCall struct {
	// Kind is ExcludedCallSite, ExcludedLibrary or ExcludedLibraryExempt.
	Kind string `json:"kind"`
	// Name is the call site ("<package dir>.<Func>") or the library use's name.
	Name   string `json:"name"`
	Reason string `json:"reason"`
	// Where are the distinct "<repo-relative file>:<line>" of its call
	// expressions, sorted.
	Where []string `json:"where"`
	// Count is the number of call expressions: for a call site, the net/http
	// request-building calls in the function; for a library, the references
	// to its entry points. Two on one line count twice and appear once in Where.
	Count int `json:"count"`
	// Stale is true for an exclusion that matches nothing in the code: it is
	// reported, not failed, and is due for removal.
	Stale bool `json:"stale"`
}

// buildExcludedReport collects the exclusions and the used exempt libraries
// with where the code makes them.
func buildExcludedReport(repository string, excluded map[string]string, sites, uses map[string]string, positions callPositions) ExcludedReport {
	libraries := map[string]Library{}
	for _, lib := range Libraries {
		libraries[lib.Name] = lib
	}
	r := ExcludedReport{FormatVersion: 1, Repository: repository, Guard: "go", Excluded: []ExcludedCall{}}
	for name, reason := range excluded {
		if strings.HasPrefix(name, ExcludedListenerPrefix) {
			continue // a listener's, on the listener listing (ListenerPactsFile)
		}
		e := ExcludedCall{Kind: ExcludedCallSite, Name: name, Reason: reason}
		_, isSite := sites[name]
		_, isLib := libraries[name]
		_, used := uses[name]
		switch {
		case isSite:
			e.Where, e.Count = where(positions.sites[name])
		case isLib && used:
			e.Kind = ExcludedLibrary
			e.Where, e.Count = where(positions.uses[name])
		case isLib:
			e.Kind, e.Where, e.Stale = ExcludedLibrary, []string{}, true
		default:
			e.Where, e.Stale = []string{}, true
		}
		r.Excluded = append(r.Excluded, e)
	}
	for _, lib := range Libraries {
		if _, used := uses[lib.Name]; !used || lib.Exempt == "" {
			continue
		}
		if _, alsoExcluded := excluded[lib.Name]; alsoExcluded {
			continue
		}
		e := ExcludedCall{Kind: ExcludedLibraryExempt, Name: lib.Name, Reason: lib.Exempt}
		e.Where, e.Count = where(positions.uses[lib.Name])
		r.Excluded = append(r.Excluded, e)
	}
	sort.Slice(r.Excluded, func(i, j int) bool {
		a, b := r.Excluded[i], r.Excluded[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Name < b.Name
	})
	return r
}

// where is the sorted distinct positions and the count of expressions.
func where(positions []string) ([]string, int) {
	seen := map[string]bool{}
	out := []string{}
	for _, p := range positions {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return positionLess(out[i], out[j]) })
	return out, len(positions)
}

// positionLess orders "file:line" by file, then numerically by line.
func positionLess(a, b string) bool {
	fa, la := splitPosition(a)
	fb, lb := splitPosition(b)
	if fa != fb {
		return fa < fb
	}
	if len(la) != len(lb) {
		return len(la) < len(lb)
	}
	return la < lb
}

func splitPosition(p string) (string, string) {
	i := strings.LastIndex(p, ":")
	if i < 0 {
		return p, ""
	}
	return p[:i], p[i+1:]
}

// renderExcludedReport is the report's committed form: indented by two, HTML
// not escaped, a trailing newline.
func renderExcludedReport(r ExcludedReport) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(r); err != nil {
		panic(err) // plain strings, ints and bools always encode
	}
	return b.String()
}

// checkExcludedReport compares the report with the committed file at the
// repository-relative path rel, or rewrites it under QITS_GOLDEN_UPDATE=true,
// and writes a copy to ExcludedCallsReportCopy.
func checkExcludedReport(t *testing.T, root, rel string, r ExcludedReport) {
	t.Helper()
	clean := pathpkg.Clean(filepath.ToSlash(rel))
	if filepath.IsAbs(rel) || pathpkg.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		t.Errorf("contracts: GuardOptions.Report %q is not a path inside the repository; use %q", rel, ExcludedCallsFile)
		return
	}
	actual := renderExcludedReport(r)
	copyPath := filepath.Join(root, filepath.FromSlash(ExcludedCallsReportCopy))
	if err := os.MkdirAll(filepath.Dir(copyPath), 0o755); err != nil {
		t.Errorf("contracts: writing %s: %v", ExcludedCallsReportCopy, err)
	} else if err := os.WriteFile(copyPath, []byte(actual), 0o644); err != nil {
		t.Errorf("contracts: writing %s: %v", ExcludedCallsReportCopy, err)
	}
	if problem := checkFile(filepath.Join(root, filepath.FromSlash(clean)), actual); problem != "" {
		t.Errorf("contracts: the excluded-calls report %s", problem)
	}
}
