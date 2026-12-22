package contracts

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// OpenAPIFile is where a service commits its OpenAPI document, below the
// repository root. qits-ci publishes it as the declared @apidocs/<application>
// docs artifact; apidocs.Handler serves it at <prefix>/q/openapi.
const OpenAPIFile = "docs/openapi.yml"

// Mux is what a service registers its routes on. *http.ServeMux is one, and
// so is the recorder CheckOpenAPI hands over.
type Mux interface {
	Handle(pattern string, handler http.Handler)
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

// OpenAPIOptions say what CheckOpenAPI compares.
type OpenAPIOptions struct {
	// Register registers every route of the service on the mux, as the
	// service itself does.
	Register func(Mux)
	// File is the document, relative to the repository root; OpenAPIFile
	// when empty.
	File string
}

type recorder struct {
	*http.ServeMux
	patterns []string
}

func (r *recorder) Handle(pattern string, h http.Handler) {
	r.patterns = append(r.patterns, pattern)
	r.ServeMux.Handle(pattern, h)
}

func (r *recorder) HandleFunc(pattern string, h func(http.ResponseWriter, *http.Request)) {
	r.Handle(pattern, http.HandlerFunc(h))
}

var (
	pathParam    = regexp.MustCompile(`\{[^}]*\}`)
	openAPIVerbs = []string{"get", "put", "post", "delete", "patch", "head", "options"}
)

// operation is one operation of the document, or one method of a subtree it
// declares under x-qits-subtrees.
type operation struct {
	id, method, path string
	// Who may call it: roles, or the reason of x-qits-open (no sign-in) or
	// x-qits-any-caller (any valid token).
	roles           []string
	open, anyCaller *string
	// unread is why these could not be read.
	unread error
}

// key names the operation in RolesOptions.Exceptions.
func (o operation) key() string {
	if o.id == "" {
		return o.method + " " + o.path
	}
	return o.id
}

func (o operation) name() string {
	if o.id == "" {
		return o.key()
	}
	return fmt.Sprintf("%s (%s %s)", o.id, o.method, o.path)
}

// gap says what is wrong with how the operation names its callers, or "".
func (o operation) gap() string {
	said := 0
	for _, says := range []bool{len(o.roles) > 0, o.open != nil, o.anyCaller != nil} {
		if says {
			said++
		}
	}
	switch {
	case o.unread != nil:
		return "its callers cannot be read: " + strings.Join(strings.Fields(o.unread.Error()), " ")
	case said == 0:
		return "names no roles; name them as security scopes, or give x-qits-open or x-qits-any-caller with a reason"
	case said > 1:
		return "names its callers twice; use one of roles, x-qits-open and x-qits-any-caller"
	case o.open != nil && strings.TrimSpace(*o.open) == "":
		return "has an x-qits-open without a reason"
	case o.anyCaller != nil && strings.TrimSpace(*o.anyCaller) == "":
		return "has an x-qits-any-caller without a reason"
	}
	return ""
}

// openAPIDocument is what the checks read of a document. operations hold the
// subtrees' methods too.
type openAPIDocument struct {
	file       string
	raw        []byte
	operations []operation
	subtrees   map[string]bool
}

// readOpenAPI reads the document at file, OpenAPIFile when empty.
func readOpenAPI(t *testing.T, file string) openAPIDocument {
	t.Helper()
	if file == "" {
		file = OpenAPIFile
	}
	raw, err := os.ReadFile(filepath.Join(RepositoryRoot("."), file))
	if err != nil {
		t.Fatalf("contracts: reading the OpenAPI document: %v", err)
	}
	var tree yaml.Node
	if err := yaml.Unmarshal(raw, &tree); err == nil {
		for _, line := range shallowLines(&tree) {
			t.Errorf("contracts: %s line %d: a list or map in brackets goes on here, and must be indented deeper than its key; other YAML readers refuse it", file, line)
		}
	}
	var doc struct {
		Security yaml.Node                       `yaml:"security"`
		Paths    map[string]map[string]yaml.Node `yaml:"paths"`
		Subtrees map[string]map[string]yaml.Node `yaml:"x-qits-subtrees"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("contracts: %s is not YAML: %v", file, err)
	}
	out := openAPIDocument{file: file, raw: raw, subtrees: map[string]bool{}}
	read := func(paths map[string]map[string]yaml.Node) {
		for _, path := range sortedKeys(paths) {
			for _, verb := range openAPIVerbs {
				node, ok := paths[path][verb]
				if !ok {
					continue
				}
				var op struct {
					OperationID string    `yaml:"operationId"`
					Security    yaml.Node `yaml:"security"`
					Open        *string   `yaml:"x-qits-open"`
					AnyCaller   *string   `yaml:"x-qits-any-caller"`
				}
				if err := node.Decode(&op); err != nil {
					t.Fatalf("contracts: %s %s in %s is not an operation: %v", verb, path, file, err)
				}
				security := op.Security
				if security.IsZero() {
					security = doc.Security
				}
				o := operation{id: op.OperationID, method: strings.ToUpper(verb), path: path, open: op.Open, anyCaller: op.AnyCaller}
				o.roles, o.unread = securityRoles(security)
				out.operations = append(out.operations, o)
			}
		}
	}
	read(doc.Paths)
	read(doc.Subtrees)
	for path := range doc.Subtrees {
		out.subtrees[path] = true
	}
	return out
}

// shallowLines are the lines on which a value in brackets goes on without
// being indented deeper than its key. yaml.v3 reads that, YAML forbids it, and
// the landing app's client generator refuses the document.
func shallowLines(node *yaml.Node) []int {
	var out []int
	if node.Kind == yaml.MappingNode && node.Style&yaml.FlowStyle == 0 {
		for i := 0; i+1 < len(node.Content); i += 2 {
			if key, value := node.Content[i], node.Content[i+1]; value.Style&yaml.FlowStyle != 0 && value.Alias == nil {
				out = append(out, goesOnShallow(value, value.Line, key.Column)...)
			}
		}
	}
	for _, child := range node.Content {
		out = append(out, shallowLines(child)...)
	}
	return out
}

func goesOnShallow(node *yaml.Node, line, column int) []int {
	for _, child := range node.Content {
		if child.Line > line && child.Column <= column {
			return []int{child.Line}
		}
		if found := goesOnShallow(child, line, column); found != nil {
			return found
		}
	}
	return nil
}

// securityRoles are the scopes of every scheme of a security requirement.
func securityRoles(node yaml.Node) ([]string, error) {
	if node.IsZero() {
		return nil, nil
	}
	var requirements []map[string][]string
	if err := node.Decode(&requirements); err != nil {
		return nil, err
	}
	var roles []string
	for _, requirement := range requirements {
		for _, scopes := range requirement {
			roles = append(roles, scopes...)
		}
	}
	slices.Sort(roles)
	return slices.Compact(roles), nil
}

// CheckOpenAPI keeps the committed OpenAPI document in step with the routes,
// as the Java services' OpenApiSchemaExportTest keeps theirs in step with the
// code: every operation of the document is routed, every route registered
// with a method ("GET /x/api/things/{id}") is an operation of the document,
// and every operation has an operationId.
//
// It also reports, as a warning until RoleFindingsFail, an operation that does
// not say who may call it, and a pattern without a method ("/git/") that the
// document declares neither under x-qits-subtrees nor, for a single path,
// under paths. CheckRoles then holds the named roles to the running service.
//
// An operation with x-qits-action is a command of the qits CLI. Its names,
// columns, descriptions, roles and golden master are checked, and its command
// line is held to ActionsLockFile (see the README).
func CheckOpenAPI(t *testing.T, opts OpenAPIOptions) {
	t.Helper()
	doc := readOpenAPI(t, opts.File)
	rec := &recorder{ServeMux: http.NewServeMux()}
	opts.Register(rec)

	var roles roleReport
	documented, documentedPaths := map[string]bool{}, map[string]bool{}
	for _, op := range doc.operations {
		if gap := op.gap(); gap != "" {
			roles.find("%s: %s", op.name(), gap)
		}
		if doc.subtrees[op.path] {
			if op.id == "" {
				roles.find("%s: the subtree's method has no operationId", op.name())
			}
			continue
		}
		path := pathParam.ReplaceAllString(op.path, "{}")
		documented[op.method+" "+path], documentedPaths[path] = true, true
		if op.id == "" {
			t.Errorf("contracts: %s %s in %s has no operationId", op.method, op.path, doc.file)
		}
		req := httptest.NewRequest(op.method, pathParam.ReplaceAllString(op.path, "x"), nil)
		if _, pattern := rec.Handler(req); pattern == "" {
			t.Errorf("contracts: %s documents %s %s (%s), and no route serves it", doc.file, op.method, op.path, op.id)
		}
	}
	sort.Strings(rec.patterns)
	served := map[string]bool{}
	for _, pattern := range rec.patterns {
		method, path, ok := strings.Cut(pattern, " ")
		if !ok {
			method, path = "", pattern
		}
		if i := strings.Index(path, "/"); i > 0 {
			path = path[i:] // a host in the pattern
		}
		if method == "" {
			served[path] = true
			if !doc.subtrees[path] && !documentedPaths[pathParam.ReplaceAllString(path, "{}")] {
				roles.find("the route %s has no method; declare its methods and their callers under x-qits-subtrees", path)
			}
			continue
		}
		if !documented[method+" "+pathParam.ReplaceAllString(path, "{}")] {
			t.Errorf("contracts: the route %s is not in %s; document it", pattern, doc.file)
		}
	}
	for _, path := range sortedKeys(doc.subtrees) {
		if !served[path] {
			roles.find("x-qits-subtrees declares %s, and no route without a method serves it", path)
		}
	}
	roles.finish(t, "openapi.txt")
	checkActions(t, doc)
}
