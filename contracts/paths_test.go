package contracts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/pact-foundation/pact-go/v2/provider"
)

// The paths through the tooling that pass, beyond the ones the other tests take.

func TestVerifyFetchesThePublishedPacts(t *testing.T) {
	root := fakeRepo(t, map[string]string{ReleaseConfig: strings.Replace(declaredRelease, "qits-demo-java-service", "qits-x-service", 1)})
	t.Setenv(DeployedPactsDirEnv, "")
	t.Setenv("PACT_DO_NOT_TRACK", "")
	t.Setenv("FAKE_PACT", pactB)
	// qits artifacts fetch deployed-pacts --provider <provider> --out <dir>
	fakeCLI(t, `[ "$1 $2 $3 $4 $5 $6" = "artifacts fetch deployed-pacts --provider qits-x-service --out" ] || exit 9
mkdir -p "$7/qits-b-service/1" && printf '%s' "$FAKE_PACT" > "$7/qits-b-service/1/qits-b-service_qits-x-service.json"
echo fetched one pact
`)
	var filters []string
	executions := VerifyWith(t, Options{}, func(t *testing.T, r provider.VerifyRequest) error {
		if os.Getenv("PACT_DO_NOT_TRACK") != "true" {
			t.Error("pact_ffi may report usage")
		}
		if r.Provider != "qits-x-service" {
			t.Errorf("provider = %s", r.Provider)
		}
		filters = append(filters, r.FilterDescription)
		return nil
	})
	if len(executions) != 1 || executions[0].Consumer.Name != "qits-b-service" || fmt.Sprint(filters) != "[^a thing changed$]" {
		t.Fatalf("executions = %+v, filters = %v", executions, filters)
	}
	if r := readReport(t, filepath.Join(root, ReportSubdir, "go-qits-x-service.json")); len(r.Execution) != 1 {
		t.Fatalf("report = %+v", r)
	}
}

func TestEqualParams(t *testing.T) {
	if !equalParams(map[string]string{"a": "1"}, map[string]string{"a": "1"}) ||
		equalParams(map[string]string{"a": "1"}, map[string]string{"a": "2"}) ||
		equalParams(map[string]string{"a": "1"}, map[string]string{}) {
		t.Fatal("equalParams")
	}
}

const replayIndex = `{"formatVersion":1,"provider":"qits-demo","states":[{"name":"a thing exists","slug":"a-thing-exists",
 "params":{"thingId":"00000000-0000-4000-8000-000000000001"},"operations":[
  {"operationId":"searchThings","method":"GET","path":"/demo/api/things","query":{"tag":["a","{thingId}"]},"status":200,
   "file":"a-thing-exists/searchThings.json","frozen":{"listFilteredTo":"$.page.things"}},
  {"operationId":"createThing","method":"POST","path":"/demo/api/things","body":{"id":"{thingId}","tags":["x","{thingId}"],"n":1},
   "status":201,"file":null},
  {"operationId":"sendForm","method":"POST","path":"/demo/api/forms","body":"name={thingId}","status":204,"file":null}
 ]}]}`

const replayAnswer = "{\n  \"page\": {\n    \"things\": [\n      {\n        \"id\": \"00000000-0000-4000-8000-000000000001\"\n      }\n    ]\n  }\n}\n"

// The replay sends the recorded query values, a JSON body and a text body,
// each {param} the state's value, and keeps only the state's entries of a
// filtered list. Updating removes a golden master no interaction names.
func TestGoldenMastersReplayQueriesAndBodies(t *testing.T) {
	root := fakeRepo(t, map[string]string{
		ReleaseConfig:                            declaredRelease,
		"golden-masters/index.json":              replayIndex,
		"golden-masters/a-thing-exists/old.json": "{}\n",
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.Method + " " + r.URL.Path {
		case "GET /demo/api/things":
			if fmt.Sprint(r.URL.Query()["tag"]) != "[a "+uuidA+"]" {
				w.WriteHeader(400)
				return
			}
			fmt.Fprintf(w, `{"page":{"things":[{"id":"%s"},{"id":"%s"}]}}`, uuidA, uuidB)
		case "POST /demo/api/things":
			var got any
			_ = json.Unmarshal(body, &got)
			if r.Header.Get("Content-Type") != "application/json" || fmt.Sprint(got) != "map[id:"+uuidA+" n:1 tags:[x "+uuidA+"]]" {
				w.WriteHeader(400)
				return
			}
			w.WriteHeader(201)
		case "POST /demo/api/forms":
			if r.Header.Get("Content-Type") != "text/plain" || string(body) != "name="+uuidA {
				w.WriteHeader(400)
				return
			}
			w.WriteHeader(204)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	opts := GoldenOptions{BaseURL: srv.URL + "/", Setup: func(*testing.T, string) map[string]any { return map[string]any{"thingId": uuidA} }}

	t.Setenv(UpdateEnv, "true")
	CheckGoldenMasters(t, opts)
	dir := filepath.Join(root, "golden-masters", "a-thing-exists")
	if _, err := os.Stat(filepath.Join(dir, "old.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the stale golden master was kept: %v", err)
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, "searchThings.json")); string(raw) != replayAnswer {
		t.Errorf("searchThings.json:\n%s", raw)
	}
	t.Setenv(UpdateEnv, "")
	CheckGoldenMasters(t, opts)
}

func TestOpenAPIReadsARouteWithAHost(t *testing.T) {
	fakeRepo(t, map[string]string{OpenAPIFile: "paths:\n  /x/{id}:\n    get:\n      operationId: getX\n      x-qits-open: a greeting\n"})
	CheckOpenAPI(t, OpenAPIOptions{Register: func(m Mux) {
		m.Handle("GET example.com/x/{id}", http.NotFoundHandler())
	}})
}

// --- the kits' calls check what the library did ------------------------------------------

func rowByVariant(t *testing.T, p ConsumerPact, description string) Row {
	t.Helper()
	for _, r := range p.Rows {
		if r.Description() == description {
			return r
		}
	}
	t.Fatalf("no row %q", description)
	return Row{}
}

func TestEventsKitRowsCheckWhatTheLibraryAnswered(t *testing.T) {
	fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease})
	ctx := context.Background()
	calls := withListeners(CatchUpListener{ConsumerID: "facts", Names: []string{"SCMRelease"}})
	calls.Publish = func(context.Context, *http.Client, string, string) error { return nil }
	calls.Newest = func(context.Context, *http.Client, string, []string) (bool, error) { return true, nil }
	after := func(n int, last bool, err error) {
		calls.After = func(context.Context, *http.Client, string, []string) (int, bool, error) { return n, last, err }
	}
	after(0, false, errors.New("the bus is down"))
	p := EventsPact(t, eventsMasters, calls)

	if err := rowByVariant(t, p, "eventstream.Bus.Publish: publishEvent (a new id)").Call(ctx, "http://x"); err != nil {
		t.Errorf("a delivered publish: %v", err)
	}
	err := rowByVariant(t, p, "eventstream.Bus.Publish: publishEvent (a reused id)").Call(ctx, "http://x")
	if err == nil || !strings.Contains(err.Error(), "the publish was delivered, and qits-events answers 400") {
		t.Errorf("a refused publish that the library took for delivered: %v", err)
	}
	err = rowByVariant(t, p, "eventstream.Bus.initialize(facts): listEvents (one name)").Call(ctx, "http://x")
	if err == nil || !strings.Contains(err.Error(), "an empty log has no newest event") {
		t.Errorf("a newest event in an empty log: %v", err)
	}
	catchUp := rowByVariant(t, p, "eventstream.Bus.CatchUp(facts): listEvents (one name)")
	if err := catchUp.Call(ctx, "http://x"); err == nil || err.Error() != "the bus is down" {
		t.Errorf("a failed catch-up: %v", err)
	}
	after(3, true, nil)
	p = EventsPact(t, eventsMasters, calls)
	catchUp = rowByVariant(t, p, "eventstream.Bus.CatchUp(facts): listEvents (one name)")
	if err := catchUp.Call(ctx, "http://x"); err == nil || !strings.Contains(err.Error(), "the catch-up read 3 events (last page: true), want 0") {
		t.Errorf("a catch-up of the wrong length: %v", err)
	}
}

// copyMasters copies a golden-masters FS, changing its index with edit.
func copyMasters(t *testing.T, from fs.FS, edit func(string) string) fstest.MapFS {
	t.Helper()
	out := fstest.MapFS{}
	err := fs.WalkDir(from, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := fs.ReadFile(from, path)
		if path == "golden-masters/index.json" {
			raw = []byte(edit(string(raw)))
		}
		out[path] = &fstest.MapFile{Data: raw}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestIdpKitNeedsABasicCredential(t *testing.T) {
	fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease})
	// Every state that holds the credential gets the bearer: the issueToken
	// state is not the first of them, and a row left with a Basic credential
	// would dial the base below.
	masters := copyMasters(t, idpMasters, func(s string) string {
		return strings.ReplaceAll(s, "Basic dGVzdC1icm9hZDp0ZXN0LWJyb2FkLXNlY3JldA==", "Bearer x")
	})
	row := rowByVariant(t, IdpPact(t, masters, fakeIdpCalls), "auth.ClientCredentials: issueToken")
	if err := row.Call(context.Background(), "http://x"); err == nil || !strings.Contains(err.Error(), `"Bearer x" is no HTTP Basic credential`) {
		t.Fatalf("err = %v", err)
	}
	if _, _, err := basicCredential("Basic " + base64.StdEncoding.EncodeToString([]byte("no-colon"))); err == nil ||
		!strings.Contains(err.Error(), "holds no client id and secret") {
		t.Fatalf("no colon: %v", err)
	}
}

func TestCatchUpRowsNeedARecordedPage(t *testing.T) {
	for name, c := range map[string]struct {
		edit  func(string) string
		files map[string]string
		want  string
	}{
		"no recording": {func(s string) string {
			return strings.Replace(s, `"operationId": "listEvents"`, `"operationId": "listEventsGone"`, -1)
		},
			nil, "records the state without the operation"},
		"no page": {func(s string) string { return s },
			map[string]string{"golden-masters/no-events/listEvents.json": "[]"}, "qits-events' no events/listEvents is no page"},
	} {
		masters := copyMasters(t, eventsMasters, c.edit)
		for path, content := range c.files {
			masters[path] = &fstest.MapFile{Data: []byte(content)}
		}
		g := MustReadGoldenMasters(t, masters, "qits-events-service")
		_, err := catchUpRows(g, withListeners(CatchUpListener{ConsumerID: "facts", Names: []string{"SCMRelease"}}))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestARowNeedsItsRecordedAnswer(t *testing.T) {
	g, err := ReadGoldenMasters(masters(operationsIndex, nil), "qits-demo-service")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.row(GoldenRow{State: "plain", OperationID: "noFile", Consumes: []string{"$"}}); err == nil ||
		!strings.Contains(err.Error(), "cannot be read") {
		t.Fatalf("err = %v", err)
	}
}

// --- what Guard reads of the code --------------------------------------------------------

func TestScanCallsNamesReceiversAndSkipsWhatNoBinaryLinks(t *testing.T) {
	get := "\n\nimport \"net/http\"\n\n"
	root := fakeRepo(t, map[string]string{
		"x/x.go": "package x" + get +
			"type Box[T any] struct{}\n\nfunc (b *Box[T]) Get() { _, _ = http.Get(\"a\") }\n\n" +
			"type Pair[K, V any] struct{}\n\nfunc (p Pair[K, V]) Get() { _, _ = http.Get(\"a\") }\n\n" +
			"type C struct{}\n\nfunc (c (C)) Do() { _, _ = http.Get(\"a\") }\n",
		"testkit/kit.go": "package testkit\n\nimport (\n\t\"net/http\"\n\t\"testing\"\n)\n\nfunc Kit(*testing.T) { _, _ = http.Get(\"a\") }\n",
		"nested/go.mod":  "module example.test/nested\n",
		"nested/n.go":    "package nested" + get + "func N() { _, _ = http.Get(\"a\") }\n",
		".hidden/h.go":   "package hidden" + get + "func H() { _, _ = http.Get(\"a\") }\n",
		"x/notes.txt":    "not Go",
	})
	sites, _, err := ScanCalls(root)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(sites) != "map[x.?.Do:http.Get x.Box.Get:http.Get x.Pair.Get:http.Get]" {
		t.Fatalf("sites = %v", sites)
	}
	if _, _, err := ScanCalls(filepath.Join(root, "missing")); err == nil {
		t.Fatal("a missing root scanned")
	}
}

func TestScanListenersReadsEveryWayToWriteOne(t *testing.T) {
	root := fakeRepo(t, map[string]string{
		"x/x.go": `package x

import es "example.test/qits-eventstream-golib"

const (
	first = iota
	second
	named string = "named"
)

var byName = map[string]es.Listener{"a": {ConsumerID: "in-a-map"}, "b": {ConsumerID: named}}

var positional = es.Listener{"positional"}
`,
		"x/kit.go": "package x\n\nimport (\n\t\"testing\"\n\tes \"example.test/qits-eventstream-golib\"\n)\n\nvar _ = es.Listener{ConsumerID: \"kit\"}\n\nfunc K(*testing.T) {}\n",
	})
	sites, err := ScanListeners(root)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range sites {
		got = append(got, s.ConsumerID+"|"+s.Problem)
	}
	want := "in-a-map|,named|,|it is written without field names; name ConsumerID"
	if strings.Join(got, ",") != want {
		t.Fatalf("listeners = %s\nwant %s", strings.Join(got, ","), want)
	}
	if _, err := ScanListeners(filepath.Join(root, "missing")); err == nil {
		t.Fatal("a missing root scanned")
	}
}
