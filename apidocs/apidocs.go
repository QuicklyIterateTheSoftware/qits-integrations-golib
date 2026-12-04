// Package apidocs serves a service's OpenAPI document at <prefix>/q/openapi,
// where the Java services serve theirs and where the edge links each
// service's API docs. The document is the committed docs/openapi.yml, which
// qits-ci also publishes as @apidocs/<application>; contracts.CheckOpenAPI
// keeps it in step with the service's routes.
//
//	//go:embed openapi.yml (in a docs package)
//	q.Handle("GET /q/openapi", apidocs.Handler(docs.OpenAPI))
package apidocs

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"gopkg.in/yaml.v3"
)

// Handler answers the document as YAML, or as JSON for ?format=json or an
// Accept header that prefers application/json, as Quarkus does. It panics on
// a document that is not YAML, so a broken one stops the service at start.
func Handler(doc []byte) http.Handler {
	var tree any
	if err := yaml.Unmarshal(doc, &tree); err != nil {
		panic(fmt.Sprintf("apidocs: the OpenAPI document is not YAML: %v", err))
	}
	asJSON, err := json.Marshal(plain(tree))
	if err != nil {
		panic(fmt.Sprintf("apidocs: the OpenAPI document cannot be written as JSON: %v", err))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		format := r.URL.Query().Get("format")
		if format == "json" || (format == "" && strings.HasPrefix(r.Header.Get("Accept"), "application/json")) {
			w.Header().Set("Content-Type", "application/json;charset=UTF-8")
			_, _ = w.Write(asJSON)
			return
		}
		w.Header().Set("Content-Type", "application/yaml;charset=UTF-8")
		_, _ = w.Write(doc)
	})
}

// plain turns yaml.v3's map[string]any (and any map[any]any) into values
// encoding/json writes.
func plain(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			t[k] = plain(e)
		}
		return t
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[fmt.Sprint(k)] = plain(e)
		}
		return out
	case []any:
		for i, e := range t {
			t[i] = plain(e)
		}
		return t
	}
	return v
}
