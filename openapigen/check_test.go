package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// repository is a service on disk that check accepts. Files replace or, when
// empty, remove its own.
func repository(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	module, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOWORK", filepath.Join(root, "go.work"))
	t.Setenv("GOFLAGS", "")
	put(t, root, "go.work", "go 1.27.0\n\nuse (\n\t.\n\t"+module+"\n)\n")
	put(t, root, "go.mod", "module example.test/service\n\ngo 1.27.0\n")
	put(t, root, "main.go", service+serve)
	put(t, root, document, things)
	if err := write(root); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if content == "" {
			if err := os.RemoveAll(filepath.Join(root, name)); err != nil {
				t.Fatal(err)
			}
			continue
		}
		put(t, root, name, content)
	}
	return root
}

func put(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDiffFailsOnStaleCode(t *testing.T) {
	root := repository(t, nil)
	if err := diff(root); err != nil {
		t.Errorf("fresh code: %v", err)
	}
	put(t, root, document, strings.Replace(things, "[ACTIVE, TIMED_OUT]", "[ACTIVE, TIMED_OUT, GONE]", 1))
	if err := diff(root); err == nil || !strings.Contains(err.Error(), generatedFile+" is stale") {
		t.Errorf("a new enum value: %v", err)
	}
	if err := write(root); err != nil {
		t.Fatal(err)
	}
	if err := diff(root); err != nil {
		t.Errorf("generated again: %v", err)
	}
	if err := os.Remove(filepath.Join(root, generatedFile)); err != nil {
		t.Fatal(err)
	}
	if err := diff(root); err == nil || !strings.Contains(err.Error(), "has no generated code") {
		t.Errorf("no generated code: %v", err)
	}
}

// literalHead is a file of the service, up to line 12.
const literalHead = `package main

import (
	"time"

	"example.test/service/internal/apigen"
)

type own = apigen.Error

var _ = time.Time{}

`

// making is a service that makes the value expr.
func making(expr string) map[string]string {
	return map[string]string{"more.go": literalHead + "func more(s apigen.State) any {\n\treturn " + expr + "\n}\n"}
}

func TestCheck(t *testing.T) {
	const imports = "package main\n\nimport \"net/http\"\n\nvar serve = func(http.ResponseWriter, *http.Request) {}\n\n"
	const lone = "\nfunc main() { _ = http.ListenAndServe(\":0\", nil) }\n"
	bare := func(files map[string]string) map[string]string { // no document
		files["docs"], files["internal"] = "", ""
		return files
	}
	for _, c := range []struct {
		name  string
		files map[string]string
		want  string // "" when check passes
	}{
		{"a service that follows its document", nil, ""},
		{"no Go module", map[string]string{"go.mod": "", "internal": ""}, ""},
		{"no generated code", map[string]string{"internal": ""}, "has no generated code"},
		{"stale code", map[string]string{document: strings.Replace(things, "summary: Read a thing.", "summary: Read it.", 1)}, "is stale"},
		{"edited code", map[string]string{generatedFile: "package apigen\n"}, "is stale"},
		{"a second file in the generated package", map[string]string{generatedDir + "/more.go": "package apigen\n\nvar StateGone = State{\"GONE\"}\n"}, "internal/apigen/more.go does not belong there"},
		{"a group nobody registers", map[string]string{"main.go": strings.Replace(service, "\tapigen.RegisterFiles(mux, service{}, apicall.Open, failed)\n", "", 1) + serve}, "nothing calls apigen.RegisterFiles"},
		{"a group only a test registers", map[string]string{
			"main.go":      strings.Replace(service, "\tapigen.RegisterFiles(mux, service{}, apicall.Open, failed)\n", "", 1) + serve,
			"main_test.go": "package main\n\nimport \"example.test/service/internal/apigen\"\n\nvar _ = apigen.RegisterFiles\n",
		}, "nothing calls apigen.RegisterFiles"},

		{"a route on a ServeMux", map[string]string{"more.go": imports + "const prefix = \"/x\"\n\nfunc init() {\n\troutes().HandleFunc(\"GET \"+prefix, serve)\n}\n"}, "more.go:10 registers GET /x by hand"},
		{"a route on the default mux", map[string]string{"more.go": imports + "func init() { http.HandleFunc(\"/x\", serve) }\n"}, "more.go:7 registers /x by hand"},
		{"a route on an interface", map[string]string{"more.go": imports + "type mux interface{ Handle(string, http.Handler) }\n\nfunc more(m mux) { m.Handle(\"/x\", http.HandlerFunc(serve)) }\n"}, "more.go:9 registers /x by hand"},
		{"a mux that is a function", map[string]string{"more.go": imports + "func more(route func(string, http.HandlerFunc)) { route(\"/x\", serve) }\n"}, "more.go:7 registers /x by hand"},
		{"a helper that passes the pattern on", map[string]string{"more.go": imports + "func more(m *http.ServeMux) {\n\troute := func(pattern string, h http.HandlerFunc) { m.Handle(pattern, h) }\n\troute(\"/x\", serve)\n}\n"}, "more.go:9 registers /x by hand"},
		{"a helper of another type", map[string]string{"more.go": imports + "func more(m *http.ServeMux, pattern string, roles []string) { m.HandleFunc(pattern, serve) }\n"}, "more.go:7 registers routes by hand, their patterns no constants"},
		{"a registration as a value", map[string]string{"more.go": imports + "func more(m *http.ServeMux) any { return m.HandleFunc }\n"}, "more.go:7 registers routes by hand"},
		{"an operation registered by hand", map[string]string{
			"more.go":      imports + "func more(m *http.ServeMux) { m.HandleFunc(\"GET /things/{id}\", serve) }\n",
			exceptionsFile: "exceptions:\n  - { route: \"GET /things/{id}\", reason: x }\n",
		}, "an operation of docs/openapi.yml; the generated"},

		{"an exception", map[string]string{
			"more.go":      imports + "func more(m *http.ServeMux) { m.HandleFunc(\"/x/q/\", serve) }\n",
			exceptionsFile: "exceptions:\n  - { route: /x/q/, reason: health }\n",
		}, ""},
		{"a file's exception", map[string]string{
			"more.go":      imports + "func more(m *http.ServeMux, p []string) { m.HandleFunc(p[0], serve) }\n",
			exceptionsFile: "exceptions:\n  - { file: more.go, reason: a proxy }\n",
		}, ""},
		{"a file's exception for a constant", map[string]string{
			"more.go":      imports + "func more(m *http.ServeMux, p []string) {\n\tm.HandleFunc(p[0], serve)\n\tm.HandleFunc(\"/x\", serve)\n}\n",
			exceptionsFile: "exceptions:\n  - { file: more.go, reason: a proxy }\n",
		}, "more.go:9 registers /x by hand"},
		{"an exception without a reason", map[string]string{exceptionsFile: "exceptions:\n  - { route: /x/q/ }\n"}, "and a reason"},
		{"an exception nothing needs", map[string]string{exceptionsFile: "exceptions:\n  - { route: /x/q/, reason: health }\n"}, "excepts /x/q/, which no code registers"},
		{"a word the file does not have", map[string]string{exceptionsFile: "out: internal/api\n"}, "not found"},

		{"a struct without a required field", making("apigen.Thing{ID: \"\", State: s, Count: 0, At: time.Time{}, Tags: nil, Node: nil}"), "more.go:14 makes apigen.Thing without Maybe, Body, which docs/openapi.yml requires"},
		{"a pointer to one", making("&apigen.Base{}"), "more.go:14 makes an empty apigen.Base"},
		{"one in a list without its type", making("[]*apigen.Error{{}}"), "more.go:14 makes an empty apigen.Error"},
		{"one under a name of the service", making("own{}"), "more.go:14 makes an empty apigen.Error"},
		{"one whose fields are all there or optional", making("[]any{apigen.Base{ID: \"\"}, apigen.Error{\"\"}, apigen.Node{}}"), ""},
		{"an empty one beside an error", map[string]string{"more.go": literalHead + "func more(err error) (*own, int, error) { return &own{}, 0, err }\n"}, ""},
		{"an empty one beside no error", map[string]string{"more.go": literalHead + "func more() (own, error) { return own{}, nil }\n"}, "more.go:13 makes an empty apigen.Error"},
		{"a half one beside an error", map[string]string{"more.go": literalHead + "func more(err error) (apigen.Thing, error) { return apigen.Thing{Count: 1}, err }\n"}, "more.go:13 makes apigen.Thing without ID, State"},
		{"structs in a test", map[string]string{"main_test.go": "package main\n\nimport \"example.test/service/internal/apigen\"\n\nvar _ = apigen.Error{}\n"}, ""},

		{"routes in a test and its kit", map[string]string{
			"main_test.go":            "package main\n\nimport (\n\t\"net/http\"\n\n\t\"example.test/service/internal/testkit\"\n)\n\nfunc init() { http.Handle(\"/x\", testkit.Fake()) }\n",
			"internal/testkit/kit.go": "package testkit\n\nimport \"net/http\"\n\nfunc Fake() http.Handler {\n\tm := http.NewServeMux()\n\tm.Handle(\"/y\", nil)\n\treturn m\n}\n",
		}, ""},
		{"routes and no document", bare(map[string]string{"main.go": imports + "func init() { http.HandleFunc(\"GET /x\", serve) }\n" + lone}), "main.go:7 registers GET /x by hand"},
		{"routes of the library", map[string]string{"more.go": "package main\n\nimport \"" + golib + "/health\"\n\nfunc init() { (&health.Registry{}).Register(routes()) }\n"}, ""},
		{"no routes and no document", bare(map[string]string{"main.go": "package main\n\nfunc main() {}\n"}), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := check(repository(t, c.files), "")
			switch {
			case c.want == "" && err != nil:
				t.Error(err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Errorf("%v, want %q", err, c.want)
			}
		})
	}
}

// Code that cannot be read is the one thing said: what it registers is not known,
// so neither is what is missing.
func TestCheckSaysWhyTheCodeCannotBeRead(t *testing.T) {
	health := map[string]string{exceptionsFile: "exceptions:\n  - { route: /x/q/, reason: health }\n"}
	for _, c := range []struct{ name, file, content, want string }{
		{"an import that is not there", "more.go", "package main\n\nimport _ \"example.test/service/internal/gone\"\n", "more.go:3:8: "},
		{"a package that is not to be had", "internal/x/x.go", "package x\n\nimport _ \"example.test/other/y\"\n", "example.test/other/y"},
		{"a type error", "more.go", "package main\n\nvar x int = \"\"\n", "more.go:3:13: cannot use"},
		{"a type error no program reaches", "internal/x/x.go", "package x\n\nvar x int = \"\"\n", "x.go:3:13: cannot use"},
		{"a file that is no Go", "more.go", "package main\n\nfunc {\n", "more.go:3:6: "},
		{"two packages in one folder", "more.go", "package other\n", "found packages main (main.go) and other (more.go)"},
		{"a workspace without the module", "go.work", "go 1.27.0\n\nuse GOLIB\n", "does not contain modules listed in go.work"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("GOPROXY", "off")
			root := repository(t, health)
			module, err := filepath.Abs("..")
			if err != nil {
				t.Fatal(err)
			}
			put(t, root, c.file, strings.Replace(c.content, "GOLIB", module, 1))
			err = check(root, "")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v, want %q", err, c.want)
			}
			for _, wrong := range []string{"nothing calls", "no code registers"} {
				if strings.Contains(err.Error(), wrong) {
					t.Errorf("%v: it blames the service's code", err)
				}
			}
		})
	}
}

func TestARepositoryIsLeftOutByNameWithAReason(t *testing.T) {
	root := repository(t, map[string]string{"internal": ""}) // check refuses it
	list := filepath.Join(t.TempDir(), "left-out.yml")
	for _, c := range []struct{ list, want string }{
		{"service: it is replaced\n", ""},
		{"other: it is replaced\n", "has no generated code"},
		{"service: ''\n", "service is left out without a reason"},
		{"- service\n", "cannot unmarshal"},
	} {
		if err := os.WriteFile(list, []byte(c.list), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := check(root, list); (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v, want %q", c.list, err, c.want)
		}
	}
	if err := check(root, list+".gone"); err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Errorf("a list that is not there: %v", err)
	}
}

// What the generated code does when it runs.
func TestTheGeneratedCodeServes(t *testing.T) {
	const program = `
func main() {
	mux := http.NewServeMux()
	answer := func(a apigen.GetThingAnswer, err error) { given, failure = a, err }
	apigen.RegisterBigThings(mux, scripted{}, apicall.Open, func(_ *http.Request, err error) any {
		return map[string]string{"failed": err.Error()}
	})
	call := func(method, path, body string) {
		w, r := httptest.NewRecorder(), httptest.NewRequest(method, path, strings.NewReader(body))
		mux.ServeHTTP(w, r)
		fmt.Printf("%d %s %s\n", w.Code, w.Header().Get("Content-Type"), strings.TrimSpace(w.Body.String()))
	}
	thing := apigen.Thing{State: apigen.StateTimedOut, Tags: []string{}, Body: json.RawMessage("{\"b\":1,\"a\":2}")}
	answer(apigen.GetThing200(thing), nil)
	call("GET", "/things/1", "")
	answer(apigen.GetThing200(apigen.Thing{}), nil)
	call("GET", "/things/1", "")
	answer(apigen.GetThingAnswer{}, nil)
	call("GET", "/things/1", "")
	answer(apigen.GetThing404(apigen.Error{Error: "x"}), errors.New("broken"))
	call("GET", "/things/1", "")
	call("GET", "/things/1?limit=", "")
	call("PUT", "/things/1", "{\"state\":\"ACTIVE\",\"body\":[1, 2]}")
	call("PUT", "/things/1", "{\"state\":\"ACTIVE\",\"body\":[1, 2]} and more")
	call("PUT", "/things/1", "{\"state\":\"FOO\"}")
	call("PUT", "/things/1", "{")
	call("PUT", "/things/1", strings.Repeat(" ", 200))
	call("GET", "/things/", "")
	call("PUT", "/things/locked", "{}")
	// The same service, saying otherwise once.
	mux = http.NewServeMux()
	apigen.RegisterBigThings(mux, scripted{}, apicall.Open, func(*http.Request, error) any { return "<" },
		apicall.Options{LooseParameters: true, TextAfterBody: true, NoNewline: true, PlainHTML: true, ContentLength: true})
	call("GET", "/things/1?limit=", "")
	call("PUT", "/things/1", "{\"state\":\"ACTIVE\",\"body\":[1, 2]} and more")
}

var (
	given   apigen.GetThingAnswer
	failure error
)

type scripted struct{ service }

func (scripted) GetThing(_ context.Context, call apigen.GetThingCall) (apigen.GetThingAnswer, error) {
	if limit, err := call.Limit(); limit != nil || err != nil {
		return apigen.GetThing404(apigen.Error{Error: err.Error()}), nil
	}
	return given, failure
}

func (scripted) PutThing(_ context.Context, call apigen.PutThingCall) (apigen.PutThingAnswer, error) {
	if call.ID() == "locked" {
		return apigen.PutThing409Empty(), nil
	}
	body, err := call.Body(100)
	var enum *apicall.EnumError
	var large *http.MaxBytesError
	switch {
	case errors.As(err, &enum):
		return apigen.PutThing409AsError(apigen.Error{Error: "enum " + enum.Enum + " " + enum.Value}), nil
	case errors.As(err, &large):
		return apigen.PutThing409AsError(apigen.Error{Error: "large"}), nil
	case err != nil:
		return apigen.PutThing409AsError(apigen.Error{Error: "unreadable"}), nil
	case body.State != apigen.StateActive || string(body.Body) != "[1, 2]":
		return apigen.PutThing409AsError(apigen.Error{Error: "wrong"}), nil
	}
	return apigen.PutThing204(), nil
}
`
	code := strings.Replace(service, "\"encoding/json\"\n\t\"net/http\"\n", "\"encoding/json\"\n\t\"errors\"\n\t\"fmt\"\n\t\"net/http\"\n\t\"net/http/httptest\"\n\t\"strings\"\n", 1) + program
	run := exec.Command("go", "run", ".")
	run.Dir = repository(t, map[string]string{"main.go": code})
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := `200 application/json {"id":"","state":"TIMED_OUT","count":0,"at":"0001-01-01T00:00:00Z","tags":[],"maybe":null,"parent":null,"kind":null,"node":null,"body":{"b":1,"a":2}}
500 application/json {"failed":"json: error calling MarshalText for type *apigen.State: \"\" is no value of the enum State"}
500 application/json {"failed":"apicall: the handler gave no answer"}
500 application/json {"failed":"broken"}
404 application/json {"error":"the query parameter limit: it is empty"}
204  
409 application/json {"error":"unreadable"}
409 application/json {"error":"enum State FOO"}
409 application/json {"error":"unreadable"}
409 application/json {"error":"large"}
200 application/json []
409  
500 application/json "<"
204  
`
	if string(out) != want {
		t.Errorf("got\n%s\nwant\n%s", out, want)
	}
}
