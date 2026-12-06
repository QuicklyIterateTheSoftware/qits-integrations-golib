package contracts

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/pact-foundation/pact-go/v2/consumer"
	"github.com/pact-foundation/pact-go/v2/provider"
)

// The tooling fails the test it runs in on broken input. Each case below runs
// in a child process (see runChild) and must fail it, saying want.

type failure struct {
	run  func(t *testing.T)
	want string
}

// noModuleRepo is a repository without a go.mod, the test moved into it.
func noModuleRepo(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/main\n")
	t.Chdir(root)
}

// oneOperation is a golden-masters index of the state "s" with no params and op.
func oneOperation(op string) string {
	return `{"formatVersion":1,"provider":"qits-demo","states":[{"name":"s","slug":"s","params":{},"operations":[` + op + `]}]}`
}

// goldenCheck runs CheckGoldenMasters on index and files against handler.
func goldenCheck(t *testing.T, index string, files map[string]string, handler http.HandlerFunc) {
	repo := map[string]string{ReleaseConfig: declaredRelease, "golden-masters/index.json": index}
	for name, content := range files {
		repo["golden-masters/"+name] = content
	}
	fakeRepo(t, repo)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	CheckGoldenMasters(t, GoldenOptions{BaseURL: srv.URL, Setup: func(*testing.T, string) map[string]any { return nil }})
}

func answer(status int, body string, headers ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// fakeCLI puts a qits CLI that runs script first on PATH.
func fakeCLI(t *testing.T, script string) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "qits"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func noop(*testing.T, provider.VerifyRequest) error { return nil }

func simpleRow(call func() error) Row {
	return Row{
		Trigger: OnOperation("listThings"), State: "a thing exists", OperationID: "getThing",
		Exchange: func(i *consumer.V4UnconfiguredInteraction) *consumer.V4InteractionWithResponse {
			return i.WithRequest("GET", "/things").WillRespondWith(200)
		},
		Call: func(context.Context, string) error { return call() },
	}
}

var failures = map[string]failure{
	// CheckGoldenMasters
	"golden: no go.mod": {func(t *testing.T) {
		noModuleRepo(t)
		CheckGoldenMasters(t, GoldenOptions{})
	}, "reading the root go.mod"},
	"golden: none declared": {func(t *testing.T) {
		fakeRepo(t, nil)
		CheckGoldenMasters(t, GoldenOptions{})
	}, "declares no contracts.golden-masters"},
	"golden: no index": {func(t *testing.T) {
		fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease})
		CheckGoldenMasters(t, GoldenOptions{})
	}, "reading the golden-masters index"},
	"golden: index not JSON": {func(t *testing.T) {
		goldenCheck(t, "{", nil, nil)
	}, "the golden-masters index is not JSON"},
	"golden: a file no interaction names": {func(t *testing.T) {
		goldenCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":204,"file":null}`),
			map[string]string{"s/old.json": "{}"}, answer(204, ""))
	}, "s/old.json is a golden master no interaction of the index records"},
	"golden: a param the state does not return": {func(t *testing.T) {
		goldenCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a/{nope}","status":204}`), nil, answer(204, ""))
	}, `/a/{nope} names {nope}, which the state "s" does not return`},
	"golden: other params": {func(t *testing.T) {
		goldenCheck(t, strings.Replace(oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":204}`),
			`"params":{}`, `"params":{"id":"x"}`, 1), nil, answer(204, ""))
	}, `the state "s" returns the params map[], frozen map[]; the index records map[id:x]`},
	"golden: a method no request has": {func(t *testing.T) {
		goldenCheck(t, oneOperation(`{"operationId":"a","method":"BAD METHOD","path":"/a","status":204}`), nil, answer(204, ""))
	}, "invalid method"},
	"golden: no provider": {func(t *testing.T) {
		fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease,
			"golden-masters/index.json": oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":204}`)})
		srv := httptest.NewServer(nil)
		srv.Close()
		CheckGoldenMasters(t, GoldenOptions{BaseURL: srv.URL, Setup: func(*testing.T, string) map[string]any { return nil }})
	}, "connection refused"},
	"golden: a cut answer": {func(t *testing.T) {
		goldenCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":200}`), nil,
			answer(200, "{}", "Content-Length", "10"))
	}, "unexpected EOF"},
	"golden: another status": {func(t *testing.T) {
		goldenCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":200}`), nil, answer(500, "oops"))
	}, `GET /a in the state "s" answered 500, the golden master records 200: oops`},
	"golden: no JSON answer": {func(t *testing.T) {
		goldenCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":200,"file":"s/a.json"}`), nil, answer(200, "nope"))
	}, "GET /a answered no JSON"},
	"golden: a missing header": {func(t *testing.T) {
		goldenCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":204,"responseHeaders":{"ETag":"x"}}`), nil, answer(204, ""))
	}, "a carries no ETag header"},
	"golden: another header": {func(t *testing.T) {
		goldenCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":204,"responseHeaders":{"ETag":"x"}}`), nil, answer(204, "", "ETag", "y"))
	}, `a's ETag header is "y" frozen, the golden master records "x"`},
	"golden: a filter that is no path": {func(t *testing.T) {
		goldenCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":200,"file":"s/a.json","frozen":{"listFilteredTo":"things"}}`), nil, answer(200, `{}`))
	}, "listFilteredTo things is not a $.a.b path"},
	"golden: a filter through an array": {func(t *testing.T) {
		goldenCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":200,"file":"s/a.json","frozen":{"listFilteredTo":"$.a.b.c"}}`), nil, answer(200, `{"a":[1]}`))
	}, "listFilteredTo $.a.b.c does not lead to an array"},
	"golden: a filter below a leaf": {func(t *testing.T) {
		goldenCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":200,"file":"s/a.json","frozen":{"listFilteredTo":"$.a.b"}}`), nil, answer(200, `{"a":1}`))
	}, "listFilteredTo $.a.b does not lead to an array"},
	"golden: a filter on a leaf": {func(t *testing.T) {
		goldenCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":200,"file":"s/a.json","frozen":{"listFilteredTo":"$.a"}}`), nil, answer(200, `{"a":1}`))
	}, "listFilteredTo $.a is not an array"},

	// ConsumerPact.Run and ViaModule
	"consumer: no rows": {func(t *testing.T) {
		ConsumerPact{Consumer: "qits-a-service", Provider: "qits-b-service"}.Run(t)
	}, "a consumer pact needs a consumer, a provider and rows"},
	"consumer: two rows alike": {func(t *testing.T) {
		row := simpleRow(func() error { return nil })
		ConsumerPact{Consumer: "qits-a-service", Provider: "qits-b-service", Rows: []Row{row, row}}.Run(t)
	}, `two rows share the description and state "listThings: getThing" [a thing exists]`},
	"consumer: a failing call": {func(t *testing.T) {
		fakeRepo(t, nil)
		row := simpleRow(func() error { return errors.New("the client broke") })
		ConsumerPact{Consumer: "qits-a-service", Provider: "qits-b-service", Rows: []Row{row}}.Run(t)
	}, "contracts: listThings: getThing: the client broke"},
	"via: no go.mod": {func(t *testing.T) {
		noModuleRepo(t)
		ViaModule(t, "qits-integrations-golib")
	}, "go.mod: no such file"},
	"via: not required": {func(t *testing.T) {
		fakeRepo(t, nil)
		ViaModule(t, "qits-other-golib")
	}, "the root go.mod requires no module of qits-other-golib"},

	// FetchDeployedPacts
	"fetch: no CLI": {func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		FetchDeployedPacts(t, "qits-x-service")
	}, "verifying the published pacts against qits-x-service needs the qits CLI on PATH"},
	"fetch: the CLI fails": {func(t *testing.T) {
		fakeCLI(t, "echo access denied; exit 3\n")
		FetchDeployedPacts(t, "qits-x-service")
	}, "access denied"}, // the CLI's own output, in the failure

	// Verify
	"verify: no go.mod": {func(t *testing.T) {
		noModuleRepo(t)
		VerifyWith(t, Options{}, noop)
	}, "reading the root go.mod"},
	"verify: no provider declared": {func(t *testing.T) {
		fakeRepo(t, nil)
		VerifyWith(t, Options{}, noop)
	}, "declares no contracts.provider, so this repository is no pact provider"},
	"verify: no deployed pacts": {func(t *testing.T) {
		VerifyWith(t, Options{Provider: "qits-x-service", DeployedPactsDir: filepath.Join(t.TempDir(), "none")}, noop)
	}, "which is not a directory"},
	"verify: a pact without consumer": {func(t *testing.T) {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "a_qits-x-service.json"), `{"interactions":[]}`)
		VerifyWith(t, Options{Provider: "qits-x-service", PactDirs: []string{dir}, ReportDir: dir}, noop)
	}, "names no consumer"},
	"verify: an interaction without description": {func(t *testing.T) {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "a_qits-x-service.json"), `{"consumer":{"name":"a"},"interactions":[{}]}`)
		VerifyWith(t, Options{Provider: "qits-x-service", PactDirs: []string{dir}, ReportDir: dir}, noop)
	}, "has no description, so it cannot be verified on its own"},
	"verify: a report it cannot write": {func(t *testing.T) {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "pacts", "qits-a-app_qits-x-service.json"), pactA)
		write(t, filepath.Join(dir, "file"), "")
		VerifyWith(t, Options{Provider: "qits-x-service", PactDirs: []string{filepath.Join(dir, "pacts")}, ReportDir: filepath.Join(dir, "file")}, noop)
	}, "reading the report"},

	// golden masters as a consumer reads them
	"golden pact: no index": {func(t *testing.T) {
		MustReadGoldenMasters(t, fstest.MapFS{}, "qits-x-service")
	}, "qits-x-service's golden masters hold no golden-masters/index.json"},
	"golden pact: no such state": {func(t *testing.T) {
		MustReadGoldenMasters(t, idpMasters, "qits-idp-service").Pact(t, "qits-a-service", nil, GoldenRow{State: "nope", OperationID: "getJwks"})
	}, "needs provider state 'nope' for getJwks in qits-idp-service"},
	"kits: listeners without their reads": {func(t *testing.T) {
		fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease})
		EventsPact(t, eventsMasters, EventsCalls{Listeners: []CatchUpListener{{ConsumerID: "a", Names: []string{"X"}}}})
	}, "durable listeners need EventsCalls.Newest, After and PageSize"},
	"kits: no go.mod": {func(t *testing.T) {
		noModuleRepo(t)
		IdpPact(t, idpMasters, fakeIdpCalls)
	}, "reading the root go.mod"},

	// Guard
	"guard: an exclusion without reason": {func(t *testing.T) {
		fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease})
		Guard(t, GuardOptions{Excluded: map[string]string{"internal/x.Y": " "}})
	}, "the exclusion of internal/x.Y has no reason"},
	"guard: code that does not parse": {func(t *testing.T) {
		fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease, "internal/x/x.go": "package"})
		Guard(t, GuardOptions{})
	}, "contracts: parsing"},
	"guard: a library without kit": {func(t *testing.T) {
		fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease, "internal/x/x.go": "package x\n\nimport \"example.test/qits-integrations-golib/trust\"\n\nvar _ = trust.IssueWorkload\n"})
		Guard(t, GuardOptions{})
	}, "uses trust.IssueWorkload, which has no pact kit yet"},
	"guard: no module line": {func(t *testing.T) {
		root := fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease})
		write(t, filepath.Join(root, "go.mod"), "go 1.27.0\n")
		Guard(t, GuardOptions{})
	}, "the root go.mod has no module line"},
	"guard: a listener it cannot read": {func(t *testing.T) {
		fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease, "internal/x/x.go": "package x\n\nimport es \"example.test/qits-eventstream-golib\"\n\nvar L = es.Listener{ConsumerID: id()}\n"})
		calls := withListeners(CatchUpListener{ConsumerID: "gone", Names: []string{"X"}})
		Guard(t, GuardOptions{Pacts: []ConsumerPact{EventsPact(t, eventsMasters, calls)}})
	}, "declares an eventstream.Listener, and the guard cannot read its ConsumerID: its ConsumerID is neither a string literal nor a constant of its package"},

	// CheckOpenAPI
	"openapi: no document": {func(t *testing.T) {
		fakeRepo(t, nil)
		CheckOpenAPI(t, OpenAPIOptions{Register: registerDemo})
	}, "reading the OpenAPI document"},
	"openapi: no YAML": {func(t *testing.T) {
		fakeRepo(t, map[string]string{"api.yml": "paths: ["})
		CheckOpenAPI(t, OpenAPIOptions{Register: registerDemo, File: "api.yml"})
	}, "api.yml is not YAML"},
	"openapi: no operation": {func(t *testing.T) {
		fakeRepo(t, map[string]string{OpenAPIFile: "paths:\n  /x:\n    get: [1]\n"})
		CheckOpenAPI(t, OpenAPIOptions{Register: func(Mux) {}})
	}, "get /x in docs/openapi.yml is not an operation"},
	"openapi: no operationId": {func(t *testing.T) {
		fakeRepo(t, map[string]string{OpenAPIFile: "paths:\n  /x:\n    get: {}\n"})
		CheckOpenAPI(t, OpenAPIOptions{Register: func(m Mux) { m.Handle("GET /x", http.NotFoundHandler()) }})
	}, "GET /x in docs/openapi.yml has no operationId"},
}

func TestFailuresSayWhatIsWrong(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		failures[os.Getenv("CHILD_CASE")].run(t)
		return
	}
	for name, f := range failures {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out, err := runChild(t, "TestFailuresSayWhatIsWrong", "CHILD_CASE="+name, DeployedPactsDirEnv+"=", UpdateEnv+"=")
			if err == nil || !strings.Contains(out, f.want) {
				t.Errorf("did not fail with %q: %v\n%s", f.want, err, out)
			}
		})
	}
}
