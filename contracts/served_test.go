package contracts

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pact-foundation/pact-go/v2/provider"
)

// A Go provider that takes a Java one over route by route: it verifies and
// replays only the operations it serves, from the Java golden-masters module,
// frozen by the Java recorder's rules.

func randomUUID(t *testing.T) string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func TestTheFreezerNumbersTokensByFirstAppearance(t *testing.T) {
	// "000" would match inside a frozen token: one pass never scans one again.
	f := newFreezer("tokB", "tokA", "000", "tokA")
	f.seed(map[string]string{"qualifiedId": "contract-tokA-1"}, nil)
	if got := f.param("contract-tokA-1"); got != "contract-00000001-1" {
		t.Errorf("param = %s", got)
	}
	if got := f.text("tokB, tokA, 000"); got != "00000002, 00000001, 00000003" {
		t.Errorf("text = %s", got)
	}
	v, err := f.value(pj(t, `{"contract-tokA-1":{"slug":"contract-tokB"},"plain":"tokA"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := marshal(t, toPlain(v)), `{"contract-00000001-1":{"slug":"contract-00000002"},"plain":"00000001"}`; got != want {
		t.Errorf("value = %s, want %s", got, want)
	}
	// Two tokens at one place: the one handed over first.
	if got := newFreezer("ab", "abc").text("abcd"); got != "00000001cd" {
		t.Errorf("a tie = %s", got)
	}
	// The counter is 8 digits, whatever the token's length.
	if got := newFreezer(strings.Repeat("x", 20)).text(strings.Repeat("x", 20)); got != "00000001" {
		t.Errorf("a long token = %s", got)
	}
}

func TestTheFreezerFreezesInstantsInsideText(t *testing.T) {
	f := newFreezer()
	for in, want := range map[string]string{
		"2026-12-04T10:11:12.123Z":           FrozenInstant,
		"2026-12-04T10:11+01:00":             FrozenInstant,
		`{"at":"2026-12-04T10:11:12.5Z"}`:    `{"at":"` + FrozenInstant + `"}`,
		"from 2026-12-04T10:11Z to " + uuidA: "from " + FrozenInstant + " to " + frozenID(1),
		"2026-12-04 at noon":                 "2026-12-04 at noon",
	} {
		if got := f.text(in); got != want {
			t.Errorf("text(%q) = %q, want %q", in, got, want)
		}
	}
	// A param keeps its instants, as Java's freezeParam does.
	if got := f.param("since 2026-12-04T10:11Z"); got != "since 2026-12-04T10:11Z" {
		t.Errorf("param = %s", got)
	}
}

func TestTheFreezerRefusesAUUIDInAMemberName(t *testing.T) {
	_, err := newFreezer().value(pj(t, `{"a":[{"x-`+uuidA+`":1}]}`))
	if err == nil || err.Error() != "contracts: a UUID in a member name cannot be frozen: $.a[*] / x-"+uuidA {
		t.Fatalf("err = %v", err)
	}
	_, err = newFreezer("tok").value(pj(t, `{"tok":{"`+uuidA+`":1}}`))
	if err == nil || !strings.Contains(err.Error(), "$.* / "+uuidA) {
		t.Fatalf("below a frozen key: err = %v", err)
	}
	_, err = newFreezer().value(pj(t, `{"a b":{"`+uuidA+`":1}}`))
	if err == nil || !strings.Contains(err.Error(), "$['a b'] / "+uuidA) {
		t.Fatalf("below a key that is no plain name: err = %v", err)
	}
}

func TestTheFreezerPinsOnlyAParamThatIsAUUID(t *testing.T) {
	f := newFreezer()
	f.seed(map[string]string{"a": "repo/" + uuidA, "b": uuidB}, map[string]string{"a": "repo/" + frozenID(5), "b": frozenID(3)})
	if a, b := f.freezeIDs(uuidA), f.freezeIDs(uuidB); a != frozenID(4) || b != frozenID(3) {
		t.Fatalf("a = %s, b = %s: a holds more than its UUID, so it numbers above the pinned b", a, b)
	}
}

// fsMasters is a golden-masters module's tree: index.json and files.
func fsMasters(index string, files map[string]string) map[string]string {
	out := map[string]string{"golden-masters/index.json": index}
	for name, content := range files {
		out["golden-masters/"+name] = content
	}
	return out
}

func TestAnEmptyAnswerFreezesToNull(t *testing.T) {
	goldenCheck(t, oneOperation(`{"operationId":"a","method":"DELETE","path":"/a","status":204,"file":"s/a.json","frozen":{"listFilteredTo":"$.a"}}`),
		map[string]string{"s/a.json": "null\n"}, answer(204, " \n"))
}

func TestOnlyTheServedOperationsReplayAndNoFileOfTheOthersIsStale(t *testing.T) {
	index := `{"formatVersion":1,"provider":"qits-demo","states":[{"name":"s","slug":"s","params":{},"operations":[` +
		`{"operationId":"a","method":"GET","path":"/a","status":200,"file":"s/a.json"},` +
		`{"operationId":"b","method":"GET","path":"/b","status":200,"file":"s/b.json"}]}]}`
	root := fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease, "golden-masters/index.json": index,
		"golden-masters/s/a.json": "{\n  \"a\": 1\n}\n", "golden-masters/s/b.json": "{}\n"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/a" {
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		_, _ = w.Write([]byte(`{"a":1}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv(UpdateEnv, "true")
	CheckGoldenMasters(t, GoldenOptions{BaseURL: srv.URL, Setup: func(*testing.T, string) map[string]any { return nil }, Operations: []string{"a"}})
	if _, err := os.Stat(filepath.Join(root, "golden-masters/s/b.json")); err != nil {
		t.Fatalf("the file of an operation left out was removed: %v", err)
	}
}

// replayProvider is a slice of qits-projects as a Go provider serves it: the
// work routes, and 501 on the release requests it does not serve yet.
type replayProvider struct {
	projectID, ticketID, token string
	published                  []string
}

func (p *replayProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	qualified := "contract-" + p.token + "-1"
	work := "/projects/api/work/" + qualified
	auth := r.Header.Get("Authorization")
	if want := "Bearer demo"; r.URL.Path == work+"/comments" {
		want = "Bearer contract-ui-builder"
		if auth != want {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	} else if auth != want {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == "GET" && r.URL.Path == work && r.URL.Query().Get("projectId") == p.projectID:
		fmt.Fprintf(w, `{"id":%q,"qualifiedId":%q,"projectId":%q,"projectSlug":"contract-%s","title":"Rollback plan","createdAt":"2026-12-08T10:11:12.123Z"}`,
			p.ticketID, qualified, p.projectID, p.token)
	case r.Method == "GET" && r.URL.Path == work+"/audit":
		snapshot, _ := json.Marshal(fmt.Sprintf(`{"id":%q,"title":"Rollback plan","updatedAt":"2026-12-08T10:11:12.5Z"}`, p.ticketID))
		fmt.Fprintf(w, `{"entries":[{"at":"2026-12-08T10:11:12Z","snapshot":%s},{"at":"2026-12-08T09:00:00Z","snapshot":"another test's ticket"}]}`, snapshot)
	case r.Method == "POST" && r.URL.Path == "/projects/api/work/transition":
		var body struct {
			QualifiedIDs []string `json:"qualifiedIds"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.QualifiedIDs) != 1 || body.QualifiedIDs[0] != qualified {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		p.published = append(p.published, "WorkChanged")
		fmt.Fprintf(w, `{"results":{%q:{"status":"DONE"}}}`, qualified)
	case r.Method == "POST" && r.URL.Path == work+"/comments":
		p.published = append(p.published, "WorkChanged")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"id":%q,"workId":%q,"body":"Looks good","at":"2026-12-08T10:11:12Z"}`, randomUUID(nil), p.ticketID)
	case r.Method == "DELETE" && r.URL.Path == work:
		p.published = append(p.published, "WorkChanged", "WorkDeleted", "WorkChanged")
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}

var replayOperations = []string{"getWork", "getWorkAudit", "transitionWork", "addWorkComment", "deleteWork"}

// replayOptions replays testdata's qits-replay masters from masters against a
// provider started fresh for each state.
func replayOptions(masters fs.FS) GoldenOptions {
	var current *replayProvider
	return GoldenOptions{
		FS: masters,
		State: func(t *testing.T, state string) GoldenState {
			if state != "a ticket in detail" {
				t.Fatalf("no state %q", state)
			}
			token := "k" + strings.ToLower(rand.Text()[:8])
			current = &replayProvider{projectID: randomUUID(t), ticketID: strings.ToUpper(randomUUID(t)), token: token,
				published: []string{"ProjectCreated"}}
			srv := httptest.NewServer(current)
			t.Cleanup(srv.Close)
			return GoldenState{
				Params: map[string]any{
					"authorization": "Bearer contract-ui-builder",
					"mergedSha":     strings.Repeat("ab", 20),
					"projectId":     current.projectID,
					"projectSlug":   "contract-" + token,
					"qualifiedId":   "contract-" + token + "-1",
					"ticketId":      current.ticketID,
				},
				Tokens:  []string{token},
				BaseURL: srv.URL,
			}
		},
		Prepare: func(r *http.Request) { r.Header.Set("Authorization", "Bearer demo") },
		Published: func() []string {
			names := current.published
			current.published = nil
			return names
		},
		// Java records the sha as it was; the Go freezer freezes it.
		VolatileParams: []string{"mergedSha"},
		Operations:     replayOperations,
	}
}

func TestTheServedSliceReplaysTheJavaMastersFromAModule(t *testing.T) {
	// The masters are a module's tree, so no release.yml is read.
	masters := os.DirFS(must(filepath.Abs("testdata/golden-masters/qits-replay")))
	t.Chdir(t.TempDir())
	CheckGoldenMasters(t, replayOptions(masters))
}

func TestAModuleOfGoldenMastersIsNeverWritten(t *testing.T) {
	src := must(filepath.Abs("testdata/golden-masters/qits-replay"))
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(src)); err != nil {
		t.Fatal(err)
	}
	// Every file the update could touch differs from what it would write.
	for _, name := range []string{"getWork.json", "addWorkComment.json"} {
		path := filepath.Join(dir, "golden-masters", "a-ticket-in-detail", name)
		raw, _ := os.ReadFile(path)
		write(t, path, strings.Replace(string(raw), "  ", "    ", 1))
	}
	before := snapshot(t, dir)
	t.Setenv(UpdateEnv, "true")
	CheckGoldenMasters(t, replayOptions(os.DirFS(dir)))
	if after := snapshot(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatalf("the module's tree changed:\n%v\n%v", before, after)
	}
}

func snapshot(t *testing.T, dir string) map[string]string {
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		out[path] = string(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

const pactServed = `{"consumer":{"name":"qits-a-app"},"provider":{"name":"qits-x-service"},
 "interactions":[
  {"description":"list things","comments":{"references":{"qits-call":{"app":"qits-x-service","operationId":"listThings"}}},"request":{"method":"GET","path":"/things"},"response":{"status":200}},
  {"description":"delete a thing","comments":{"references":{"qits-call":{"app":"qits-x-service","operationId":"deleteThing"}}},"request":{"method":"DELETE","path":"/things/1"},"response":{"status":204}},
  {"description":"get a thing","comments":{"references":{"qits-call":{"app":"qits-x-service","operationId":"getThing"}}},"request":{"method":"GET","path":"/things/1"},"response":{"status":200}}]}`

func TestVerifyWithVerifiesOnlyTheServedOperations(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "pacts", "qits-a-app_qits-x-service.json"), pactServed)
	pact, err := ReadPact(filepath.Join(dir, "pacts", "qits-a-app_qits-x-service.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := []string{pact.Interactions[0].OperationID, pact.Interactions[1].OperationID}; !reflect.DeepEqual(got, []string{"listThings", "deleteThing"}) {
		t.Fatalf("operations = %v", got)
	}
	var filters []string
	executions := VerifyWith(t, Options{
		Provider: "qits-x-service", PactDirs: []string{filepath.Join(dir, "pacts")}, ReportDir: dir,
		DeployedPactsDir: t.TempDir(), Operations: []string{"getThing", "listThings"},
	}, func(t *testing.T, r provider.VerifyRequest) error {
		filters = append(filters, r.FilterDescription)
		return nil
	})
	if want := []string{"^list things$", "^get a thing$"}; !reflect.DeepEqual(filters, want) {
		t.Fatalf("verified %v, want %v", filters, want)
	}
	r := readReport(t, filepath.Join(dir, "go-qits-x-service.json"))
	if len(executions) != 2 || len(r.Execution) != 2 {
		t.Fatalf("the report holds %d executions, want the 2 verified", len(r.Execution))
	}
}

// childUnnamedOperation is TestAnInteractionNamingNoOperationFailsWhenOperationsAreSet's child process.
func childUnnamedOperation(t *testing.T) {
	VerifyWith(t, Options{
		Provider: "qits-x-service", PactDirs: []string{os.Getenv("CHILD_PACTS")}, ReportDir: os.Getenv("CHILD_REPORTS"),
		Operations: []string{"listThings"},
	}, noop)
}

func TestAnInteractionNamingNoOperationFailsWhenOperationsAreSet(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		childUnnamedOperation(t)
		return
	}
	dir := t.TempDir()
	unnamed := strings.Replace(pactServed, `"comments":{"references":{"qits-call":{"app":"qits-x-service","operationId":"getThing"}}},`, "", 1)
	write(t, filepath.Join(dir, "pacts", "qits-a-app_qits-x-service.json"), unnamed)
	out, err := runChild(t, "TestAnInteractionNamingNoOperationFailsWhenOperationsAreSet",
		"CHILD_PACTS="+filepath.Join(dir, "pacts"), "CHILD_REPORTS="+dir, DeployedPactsDirEnv+"=")
	if err == nil || !strings.Contains(out, `the interaction "get a thing" in `) || !strings.Contains(out, "names no operationId (qits-call or qits-event)") {
		t.Fatalf("an interaction naming no operation passed:\n%s", out)
	}
	if !strings.Contains(out, "contracts: 1 interactions left out: their operations are not in Options.Operations") {
		t.Fatalf("the left-out interactions are not counted:\n%s", out)
	}
	r := readReport(t, filepath.Join(dir, "go-qits-x-service.json"))
	if len(r.Execution) != 2 || r.Execution[0].Interactions[0].Verification.Result != ResultOK ||
		r.Execution[1].Interactions[0].Verification.Result != ResultFailed {
		t.Fatalf("report = %+v", r)
	}
}

// A request body keyed by a param ({"{qualifiedId}": {...}}) has the member
// name expanded, as its values are.
func TestExpandJSONExpandsMemberNames(t *testing.T) {
	v, err := parseJSON([]byte(`{"{qualifiedId}":{"below":"{anchor}","plain":"{unknown}"},"{unknown}":1}`))
	if err != nil {
		t.Fatal(err)
	}
	got := printJSON(expandJSON(v, map[string]string{"qualifiedId": "contract-ab12-1", "anchor": "contract-ab12-2"}))
	want, _ := parseJSON([]byte(`{"contract-ab12-1":{"below":"contract-ab12-2","plain":"{unknown}"},"{unknown}":1}`))
	if got != printJSON(want) {
		t.Fatalf("expanded:\n%s\nwant:\n%s", got, printJSON(want))
	}
}
