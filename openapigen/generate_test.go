package main

import (
	"go/ast"
	"go/parser"
	"go/types"
	"os"
	"slices"
	"strings"
	"testing"
)

const head = "openapi: 3.1.0\ncomponents:\n  schemas:\n"

const things = head + `    State:
      type: string
      enum: [ACTIVE, TIMED_OUT]
    Mode: { type: string, enum: [FAST] }
    SameState: { $ref: "#/components/schemas/State" }
    Instant: { type: string, format: date-time }
    UUID: { type: string, format: uuid }
    JsonNode: { x-qits-raw: true, type: object, properties: { array: { type: boolean } } }
    Error: { type: object, required: [error], properties: { error: { type: string } } }
    Base:
      type: object
      required: [id]
      properties:
        id: { $ref: "#/components/schemas/UUID" }
    Node:
      type: object
      nullable: true
      properties: { children: { type: array, items: { $ref: "#/components/schemas/Node" } } }
    Thing:
      description: A thing.
      allOf:
      - $ref: "#/components/schemas/Base"
      - type: object
        required: [state, count, at, tags, maybe, node, body]
        properties:
          state: { $ref: "#/components/schemas/State" }
          count: { type: integer, format: int32 }
          at: { $ref: "#/components/schemas/Instant" }
          tags: { type: array, items: { type: string } }
          maybe: { type: [string, "null"] }
          note: { type: string }
          size: { type: integer }
          parent:
            oneOf:
            - $ref: "#/components/schemas/Base"
            - type: "null"
          kind: { type: string, enum: [a, null] }
          before: { $ref: "#/components/schemas/State" }
          node: { $ref: "#/components/schemas/Node" }
          body: { $ref: "#/components/schemas/JsonNode" }
          "time.zone": { type: string }
          counts: { type: object, additionalProperties: { type: integer } }
  parameters:
    Verbose: { name: verbose, in: query, schema: { type: boolean } }
  responses:
    Missing: { description: Not there., content: { application/json: { schema: { $ref: "#/components/schemas/Error" } } } }
paths:
  /things/{id}:
    parameters:
    - { name: id, in: path, required: true, schema: { $ref: "#/components/schemas/UUID" } }
    get:
      operationId: getThing
      summary: Read a thing.
      tags: [Big Things]
      parameters:
      - { name: view, in: query, schema: { type: string, enum: [full, brief] } }
      - { name: state, in: query, schema: { type: array, items: { $ref: "#/components/schemas/SameState" } } }
      - { name: limit, in: query, schema: { type: integer } }
      - { name: text, in: query, schema: { type: string } }
      - { name: X-Mode, in: header, required: true, schema: { $ref: "#/components/schemas/Mode" } }
      - $ref: "#/components/parameters/Verbose"
      responses:
        "200": { description: The thing., content: { application/json: { schema: { $ref: "#/components/schemas/Thing" } } } }
        "404": { $ref: "#/components/responses/Missing" }
    put:
      operationId: putThing
      tags: [Big Things]
      requestBody: { required: true, content: { application/json: { schema: { $ref: "#/components/schemas/Thing" } } } }
      responses:
        "204": { description: Done. }
        "409":
          x-qits-empty: the thing is locked
          content: { application/json: { schema: { oneOf: [ { $ref: "#/components/schemas/Error" }, { $ref: "#/components/schemas/Base" } ] } } }
  /things/{id}/files/{file}:
    get:
      operationId: getFile
      tags: [Files]
      x-qits-raw: a file
      parameters:
      - { name: id, in: path, required: true, schema: { type: string } }
      - { name: file, in: path, required: true, x-qits-rest: true, schema: { type: string } }
      responses:
        "200": { content: { "*/*": {} } }
  /things/:
    get:
      operationId: listThings
      tags: [Big Things]
      responses:
        "200": { content: { application/json: { schema: { type: array, items: { $ref: "#/components/schemas/Thing" } } } } }
`

func TestGenerate(t *testing.T) {
	code, _, err := generate([]byte(things), "apigen")
	if err != nil {
		t.Fatal(err)
	}
	flat := strings.Join(strings.Fields(string(code)), " ")
	for _, want := range []string{
		"type State struct{ isState string }",
		`StateActive = State{"ACTIVE"} StateTimedOut = State{"TIMED_OUT"} )`,
		"type Instant = time.Time",
		"type JSONNode = json.RawMessage",
		// The order of the document, null and absent as it says.
		"// Thing: A thing. type Thing struct {" +
			" ID UUID `json:\"id\"`" +
			" State State `json:\"state\"`" +
			" Count int32 `json:\"count\"`" +
			" At Instant `json:\"at\"`" +
			" Tags []string `json:\"tags\"`" +
			" Maybe *string `json:\"maybe\"`" +
			" Note string `json:\"note,omitempty\"`" +
			" Size *int64 `json:\"size,omitempty\"`" +
			" Parent *Base `json:\"parent\"`" +
			" Kind *ThingKind `json:\"kind\"`" +
			" Before State `json:\"before,omitzero\"`" +
			" Node *Node `json:\"node\"`" +
			" Body JSONNode `json:\"body\"`" +
			" TimeZone string `json:\"time.zone,omitempty\"`" +
			" Counts map[string]int64 `json:\"counts,omitempty\"` }",
		"func (c GetThingCall) ID() UUID {",
		"func (c GetThingCall) View() (GetThingView, error) {",
		"func (c GetThingCall) State() ([]SameState, error) { return apicall.List(c.isGetThingCall, \"state\", ParseState) }",
		"func (c GetThingCall) Limit() (*int64, error) {",
		"func (c GetThingCall) XMode() (Mode, error) { return apicall.Required(",
		"func (c GetThingCall) Verbose() (*bool, error) {",
		"func (c PutThingCall) Body(limit int64) (Thing, error) {",
		"func GetThing404(body Error) GetThingAnswer {",
		"func PutThing204() PutThingAnswer {",
		"// PutThing409Empty answers 409 without a body: the thing is locked func PutThing409Empty() PutThingAnswer { return PutThingAnswer{apicall.Empty(409)} }",
		"func (c GetThingCall) Text() string {",
		`func (c GetThingCall) HasText() bool { return c.isGetThingCall.Given("query", "text") }`,
		"gate apicall.Gate, fail apicall.Failure, options ...apicall.Options) {",
		"func PutThing409AsError(body Error) PutThingAnswer {",
		"func PutThing409AsBase(body Base) PutThingAnswer {",
		`Pattern: "GET /things/{id}/files/{file...}"`,
		`Pattern: "GET /things/{$}"`,
		"GetFile(w http.ResponseWriter, r *http.Request)",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("the code lacks %s", want)
		}
	}
	if t.Failed() {
		t.Log(string(code))
	}
}

// Nothing the document says is passed over.
func TestGenerateRefuses(t *testing.T) {
	schema := func(s string) string { return head + "    A: " + s }
	property := func(s string) string { return schema("{ type: object, properties: { b: " + s + " } }") }
	operation := func(s string) string {
		return "openapi: 3.1.0\npaths: { '/a/{b}': { get: { operationId: a, " + s + " } } }"
	}
	const ok = `responses: { "200": {} }`
	const b = "parameters: [{ name: b, in: path, schema: { type: string } }], "
	for _, c := range []struct{ name, doc, want string }{
		{"another version", "swagger: '2.0'", "only version 3"},
		{"a key given twice", schema("{ type: string, type: integer }"), "already defined"},
		{"a second document", schema("{ type: string }") + "\n---\nopenapi: 3.1.0", "more than one document"},
		{"a union", property("{ oneOf: [{ type: string }, { type: integer }] }"), "is a union"},
		{"two types", property("{ type: [string, integer] }"), "of type string and integer"},
		{"an enum of numbers", property("{ type: integer, enum: [1, 2] }"), "no string"},
		{"an enum with a number", property("{ type: string, enum: [a, 1] }"), "no string"},
		{"an empty enum", property("{ type: string, enum: [] }"), "something else than strings"},
		{"an enum's empty value", property(`{ type: string, enum: [""] }`), "are both AB in Go"},
		{"two values of one name", schema("{ type: string, enum: [a-b, a_b] }"), "are both AAB in Go"},
		{"properties beside others", property("{ type: object, properties: {}, additionalProperties: { type: string } }"), "which no struct holds"},
		{"an unknown keyword", property("{ type: object, patternProperties: {} }"), "has patternProperties"},
		{"not", property("{ not: { type: string } }"), "has not"},
		{"items without a type", property("{ items: { type: string } }"), "has items"},
		{"an unknown type", property("{ type: text }"), `the unknown type "text"`},
		{"an unknown format", property("{ type: integer, format: uint64 }"), "has no Go type"},
		{"properties of a string", property("{ type: string, properties: {} }"), "is of type string"},
		{"an empty schema", property("~"), "is no schema"},
		{"a raw mark that is no mark", property("{ x-qits-raw: yes please }"), "x-qits-raw that is not true"},
		{"an unknown reference", property(`{ $ref: "#/components/schemas/B" }`), "no schema of the document"},
		{"a reference elsewhere", property(`{ $ref: "b.yml#/B" }`), "no schema of the document"},
		{"a reference that says another type", property(`{ $ref: "#/components/schemas/A", type: string }`), "says type string"},
		{"a circle", schema(`{ $ref: "#/components/schemas/A" }`), "made of itself"},
		{"a list of itself", schema(`{ type: array, items: { $ref: "#/components/schemas/A" } }`), "made of itself"},
		{"allOf of itself", schema(`{ type: object, allOf: [{ $ref: "#/components/schemas/A" }], properties: {} }`), "in a circle"},
		{"allOf of a string", schema("{ allOf: [{ type: string }, { type: object, properties: {} }] }"), "no object"},
		{"allOf that disagrees", schema("{ allOf: [{ properties: { b: { type: string } } }, { properties: { b: { type: integer } } }] }"), "two different schemas"},
		{"required without a property", schema("{ type: object, required: [b], properties: { c: { type: string } } }"), "is no property"},
		{"required that is no list", schema("{ type: object, required: true, properties: {} }"), "required is no list"},
		{"two properties of one name", schema("{ type: object, properties: { a-b: { type: string }, a_b: { type: string } } }"), "are both AB in Go"},
		{"a property without a Go name", schema(`{ type: object, properties: { "1": { type: string } } }`), "has no Go name"},
		{"an operation without an id", "openapi: 3.1.0\npaths: { /a: { get: { tags: [x] } } }", "has no operationId"},
		{"an operation given twice", "openapi: 3.1.0\npaths: { /a: { get: { operationId: a, " + ok + " }, put: { operationId: a, " + ok + " } } }", "are both A in Go"},
		{"no answers", operation(b + "responses: {}"), "has no answers"},
		{"an answer without a status", operation(b + "responses: { default: {} }"), "no single status"},
		{"an answer that is no JSON", operation(b + `responses: { "200": { content: { text/event-stream: {} } } }`), "x-qits-raw with the reason"},
		{"an answer without a schema", operation(b + `responses: { "200": { content: { application/json: {} } } }`), "has no schema"},
		{"an answer that is not there", operation(b + `responses: { "200": { $ref: "#/components/responses/X" } }`), "not among the document's responses"},
		{"an empty answer that never has a body", operation(b + `responses: { "200": { x-qits-empty: sometimes } }`), "needs a body beside its x-qits-empty"},
		{"an empty answer without a reason", operation(b + `responses: { "200": { x-qits-empty: true, content: { application/json: { schema: { type: string } } } } }`), "needs a body beside its x-qits-empty"},
		{"a raw operation without a reason", operation(b + "x-qits-raw: true, " + ok), "needs a reason"},
		{"a path parameter nobody declares", operation(ok), "has no path parameter b"},
		{"a cookie", operation("parameters: [{ name: b, in: path, schema: { type: string } }, { name: c, in: cookie, schema: { type: string } }], " + ok), "is not read"},
		{"a parameter that is an object", operation("parameters: [{ name: b, in: path, schema: { type: object } }], " + ok), "neither a string"},
		{"callbacks", operation(b + "callbacks: {}, " + ok), "has callbacks"},
		{"a path no mux routes", "openapi: 3.1.0\npaths: { '/a/{b}.zip': { get: { operationId: a, " + ok + " } } }", "cannot route"},
		{"an operation of no subtree", "openapi: 3.1.0\npaths: { '/a/{b}.zip': { get: { operationId: a, x-qits-in-subtree: a protocol, " + ok + " } } }\nx-qits-subtrees: { /b/: { get: {} }, /a: { get: {} } }", "lies in no subtree"},
		{"an operation of a subtree without its method", "openapi: 3.1.0\npaths: { '/a/{b}.zip': { get: { operationId: a, x-qits-in-subtree: a protocol, " + ok + " } } }\nx-qits-subtrees: { /a/: { put: {} } }", "serves GET"},
		{"an operation of a subtree without a reason", "openapi: 3.1.0\npaths: { '/a/{b}.zip': { get: { operationId: a, x-qits-in-subtree: true, " + ok + " } } }\nx-qits-subtrees: { /a/: { get: {} } }", "needs a reason"},
		{"a path that is a reference", "openapi: 3.1.0\npaths: { /a: { $ref: b.yml } }", "has $ref"},
	} {
		if _, _, err := generate([]byte(c.doc), "apigen"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// The handler of a subtree serves its operations: they have no code, and need no route a mux takes.
func TestNothingIsGeneratedForAnOperationOfASubtree(t *testing.T) {
	code, g, err := generate([]byte("openapi: 3.1.0\npaths: { '/a/{b}.zip': { get: { operationId: getZip, tags: [Zips], x-qits-in-subtree: a protocol, responses: {} } }, /b: { get: { operationId: getB, responses: { '204': {} } } } }\nx-qits-subtrees: { /a/: { get: {} } }"), "apigen")
	if err != nil {
		t.Fatal(err)
	}
	if text := string(code); strings.Contains(text, "Zip") || !strings.Contains(text, "GetB") || !slices.Equal(g.patterns, []string{"GET /b"}) || !slices.Equal(g.registers, []string{"RegisterDefault"}) {
		t.Errorf("%v %v\n%s", g.patterns, g.registers, text)
	}
}

func TestMain(m *testing.M) {
	mod, err := os.ReadFile("../go.mod")
	if err != nil {
		panic(err)
	}
	line, _, _ := strings.Cut(string(mod), "\n")
	golib = strings.TrimPrefix(line, "module ")
	service = strings.ReplaceAll(serviceCode, "GOLIB", golib)
	os.Exit(m.Run())
}

// service is serviceCode with this module's path.
var service string

// The service that follows the document, and what it is made of.
const (
	serviceCode = `package main

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"example.test/service/internal/apigen"
	"GOLIB/apicall"
)

type service struct{}

func (service) GetThing(ctx context.Context, call apigen.GetThingCall) (apigen.GetThingAnswer, error) {
	state, err := apigen.ParseState(string(call.ID()))
	if err != nil {
		return apigen.GetThing404(apigen.Error{Error: err.Error()}), nil
	}
	switch state {
	case apigen.StateActive:
	}
	return apigen.GetThing200(apigen.Thing{ID: "", State: state, Count: 0, At: time.Time{}, Tags: nil, Maybe: nil, Node: nil, Body: nil}).With("ETag", "x"), nil
}

func (service) PutThing(ctx context.Context, call apigen.PutThingCall) (apigen.PutThingAnswer, error) {
	return apigen.PutThing204(), nil
}

func (service) ListThings(ctx context.Context, call apigen.ListThingsCall) (apigen.ListThingsAnswer, error) {
	return apigen.ListThings200([]apigen.Thing{}), nil
}

func (service) GetFile(w http.ResponseWriter, r *http.Request) {}

func routes() *http.ServeMux {
	mux := http.NewServeMux()
	failed := func(*http.Request, error) any { return json.RawMessage("{}") }
	apigen.RegisterBigThings(mux, service{}, apicall.Open, failed)
	apigen.RegisterFiles(mux, service{}, apicall.Open, failed)
	return mux
}
`
	serve = "\nfunc main() { _ = http.ListenAndServe(\":0\", routes()) }\n"
)

type both struct {
	generated *types.Package
	types.Importer
}

func (b both) Import(path string) (*types.Package, error) {
	if path == "example.test/service/internal/apigen" {
		return b.generated, nil
	}
	return b.Importer.Import(path)
}

// A service that differs from its document does not compile.
func TestTheCompilerHoldsTheServiceToTheDocument(t *testing.T) {
	std, err := load(".", "context", "encoding/json", "net/http", "time", runtimePath())
	if err != nil {
		t.Fatal(err)
	}
	stdlib := std.importer
	compile := func(doc, code string) error {
		t.Helper()
		generated, _, err := generate([]byte(doc), "apigen")
		if err != nil {
			t.Fatal(err)
		}
		check := func(path, code string) (*types.Package, error) {
			f, err := parser.ParseFile(std.fset, path+".go", code, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, pkg, err := std.typecheck(path, []*ast.File{f})
			return pkg, err
		}
		std.importer = stdlib
		pkg, err := check("example.test/service/internal/apigen", string(generated))
		if err != nil {
			t.Fatalf("the generated code does not compile: %v\n%s", err, generated)
		}
		std.importer = both{pkg, stdlib}
		_, err = check("example.test/service", code)
		return err
	}
	if err := compile(things, service+serve); err != nil {
		t.Fatalf("the service that follows the document does not compile: %v", err)
	}

	const answered = `apigen.Thing{ID: "", State: state, Count: 0, At: time.Time{}, Tags: nil, Maybe: nil, Node: nil, Body: nil}`
	replace := func(old, new string) string {
		if !strings.Contains(service, old) {
			t.Fatalf("the service has no %s", old)
		}
		return strings.Replace(service, old, new, 1) + serve
	}
	for _, c := range []struct{ name, code, want string }{
		{"an undocumented enum value", replace(answered, "apigen.Thing{State: apigen.StateGone}"), "undefined: apigen.StateGone"},
		{"a string literal as an enum", replace(answered, `apigen.Thing{State: "FOO"}`), "cannot use \"FOO\""},
		{"a documented literal as an enum", replace(answered, `apigen.Thing{State: "ACTIVE"}`), "cannot use \"ACTIVE\""},
		{"a converted string", replace(answered, "apigen.Thing{State: apigen.State(call.ID())}"), "cannot convert"},
		{"an enum built by hand", replace(answered, `apigen.Thing{State: apigen.State{"FOO"}}`), "implicit assignment to unexported field"},
		{"another enum converted", replace(answered, "apigen.Thing{State: apigen.State(apigen.ModeFast)}"), "cannot convert"},
		{"a struct converted", replace(answered, `apigen.Thing{State: apigen.State(struct{ isState string }{"FOO"})}`), "cannot convert"},
		{"a hand-written answer", replace(answered, `struct{ ID string }{"x"}`), "cannot use struct"},
		{"another schema as the answer", replace(answered, "apigen.Error{}"), "cannot use apigen.Error"},
		{"an undocumented status", replace("apigen.PutThing204()", "apigen.PutThing200()"), "undefined: apigen.PutThing200"},
		{"the answer of another operation", replace("apigen.PutThing204()", "apigen.GetThing404(apigen.Error{})"), "cannot use apigen.GetThing404"},
		{"that answer converted", replace("apigen.PutThing204()", "apigen.PutThingAnswer(apigen.GetThing404(apigen.Error{}))"), "cannot convert"},
		{"an answer built by hand", replace("apigen.PutThing204()", "apigen.PutThingAnswer{apicall.JSON(418, 1)}"), "implicit assignment to unexported field"},
		{"a field the document lacks", replace(answered, "apigen.Thing{State: state, Color: 1}"), "unknown field Color"},
		{"a missing operation", replace("func (service) ListThings(", "func (service) ListAll("), "missing method ListThings"},
		{"a parameter the document lacks", replace("call.ID()", "call.Color()"), "call.Color undefined"},
	} {
		if err := compile(things, c.code); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}

	// The document moves on, and the service does not.
	without := func(old, new string) string {
		if !strings.Contains(things, old) {
			t.Fatalf("the document has no %s", old)
		}
		return strings.Replace(things, old, new, 1)
	}
	for _, c := range []struct{ name, doc, want string }{
		{"a removed field", without("          state: { $ref: \"#/components/schemas/State\" }\n", "          status: { $ref: \"#/components/schemas/State\" }\n"), "is no property"},
		{"a removed field, not required", strings.Replace(without("          state: { $ref: \"#/components/schemas/State\" }\n", ""), "required: [state, count", "required: [count", 1), "unknown field State"},
		{"a removed value", without("[ACTIVE, TIMED_OUT]", "[TIMED_OUT]"), "undefined: apigen.StateActive"},
		{"a removed status", without("        \"404\": { $ref: \"#/components/responses/Missing\" }\n", ""), "undefined: apigen.GetThing404"},
		{"a renamed operation", without("operationId: putThing", "operationId: replaceThing"), "undefined: apigen.PutThingCall"},
		{"a renamed parameter", strings.ReplaceAll(strings.ReplaceAll(things, "{id}", "{thing}"), "name: id,", "name: thing,"), "call.ID undefined"},
	} {
		var err error
		if _, _, err = generate([]byte(c.doc), "apigen"); err == nil {
			err = compile(c.doc, service+serve)
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}
