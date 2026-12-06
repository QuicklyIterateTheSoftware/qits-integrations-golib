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

func TestJSONForAcceptHeaderWithNumberKeysAndLists(t *testing.T) {
	src := "openapi: 3.1.0\npaths:\n  /a:\n    get:\n      tags: [x, y]\n      responses:\n        200:\n          description: ok\n"
	h := Handler([]byte(src))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/q/openapi", nil)
	req.Header.Set("Accept", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Type") != "application/json;charset=UTF-8" {
		t.Fatalf("content type %s", rec.Header().Get("Content-Type"))
	}
	var v struct {
		Paths map[string]struct {
			Get struct {
				Tags      []string
				Responses map[string]struct{ Description string }
			}
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("json: %v %s", err, rec.Body)
	}
	get := v.Paths["/a"].Get
	if len(get.Tags) != 2 || get.Tags[1] != "y" || get.Responses["200"].Description != "ok" {
		t.Fatalf("json: %s", rec.Body)
	}
}

func TestFormatYamlWinsOverAcceptHeader(t *testing.T) {
	h := Handler([]byte(doc))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/q/openapi?format=yaml", nil)
	req.Header.Set("Accept", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Body.String() != doc {
		t.Fatalf("got %s", rec.Body)
	}
}

func TestRefusesADocumentJSONCannotHold(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("a NaN did not panic")
		}
	}()
	Handler([]byte("openapi: 3.1.0\nx: .nan\n"))
}
