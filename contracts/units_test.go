package contracts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

// Tests of the small parts the contract tooling is built from.

func pj(t *testing.T, s string) any {
	t.Helper()
	v, err := parseJSON([]byte(s))
	if err != nil {
		t.Fatalf("%s: %v", s, err)
	}
	return v
}

func marshal(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestParseJSONRefusesWhatIsNotOneValue(t *testing.T) {
	for _, s := range []string{``, `]`, `{"a":1]`, `[1}`, `{1:2}`, `{"a":}`, `{"a":1`, `[,]`, `[1`, `{} {}`} {
		if v, err := parseJSON([]byte(s)); err == nil {
			t.Errorf("%q read as %v", s, v)
		}
	}
}

func TestPrintJSONPrintsAsJavaScriptDoes(t *testing.T) {
	v := pj(t, `{"b":{},"a":[],"n":null,"x":1.50,"t":true,"f":false,"s":"<&>","l":[1,{"k":"v"}]}`)
	want := `{
  "b": {},
  "a": [],
  "n": null,
  "x": 1.50,
  "t": true,
  "f": false,
  "s": "<&>",
  "l": [
    1,
    {
      "k": "v"
    }
  ]
}
`
	if got := printJSON(v); got != want {
		t.Fatalf("printed:\n%s\nwant:\n%s", got, want)
	}
}

func TestObjectDelKeepsTheOrder(t *testing.T) {
	o := pj(t, `{"a":1,"b":2,"c":3}`).(*object)
	o.del("missing")
	o.del("b")
	if !reflect.DeepEqual(o.keys, []string{"a", "c"}) || len(o.vals) != 2 {
		t.Fatalf("keys = %v, vals = %v", o.keys, o.vals)
	}
}

func TestEqualJSON(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{`{"a":1,"b":[1,2]}`, `{"b":[1,2.0],"a":1.0}`, true},
		{`{"a":1}`, `{"b":1}`, false},
		{`{"a":1}`, `{"a":1,"b":2}`, false},
		{`{"a":1}`, `[1]`, false},
		{`[1,2]`, `[1]`, false},
		{`[1,2]`, `[1,3]`, false},
		{`[1]`, `{"a":1}`, false},
		{`1`, `"1"`, false},
		{`1e400`, `2e400`, false},
		{`10`, `1e1`, true},
		{`"x"`, `"x"`, true},
		{`true`, `false`, false},
	} {
		if got := equalJSON(pj(t, c.a), pj(t, c.b)); got != c.want {
			t.Errorf("equalJSON(%s, %s) = %v", c.a, c.b, got)
		}
	}
}

func TestToPlain(t *testing.T) {
	got := toPlain(pj(t, `{"a":[{"b":1},"c"]}`))
	want := map[string]any{"a": []any{map[string]any{"b": json.Number("1")}, "c"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("toPlain = %#v", got)
	}
}

const (
	uuidA = "9f0c1a2b-3c4d-4e5f-8a6b-7c8d9e0f1a2b"
	uuidB = "11111111-2222-4333-8444-555555555555"
	uuidC = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
)

func TestTheFreezerKeepsTheNumbersTheIndexFroze(t *testing.T) {
	f := newFreezer()
	f.seed(map[string]string{"a": uuidA, "b": strings.ToUpper(uuidB), "c": "no id", "d": uuidA + "," + uuidC},
		map[string]string{"a": frozenID(5), "b": frozenID(7), "c": frozenID(1), "d": frozenID(5)})
	if got := f.text(uuidA); got != frozenID(5) {
		t.Errorf("a = %s", got)
	}
	if got := f.text(uuidB); got != frozenID(7) {
		t.Errorf("b = %s", got)
	}
	// d holds more than a UUID: no pin, so uuidC is new.
	if got := f.text(uuidC); got != frozenID(8) {
		t.Errorf("c = %s, want the next number after the highest seen", got)
	}
}

func TestTheFreezerGivesATakenNumberToNoOtherID(t *testing.T) {
	f := newFreezer()
	f.seed(map[string]string{"a": uuidA, "b": uuidB}, map[string]string{"a": frozenID(1), "b": frozenID(1)})
	if a, b := f.text(uuidA), f.text(uuidB); a != frozenID(1) || b != frozenID(2) {
		t.Fatalf("a = %s, b = %s", a, b)
	}
}

func TestFrozenNumberReadsOnlyAFrozenID(t *testing.T) {
	for committed, want := range map[string]int{
		frozenID(3):                            3,
		frozenID(3) + " " + frozenID(10):       0,
		uuidA:                                  0,
		"00000000-0000-4000-8000-000000000000": 0,
		"00000000-0000-4000-8000-ffffffffffff": 0xffffffffffff,
		"":                                     0,
	} {
		if got := frozenNumber(committed); got != want {
			t.Errorf("frozenNumber(%q) = %v, want %v", committed, got, want)
		}
	}
}

func TestTheFreezerFreezesLowerCaseShasOnly(t *testing.T) {
	f := newFreezer()
	sha, upper, long := strings.Repeat("ab", 20), strings.Repeat("AB", 20), strings.Repeat("a", 41)
	if got := f.text(sha + " " + sha); got != frozenSHA(1)+" "+frozenSHA(1) {
		t.Errorf("sha = %s", got)
	}
	if got := f.text(upper); got != upper {
		t.Errorf("an upper-case run was frozen: %s", got)
	}
	if got := f.text(long); got != long {
		t.Errorf("a 41-digit run was frozen: %s", got)
	}
	v, err := f.value(pj(t, `{"at":"2026-12-04T10:11:12.5+01:00","n":3,"l":[true,null]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := printJSON(v); got != "{\n  \"at\": \""+FrozenInstant+"\",\n  \"n\": 3,\n  \"l\": [\n    true,\n    null\n  ]\n}\n" {
		t.Errorf("frozen value:\n%s", got)
	}
}

func TestTriggersAndFileNames(t *testing.T) {
	for got, want := range map[Trigger]Trigger{
		OnOperation("listThings"): {"operation", "operationId", "listThings"},
		OnEvent("StartupEvent"):   {"event", "event", "StartupEvent"},
		OnSchedule("nightly"):     {"schedule", "schedule", "nightly"},
		OnCall("auth.Validator"):  {"call", "call", "auth.Validator"},
	} {
		if got != want {
			t.Errorf("trigger = %+v, want %+v", got, want)
		}
	}
	p := ConsumerPact{Consumer: "qits-a-service", Provider: "qits-b-service"}
	if p.File() != "qits-a-service_qits-b-service.json" {
		t.Errorf("file = %s", p.File())
	}
	p.Via = &Via{Repository: "qits-b-service"}
	if p.File() != "qits-a-service_qits-b-service.json" {
		t.Errorf("a provider's own library: file = %s", p.File())
	}
	p.Via = &Via{Repository: "qits-x-golib"}
	if p.File() != "qits-a-service_qits-x-golib_qits-b-service.json" {
		t.Errorf("via a library: file = %s", p.File())
	}
}

func TestNormalisePact(t *testing.T) {
	for _, bad := range []string{`{`, `[]`} {
		if _, err := NormalisePact([]byte(bad)); err == nil {
			t.Errorf("%s normalised", bad)
		}
	}
	got, err := NormalisePact([]byte(`{"interactions":[
		{"description":"b","providerStates":[{"name":"s2"}]},
		{"description":"b","providerStates":[{"name":"s1"}]},
		7,
		{"description":"a","providerStates":[]}
	],"metadata":{"pactRust":{"ffi":"0.5"},"pactSpecification":{"version":"4.0"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	v := pj(t, got).(*object)
	var order []string
	for _, i := range v.vals["interactions"].([]any) {
		d, s := interactionKey(i)
		order = append(order, d+"/"+s)
	}
	if !reflect.DeepEqual(order, []string{"/", "a/", "b/s1", "b/s2"}) {
		t.Errorf("order = %v", order)
	}
	if m := v.vals["metadata"].(*object); !reflect.DeepEqual(m.keys, []string{"pactSpecification"}) {
		t.Errorf("metadata keeps %v", m.keys)
	}
}

func TestRefreshedViaVersionRewritesOnlyAVersionMove(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "p.json")
	committed := `{"qits-via": {"repository": "r", "version": "v1"}, "x": 1}`
	if refreshedViaVersion(file, committed) {
		t.Fatal("a missing file was refreshed")
	}
	write(t, file, committed)
	if refreshedViaVersion(file, committed) {
		t.Fatal("an equal file was refreshed")
	}
	if refreshedViaVersion(file, strings.Replace(committed, `"x": 1`, `"x": 2`, 1)) {
		t.Fatal("a contract change was taken for a version move")
	}
	t.Setenv(UpdateEnv, "true")
	if refreshedViaVersion(file, strings.Replace(committed, "v1", "v2", 1)) {
		t.Fatal("refreshed while updating, where the update rewrites the file itself")
	}
	t.Setenv(UpdateEnv, "")
	moved := strings.Replace(committed, "v1", "v2", 1)
	if !refreshedViaVersion(file, moved) {
		t.Fatal("a version move was not refreshed")
	}
	if raw, _ := os.ReadFile(file); string(raw) != moved {
		t.Fatalf("file = %s", raw)
	}
}

func TestCheckFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a", "b.json")
	if got := checkFile(file, "x\n"); !strings.Contains(got, "is not committed yet: run once with QITS_GOLDEN_UPDATE=true") {
		t.Errorf("missing: %q", got)
	}
	if got := checkFile(dir, "x\n"); !strings.Contains(got, "is a directory") {
		t.Errorf("unreadable: %q", got)
	}
	t.Setenv(UpdateEnv, "TRUE")
	if got := checkFile(file, "1\n2\n3\n4\n5\n"); got != "" {
		t.Fatalf("update: %q", got)
	}
	if got := checkFile(filepath.Join(file, "below-a-file"), "x"); got == "" {
		t.Error("an update below a file passed")
	}
	if got := checkFile(filepath.Join(dir, "a"), "x"); got == "" {
		t.Error("an update over a directory passed")
	}
	t.Setenv(UpdateEnv, "")
	if got := checkFile(file, "1\n2\n3\n4\n5\n"); got != "" {
		t.Fatalf("current: %q", got)
	}
	got := checkFile(file, "1\n2\n3\n4\nfive\n")
	if !strings.Contains(got, "b.json is stale") || !strings.Contains(got, "  2\n  3\n  4\n- 5\n- \n+ five\n+ \n") {
		t.Errorf("stale:\n%s", got)
	}
}

func TestReadDeclarationRefusesBrokenFiles(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"no module line":                   {"go.mod": "go 1.27\n"},
		"no YAML":                          {"go.mod": "module x/qits-a-service\n", ReleaseConfig: "contracts: [\n"},
		"a provider not a repository name": {"go.mod": "module x/qits-a-service\n", ReleaseConfig: "contracts:\n  provider: Qits_A\n"},
		"release.yml a directory":          {"go.mod": "module x/qits-a-service\n", ReleaseConfig + "/x": ""},
	} {
		root := t.TempDir()
		for f, c := range files {
			write(t, filepath.Join(root, f), c)
		}
		if d, err := ReadDeclaration(root); err == nil {
			t.Errorf("%s: read %+v", name, d)
		}
	}
	if _, err := ReadDeclaration(t.TempDir()); err == nil || !strings.Contains(err.Error(), "reading the root go.mod") {
		t.Errorf("no go.mod: %v", err)
	}
	root := t.TempDir()
	write(t, filepath.Join(root, "go.mod"), "module \"x/qits-a-service\"\n")
	if d, err := ReadDeclaration(root); err != nil || d.Repository != "qits-a-service" || d.Pacts != nil {
		t.Errorf("a quoted module: %+v %v", d, err)
	}
}

func TestFindAndReadPactsRefuseBrokenInput(t *testing.T) {
	if _, err := FindPacts("", nil, ""); err == nil {
		t.Error("no provider found pacts")
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "a_b.json")
	write(t, file, `{"consumer":{"name":"a"},"interactions":[1]}`)
	if _, err := FindPacts("b", []string{file}, ""); err == nil || !strings.Contains(err.Error(), "listing pacts in") {
		t.Errorf("a file as a pact dir: %v", err)
	}
	if _, err := FindPacts("b", nil, file); err == nil {
		t.Error("a file as the deployed dir passed")
	}
	if _, err := ReadPact(file); err == nil || !strings.Contains(err.Error(), "is not an object") {
		t.Errorf("a number as an interaction: %v", err)
	}
	write(t, file, `{`)
	if _, err := ReadPact(file); err == nil || !strings.Contains(err.Error(), "is not JSON") {
		t.Errorf("no JSON: %v", err)
	}
	if _, err := ReadPact(filepath.Join(dir, "missing.json")); err == nil || !strings.Contains(err.Error(), "reading the pact") {
		t.Errorf("missing: %v", err)
	}
}

func TestWriteReportRefusesWhatItCannotWrite(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ReportFile("p")), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteReport(dir, "p", nil); err == nil || !strings.Contains(err.Error(), "reading the report") {
		t.Errorf("a directory in the report's place: %v", err)
	}
	broken := []Execution{{Consumer: Name{"c"}, Interactions: []Verified{{Interaction: json.RawMessage(`{`)}}}}
	if _, err := WriteReport(dir, "q", broken); err == nil || !strings.Contains(err.Error(), "encoding the report") {
		t.Errorf("a broken interaction: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ReportFile("q"))); err == nil {
		t.Error("a report that could not be encoded was written")
	}
}

func TestRepositoryRootFallsBackToTheDirectory(t *testing.T) {
	dir := t.TempDir()
	if RepositoryRoot(dir) != dir {
		t.Fatalf("root = %s, want %s", RepositoryRoot(dir), dir)
	}
}

// --- golden masters --------------------------------------------------------------------------

func masters(index string, files map[string]string) fstest.MapFS {
	fsys := fstest.MapFS{"golden-masters/index.json": {Data: []byte(index)}}
	for name, content := range files {
		fsys["golden-masters/"+name] = &fstest.MapFile{Data: []byte(content)}
	}
	return fsys
}

const operationsIndex = `{"formatVersion":1,"provider":"qits-demo","states":[
 {"name":"plain","operations":[
  {"operationId":"queried","method":"GET","path":"/x?a=1&a=2","query":{"b":["3",4],"c":true},"body":null,"status":200,
   "frozen":{"ids":["$.id","$.name"],"strings":["$.name"],"instants":["$.at"],"keys":["$.byId"]}},
  {"operationId":"badQuery","method":"GET","path":"/x?a=%zz","status":200},
  {"operationId":"binary","method":"PUT","path":"/x","bodyBase64":"aGk=","contentType":"application/x-thing","status":204},
  {"operationId":"badBinary","method":"PUT","path":"/x","bodyBase64":"!!","status":204},
  {"operationId":"noFile","method":"GET","path":"/x","status":200,"file":"plain/missing.json"},
  {"operationId":"notJSON","method":"GET","path":"/x","status":200,"file":"plain/notJSON.json"}
 ]}
]}`

func TestToOperationReadsWhatTheIndexRecords(t *testing.T) {
	g, err := ReadGoldenMasters(masters(operationsIndex, map[string]string{"plain/notJSON.json": "{"}), "qits-demo-service")
	if err != nil {
		t.Fatal(err)
	}
	op, err := g.Operation("plain", "queried")
	if err != nil {
		t.Fatal(err)
	}
	if op.Path != "/x" || op.Body != nil || op.Params == nil ||
		!reflect.DeepEqual(op.Query, map[string][]string{"a": {"1", "2"}, "b": {"3", "4"}, "c": {"true"}}) {
		t.Errorf("operation = %+v", op)
	}
	if !op.ids["$.id"] || op.ids["$.name"] || !op.instants["$.at"] || !op.keys["$.byId"] {
		t.Errorf("frozen: ids %v instants %v keys %v", op.ids, op.instants, op.keys)
	}
	op, err = g.Operation("plain", "binary")
	if err != nil || string(op.BinaryBody) != "hi" || op.ContentType != "application/x-thing" {
		t.Errorf("binary: %+v %v", op, err)
	}
	for _, id := range []string{"badQuery", "badBinary"} {
		if _, err := g.Operation("plain", id); err == nil {
			t.Errorf("%s: read", id)
		}
	}
	for id, want := range map[string]string{
		"noFile":  "golden master plain/missing.json cannot be read",
		"notJSON": "golden master plain/notJSON.json is not JSON",
		"missing": "records the state without the operation",
	} {
		if _, err := g.Answer("plain", id); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", id, err)
		}
	}
	if _, err := ReadGoldenMasters(masters("{", nil), "qits-demo-service"); err == nil || !strings.Contains(err.Error(), "is not an index") {
		t.Errorf("no JSON: %v", err)
	}
}

func TestOperationTemplates(t *testing.T) {
	op := Operation{State: "s", OperationID: "o", Params: map[string]string{"id": "7"},
		ResponseHeaders: map[string]string{"ETag": `"1"`}}
	if op.Example("/t/{id}") != "/t/7" || op.Expression("/t/{id}") != "/t/${id}" {
		t.Errorf("example %s, expression %s", op.Example("/t/{id}"), op.Expression("/t/{id}"))
	}
	for name, f := range map[string]func(string) string{"Example": op.Example, "Expression": op.Expression} {
		func() {
			defer func() {
				if r := recover(); r == nil || !strings.Contains(r.(error).Error(), "names {other}, which the state's params do not hold") {
					t.Errorf("%s: recovered %v", name, r)
				}
			}()
			f("/t/{other}")
		}()
	}
	if v, ok := op.ResponseHeader("etag"); !ok || v != `"1"` {
		t.Errorf("etag = %q %v", v, ok)
	}
	if _, ok := op.ResponseHeader("Location"); ok {
		t.Error("an unrecorded header was found")
	}
	if or("", "b") != "b" || or("a", "b") != "a" {
		t.Error("or")
	}
}

func TestRequestValue(t *testing.T) {
	op := Operation{State: "s", OperationID: "o", Params: map[string]string{"id": "7"}}
	got := marshal(t, requestValue(op, pj(t, `{"{id}":["{id}","plain",3,null]}`)))
	if !strings.Contains(got, `"7":[{`) || !strings.Contains(got, `"expression":"${id}"`) || !strings.Contains(got, `"plain",3,null]`) {
		t.Fatalf("request value = %s", got)
	}
	if got := marshal(t, valueMatcher(op, "plain")); got != `"plain"` && !strings.Contains(got, `"plain"`) {
		t.Fatalf("value matcher = %s", got)
	}
}

func TestAnswerContentTypeFollowsTheRecording(t *testing.T) {
	for recorded, regex := range map[string]string{
		"":                                "application/json.*",
		"application/json; charset=utf-8": "application/json.*",
		"application/problem+json; charset=utf-8": `application/problem\+json.*`,
	} {
		op := Operation{ResponseHeaders: map[string]string{"Content-Type": recorded}}
		var m struct{ Regex string }
		if err := json.Unmarshal([]byte(marshal(t, answerContentType(op))), &m); err != nil || m.Regex != regex {
			t.Errorf("%q: regex %q %v", recorded, m.Regex, err)
		}
	}
}

func TestSteps(t *testing.T) {
	for p, want := range map[string]string{
		"$":            "",
		"$.a.b":        "a b",
		"$[*].a":       "[] a",
		"a[][].b":      "a [] [] b",
		"$.keys[*].id": "keys [] id",
	} {
		walk, err := steps(p)
		if err != nil || strings.Join(walk, " ") != want {
			t.Errorf("steps(%s) = %v %v", p, walk, err)
		}
	}
	for _, p := range []string{"a..b", "a[x]", "a]"} {
		if walk, err := steps(p); err == nil {
			t.Errorf("steps(%s) = %v", p, walk)
		}
	}
	if got := internal([]string{"a", "[]", "b"}); got != "$.a[*].b" {
		t.Errorf("internal = %s", got)
	}
}

func TestExactIsConsumed(t *testing.T) {
	for _, c := range []struct {
		exact    string
		consumes []string
		want     string
	}{
		{"a.b", []string{"$"}, ""},
		{"a.b", []string{"x", "a"}, ""},
		{"a..b", []string{"a"}, "is not a path"},
		{"a.b", []string{"a..b"}, "is not a path"},
		{"a.b", []string{"a[]"}, "is not consumed"},
		{"a.*", []string{"a"}, "crosses a keyed object"},
	} {
		err := exactIsConsumed(c.exact, c.consumes, nil)
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("exactIsConsumed(%s, %v) = %v", c.exact, c.consumes, err)
		}
	}
}

func TestHolds(t *testing.T) {
	body := pj(t, `{"l":[],"m":[{"a":1},{"b":2}],"s":"x"}`)
	for p, want := range map[string]bool{
		"l[].x": true, "m[].b": true, "m[].c": false, "s[]": false, "s.x": false, "missing": false,
	} {
		walk, _ := steps(p)
		if holds(body, walk) != want {
			t.Errorf("holds(%s) = %v", p, !want)
		}
	}
}

func TestConsumedKeepsOnlyTheConsumedPaths(t *testing.T) {
	op := Operation{State: "s", OperationID: "o", Params: map[string]string{}}
	body := pj(t, `{"l":[{"b":1,"c":2},"str",[1],null],"o":{"x":1,"y":2},"z":3}`)
	got, err := consumed(op, body, []string{"l[].b", "o.x"})
	if err != nil {
		t.Fatal(err)
	}
	if s := marshal(t, toPlain(got)); s != `{"l":[{"b":1},"str",[1],null],"o":{"x":1}}` {
		t.Fatalf("consumed = %s", s)
	}
	if _, err := consumed(op, body, []string{"a..b"}); err == nil {
		t.Error("a broken path was consumed")
	}
}

func answerOp(ids, instants, keys []string) Operation {
	op := Operation{State: "s", OperationID: "o", Params: map[string]string{},
		ids: map[string]bool{}, instants: map[string]bool{}, keys: map[string]bool{}}
	for _, p := range ids {
		op.ids[p] = true
	}
	for _, p := range instants {
		op.instants[p] = true
	}
	for _, p := range keys {
		op.keys[p] = true
	}
	return op
}

func TestResponseBodyRefusesWhatItCannotMatch(t *testing.T) {
	body := pj(t, `{"id":"`+uuidA+`","n":7,"byId":{"`+uuidA+`":1},"l":[1],"o":{"k":"v"}}`)
	for _, c := range []struct {
		op       Operation
		consumes []string
		exact    []string
		want     string
	}{
		{answerOp(nil, nil, nil), []string{"$"}, []string{"a..b"}, "is not a path"},
		{answerOp(nil, nil, nil), []string{"$"}, []string{"missing"}, "which the answer does not hold as a leaf"},
		{answerOp(nil, nil, []string{"$.byId"}), []string{"byId"}, nil, "an object keyed by a frozen value"},
		{answerOp([]string{"$.id"}, nil, nil), []string{"id"}, []string{"id"}, "a frozen value that differs between runs"},
		{answerOp([]string{"$.n"}, nil, nil), []string{"n"}, nil, "frozen names $.n, which holds no string"},
		{answerOp(nil, []string{"$.l[*]"}, nil), []string{"l"}, nil, "frozen names $.l[*], which holds no string"},
		{answerOp(nil, nil, nil), []string{"missing"}, nil, "which the recorded body does not hold"},
	} {
		if _, err := responseBody(c.op, body, c.consumes, c.exact, nil, nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v / %v: %v, want %q", c.consumes, c.exact, err, c.want)
		}
	}
}

func TestResponseBodyMatchers(t *testing.T) {
	body := pj(t, `{"price":1.5,"big":1e3,"count":2,"ok":true,"at":"2026-01-01T00:00:00Z","none":null,"o":{"k":"v"},"e":[]}`)
	got, err := responseBody(answerOp(nil, []string{"$.at"}, nil), body, []string{"$"}, []string{"o.k"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := marshal(t, got)
	for _, want := range []string{
		`"price":{"specification":"2.0.0","pact:matcher:type":"type","value":1.5}`,
		`"big":{"specification":"2.0.0","pact:matcher:type":"type","value":1000}`,
		`"count":{"pact:matcher:type":"number","value":2}`,
		`"ok":{"specification":"2.0.0","pact:matcher:type":"type","value":true}`,
		`"none":null`, `"o":{"k":"v"}`, `"e":[]`, `"regex":"` + strings.ReplaceAll(isoInstant, `\`, `\\`) + `"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("no %s in %s", want, s)
		}
	}
}

func TestMergeTwo(t *testing.T) {
	for list, want := range map[string]string{
		`[null,1]`:            "null in some elements",
		`[1,null]`:            "null in some elements",
		`[[1],[1,2]]`:         "arrays of different lengths",
		`[[1],2]`:             "arrays of different lengths",
		`[{"a":1},2]`:         "an object beside a json.Number",
		`[{"a":1},{"a":"x"}]`: "a json.Number beside a string",
		`[{"a":1},{"b":1}]`:   "elements carry different keys",
	} {
		if _, err := merge(pj(t, list).([]any)); err == nil || err.Error() != want {
			t.Errorf("merge(%s) = %v, want %s", list, err, want)
		}
	}
	got, err := merge(pj(t, `[[1,2],[3,4]]`).([]any))
	if err != nil || marshal(t, toPlain(got)) != `[1,2]` {
		t.Errorf("merge of equal-length arrays = %v %v", got, err)
	}
}

func TestALeafOfAnotherTypeIsRefused(t *testing.T) {
	c := &answerContext{op: answerOp(nil, nil, nil)}
	if _, err := c.leaf(42, "$.n"); err == nil || !strings.Contains(err.Error(), "$.n is a int leaf, which the Go kit cannot express") {
		t.Fatalf("err = %v", err)
	}
}
