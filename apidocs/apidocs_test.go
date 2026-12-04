package apidocs

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"testing"
)

const doc = "openapi: 3.1.0\ninfo:\n  title: t\npaths:\n  /x/api/things:\n    get:\n      operationId: listThings\n"

func TestServesYamlAndJSON(t *testing.T) {
	h := Handler([]byte(doc))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/x/q/openapi", nil))
	if got, _ := io.ReadAll(rec.Body); string(got) != doc || rec.Header().Get("Content-Type") != "application/yaml;charset=UTF-8" {
		t.Fatalf("yaml: %q %s", got, rec.Header().Get("Content-Type"))
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/x/q/openapi?format=json", nil))
	var v map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil || v["openapi"] != "3.1.0" {
		t.Fatalf("json: %v %s", err, rec.Body)
	}
}

func TestRefusesABrokenDocument(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("a broken document did not panic")
		}
	}()
	Handler([]byte("a: [b"))
}
