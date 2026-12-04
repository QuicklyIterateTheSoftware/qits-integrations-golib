package contracts

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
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

// CheckOpenAPI keeps the committed OpenAPI document in step with the routes,
// as the Java services' OpenApiSchemaExportTest keeps theirs in step with the
// code: every operation of the document is routed, every route registered
// with a method ("GET /x/api/things/{id}") is an operation of the document,
// and every operation has an operationId. A pattern without a method ("/git/")
// is a subtree the service serves itself: it routes the operations under it
// and is not itself an operation.
func CheckOpenAPI(t *testing.T, opts OpenAPIOptions) {
	t.Helper()
	file := opts.File
	if file == "" {
		file = OpenAPIFile
	}
	raw, err := os.ReadFile(filepath.Join(RepositoryRoot("."), file))
	if err != nil {
		t.Fatalf("contracts: reading the OpenAPI document: %v", err)
	}
	var doc struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("contracts: %s is not YAML: %v", file, err)
	}
	rec := &recorder{ServeMux: http.NewServeMux()}
	opts.Register(rec)

	documented := map[string]bool{}
	for _, path := range sortedKeys(doc.Paths) {
		for _, verb := range openAPIVerbs {
			node, ok := doc.Paths[path][verb]
			if !ok {
				continue
			}
			var op struct {
				OperationID string `yaml:"operationId"`
			}
			if err := node.Decode(&op); err != nil {
				t.Fatalf("contracts: %s %s in %s is not an operation: %v", verb, path, file, err)
			}
			method := strings.ToUpper(verb)
			documented[method+" "+pathParam.ReplaceAllString(path, "{}")] = true
			if op.OperationID == "" {
				t.Errorf("contracts: %s %s in %s has no operationId", method, path, file)
			}
			req := httptest.NewRequest(method, pathParam.ReplaceAllString(path, "x"), nil)
			if _, pattern := rec.Handler(req); pattern == "" {
				t.Errorf("contracts: %s documents %s %s (%s), and no route serves it", file, method, path, op.OperationID)
			}
		}
	}
	sort.Strings(rec.patterns)
	for _, pattern := range rec.patterns {
		method, path, ok := strings.Cut(pattern, " ")
		if !ok {
			continue
		}
		if i := strings.Index(path, "/"); i > 0 {
			path = path[i:] // a host in the pattern
		}
		if !documented[method+" "+pathParam.ReplaceAllString(path, "{}")] {
			t.Errorf("contracts: the route %s is not in %s; document it", pattern, file)
		}
	}
}
