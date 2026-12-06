package contracts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// GoldenOptions say how CheckGoldenMasters reaches the provider.
type GoldenOptions struct {
	// BaseURL is the running provider, e.g. an httptest server.
	BaseURL string
	// Setup sets a provider state up, fresh, and returns its params: the
	// provider's own state handlers, the ones its pact verification uses.
	Setup func(t *testing.T, state string) map[string]any
	// Prepare changes each request before it is sent, e.g. to add a bearer.
	Prepare func(*http.Request)
	// Dir is the golden-masters directory, relative to the repository root;
	// when empty, contracts.golden-masters.from of .config/qits/release.yml.
	Dir string
}

// The golden-masters index (golden-masters/index.json), as the Java recorders
// write it and qits-ci packs it. Consumers write their pacts against it.
type goldenIndex struct {
	FormatVersion int           `json:"formatVersion"`
	Provider      string        `json:"provider"`
	States        []goldenState `json:"states"`
}

type goldenState struct {
	Name       string            `json:"name"`
	Slug       string            `json:"slug"`
	Params     map[string]string `json:"params"`
	Operations []goldenOperation `json:"operations"`
}

type goldenOperation struct {
	OperationID     string            `json:"operationId"`
	Method          string            `json:"method"`
	Path            string            `json:"path"`
	Query           map[string]any    `json:"query"`
	Body            json.RawMessage   `json:"body"`
	Status          int               `json:"status"`
	ResponseHeaders map[string]string `json:"responseHeaders"`
	File            *string           `json:"file"`
	Frozen          struct {
		ListFilteredTo *string `json:"listFilteredTo"`
	} `json:"frozen"`
}

// CheckGoldenMasters keeps the provider's golden masters current. The index
// (golden-masters/index.json) declares every recorded interaction: a provider
// state, the request, the status, the response headers consumers read and the
// file holding the answer. For each one this sets the state up, sends the
// request, and checks the status, the frozen headers and the frozen answer
// against the committed file, which it rewrites under QITS_GOLDEN_UPDATE=true.
// The answer is frozen as the Java recorders freeze it (ids, shas, instants),
// its listFilteredTo array reduced to the entries naming a param of the state.
// A committed answer file that no interaction names fails as stale.
//
// The index itself is the declaration and is never rewritten here. A Go
// provider that takes over a Java one starts from the Java index and files, so
// its consumers keep reading the same golden masters.
func CheckGoldenMasters(t *testing.T, opts GoldenOptions) {
	t.Helper()
	root := RepositoryRoot(".")
	dir := opts.Dir
	if dir == "" {
		d, err := ReadDeclaration(root)
		if err != nil {
			t.Fatal(err)
		}
		if d.GoldenMasters == "" {
			t.Fatalf("contracts: %s declares no contracts.golden-masters", ReleaseConfig)
		}
		dir = d.GoldenMasters
	}
	dir = filepath.Join(root, dir)
	raw, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatalf("contracts: reading the golden-masters index: %v", err)
	}
	var index goldenIndex
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatalf("contracts: the golden-masters index is not JSON: %v", err)
	}
	named := map[string]bool{"index.json": true}
	for _, state := range index.States {
		for _, op := range state.Operations {
			if op.File != nil {
				named[filepath.ToSlash(*op.File)] = true
			}
			t.Run(state.Slug+"/"+op.OperationID, func(t *testing.T) {
				replay(t, opts, dir, state, op)
			})
		}
	}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".json") {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if !named[filepath.ToSlash(rel)] {
			if Updating() {
				return os.Remove(path)
			}
			t.Errorf("contracts: %s is a golden master no interaction of the index records; delete it (or run with %s=true)", rel, UpdateEnv)
		}
		return nil
	})
}

var templateParam = regexp.MustCompile(`\{([A-Za-z0-9_]+)\}`)

func replay(t *testing.T, opts GoldenOptions, dir string, state goldenState, op goldenOperation) {
	params := stringParams(opts.Setup(t, state.Name))
	expand := func(s string) string {
		return templateParam.ReplaceAllStringFunc(s, func(m string) string {
			v, ok := params[m[1:len(m)-1]]
			if !ok {
				t.Fatalf("contracts: %s names %s, which the state %q does not return", s, m, state.Name)
			}
			return v
		})
	}

	freeze := newFreezer()
	freeze.seed(params, state.Params)
	frozenParams := map[string]string{}
	for _, k := range sortedKeys(params) {
		frozenParams[k] = freeze.text(params[k])
	}
	if !equalParams(frozenParams, state.Params) {
		t.Errorf("contracts: the state %q returns the params %v, frozen %v; the index records %v", state.Name, params, frozenParams, state.Params)
	}

	target := strings.TrimRight(opts.BaseURL, "/") + expand(op.Path)
	if len(op.Query) > 0 {
		q := url.Values{}
		for _, name := range sortedKeys(op.Query) {
			switch v := op.Query[name].(type) {
			case string:
				q.Add(name, expand(v))
			case []any:
				for _, e := range v {
					q.Add(name, expand(fmt.Sprint(e)))
				}
			}
		}
		target += "?" + q.Encode()
	}
	var body io.Reader
	contentType := ""
	if len(op.Body) > 0 && string(op.Body) != "null" {
		// The index decoded, so the body is one JSON value.
		v, _ := parseJSON(op.Body)
		if s, ok := v.(string); ok {
			body, contentType = strings.NewReader(expand(s)), "text/plain"
		} else {
			body, contentType = strings.NewReader(printJSON(expandJSON(v, params))), "application/json"
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), op.Method, target, body)
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if opts.Prepare != nil {
		opts.Prepare(req)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != op.Status {
		t.Fatalf("contracts: %s %s in the state %q answered %d, the golden master records %d: %s", op.Method, op.Path, state.Name, res.StatusCode, op.Status, answer)
	}

	var frozen any
	if op.File != nil {
		v, err := parseJSON(answer)
		if err != nil {
			t.Fatalf("contracts: %s %s answered no JSON: %v: %s", op.Method, op.Path, err, answer)
		}
		if op.Frozen.ListFilteredTo != nil {
			filterList(t, v, *op.Frozen.ListFilteredTo, params)
		}
		frozen = freeze.value(v)
	}
	for _, name := range sortedKeys(op.ResponseHeaders) {
		got := res.Header.Get(name)
		if got == "" {
			t.Errorf("contracts: %s carries no %s header", op.OperationID, name)
			continue
		}
		if got = freeze.text(got); got != op.ResponseHeaders[name] {
			t.Errorf("contracts: %s's %s header is %q frozen, the golden master records %q", op.OperationID, name, got, op.ResponseHeaders[name])
		}
	}
	if op.File == nil {
		return
	}
	path := filepath.Join(dir, filepath.FromSlash(*op.File))
	committed, err := os.ReadFile(path)
	if err == nil && !Updating() {
		want, err := parseJSON(committed)
		if err == nil && equalJSON(want, frozen) {
			return
		}
	}
	if failure := checkFile(path, printJSON(frozen)); failure != "" {
		t.Error(failure)
	}
}

func equalParams(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// expandJSON replaces every string that is exactly "{param}" with the param.
func expandJSON(v any, params map[string]string) any {
	switch t := v.(type) {
	case string:
		if m := templateParam.FindStringSubmatch(t); m != nil && m[0] == t {
			if p, ok := params[m[1]]; ok {
				return p
			}
		}
		return t
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = expandJSON(e, params)
		}
		return out
	case *object:
		out := newObject()
		for _, k := range t.keys {
			out.set(k, expandJSON(t.vals[k], params))
		}
		return out
	}
	return v
}

// filterList keeps, in the array at a $.a.b path, only the entries whose JSON
// names one of the state's param values: the rows the state made, not the
// ones other tests left behind.
func filterList(t *testing.T, v any, path string, params map[string]string) {
	if !strings.HasPrefix(path, "$.") {
		t.Fatalf("contracts: listFilteredTo %s is not a $.a.b path", path)
	}
	parts := strings.Split(path[2:], ".")
	node := v
	for _, p := range parts[:len(parts)-1] {
		o, ok := node.(*object)
		if !ok {
			t.Fatalf("contracts: listFilteredTo %s does not lead to an array", path)
		}
		node = o.vals[p]
	}
	o, ok := node.(*object)
	if !ok {
		t.Fatalf("contracts: listFilteredTo %s does not lead to an array", path)
	}
	list, ok := o.vals[parts[len(parts)-1]].([]any)
	if !ok {
		t.Fatalf("contracts: listFilteredTo %s is not an array", path)
	}
	values := make([]string, 0, len(params))
	for _, p := range params {
		if p != "" {
			values = append(values, p)
		}
	}
	sort.Strings(values)
	kept := []any{}
	for _, e := range list {
		raw, _ := json.Marshal(toPlain(e))
		for _, p := range values {
			if bytes.Contains(raw, []byte(p)) {
				kept = append(kept, e)
				break
			}
		}
	}
	o.set(parts[len(parts)-1], kept)
}
