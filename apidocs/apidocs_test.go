package apidocs

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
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

func serve(method, target string, header map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	Handler([]byte(doc)).ServeHTTP(rec, req)
	return rec
}

func TestEachFormHasItsOwnStrongETag(t *testing.T) {
	yamlTag := serve("GET", "/q/openapi", nil).Header().Get("ETag")
	jsonTag := serve("GET", "/q/openapi?format=json", nil).Header().Get("ETag")
	if !strings.HasPrefix(yamlTag, `"`) || !strings.HasPrefix(jsonTag, `"`) || yamlTag == jsonTag {
		t.Fatalf("yaml %s, json %s", yamlTag, jsonTag)
	}
	if again := serve("GET", "/q/openapi", nil).Header().Get("ETag"); again != yamlTag {
		t.Fatalf("a new handler for the same document answers %s, not %s", again, yamlTag)
	}
	if got := serve("GET", "/q/openapi", map[string]string{"Accept": "application/json"}).Header().Get("ETag"); got != jsonTag {
		t.Fatalf("json by Accept answers %s, not %s", got, jsonTag)
	}
}

func TestIfNoneMatch(t *testing.T) {
	tag := etag([]byte(doc))
	jsonTag := serve("GET", "/q/openapi?format=json", nil).Header().Get("ETag")
	for name, c := range map[string]struct {
		header string
		want   int
	}{
		"same tag":           {tag, http.StatusNotModified},
		"weak":               {"W/" + tag, http.StatusNotModified},
		"list":               {`"a,b", W/"c" , ` + tag, http.StatusNotModified},
		"any":                {"*", http.StatusNotModified},
		"other tag":          {`"other"`, http.StatusOK},
		"list without it":    {`"a", W/"b"`, http.StatusOK},
		"tag without quotes": {strings.Trim(tag, `"`), http.StatusOK},
		"tag of the JSON":    {jsonTag, http.StatusOK},
	} {
		for _, method := range []string{"GET", "HEAD"} {
			t.Run(name+" "+method, func(t *testing.T) {
				rec := serve(method, "/q/openapi", map[string]string{"If-None-Match": c.header})
				if rec.Code != c.want {
					t.Fatalf("status %d, want %d", rec.Code, c.want)
				}
				if wantBody := method == "GET" && c.want == http.StatusOK; (rec.Body.Len() > 0) != wantBody {
					t.Fatalf("body %q", rec.Body)
				}
				h := rec.Header()
				if h.Get("ETag") != tag || h.Get("Cache-Control") != "no-cache" || h.Get("Vary") != "Accept" {
					t.Fatalf("headers %v", h)
				}
			})
		}
	}
}

func TestHeadAnswersTheHeadersOfGet(t *testing.T) {
	get, head := serve("GET", "/q/openapi", nil), serve("HEAD", "/q/openapi", nil)
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Fatalf("head: %d %q", head.Code, head.Body)
	}
	if !reflect.DeepEqual(head.Header(), get.Header()) {
		t.Fatalf("head %v, get %v", head.Header(), get.Header())
	}
}

func TestKeepsTheVaryOfAWrapper(t *testing.T) {
	rec := httptest.NewRecorder()
	rec.Header().Set("Vary", "Origin")
	Handler([]byte(doc)).ServeHTTP(rec, httptest.NewRequest("GET", "/q/openapi", nil))
	if got := rec.Header().Values("Vary"); !reflect.DeepEqual(got, []string{"Origin", "Accept"}) {
		t.Fatalf("vary %v", got)
	}
}
