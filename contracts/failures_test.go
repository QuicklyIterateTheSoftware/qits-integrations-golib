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

// moduleCheck runs CheckGoldenMasters on index and files as a module's
// read-only tree against handler, the options changed by change.
func moduleCheck(t *testing.T, index string, files map[string]string, handler http.HandlerFunc, change func(*GoldenOptions)) {
	masters := fstest.MapFS{}
	for name, content := range fsMasters(index, files) {
		masters[name] = &fstest.MapFile{Data: []byte(content)}
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	opts := GoldenOptions{FS: masters, BaseURL: srv.URL, Setup: func(*testing.T, string) map[string]any { return nil }}
	if change != nil {
		change(&opts)
	}
	CheckGoldenMasters(t, opts)
}

// moduleDiffers answers other than a module's master records, under an update.
func moduleDiffers(t *testing.T) {
	t.Setenv(UpdateEnv, "true")
	moduleCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":200,"file":"s/a.json"}`),
		map[string]string{"s/a.json": "{\n  \"a\": 1\n}\n"}, answer(200, `{"a":2}`), nil)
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
	"golden: FS and Dir": {func(t *testing.T) {
		CheckGoldenMasters(t, GoldenOptions{FS: fstest.MapFS{}, Dir: "golden-masters"})
	}, "contracts: GoldenOptions.FS and GoldenOptions.Dir both name the golden masters; set one"},
	"golden: neither Setup nor State": {func(t *testing.T) {
		moduleCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":204}`), nil, answer(204, ""), func(o *GoldenOptions) { o.Setup = nil })
	}, "contracts: GoldenOptions needs exactly one of Setup and State"},
	"golden: both Setup and State": {func(t *testing.T) {
		moduleCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":204}`), nil, answer(204, ""), func(o *GoldenOptions) {
			o.State = func(*testing.T, string) GoldenState { return GoldenState{} }
		})
	}, "contracts: GoldenOptions needs exactly one of Setup and State"},
	"golden: a served operation nothing records": {func(t *testing.T) {
		moduleCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":204}`), nil, answer(204, ""), func(o *GoldenOptions) {
			o.Operations = []string{"b", "a"}
		})
	}, "contracts: b is served but no golden master records it"},
	"golden: a UUID in a member name": {func(t *testing.T) {
		moduleCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":200,"file":"s/a.json"}`), map[string]string{"s/a.json": "{}"},
			answer(200, `{"by":{"`+uuidA+`":1}}`), nil)
	}, "contracts: a UUID in a member name cannot be frozen: $.by / " + uuidA},
	"golden: an empty token": {func(t *testing.T) {
		moduleCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":204}`), nil, answer(204, ""), func(o *GoldenOptions) {
			o.Setup, o.State = nil, func(*testing.T, string) GoldenState { return GoldenState{Tokens: []string{"x", ""}} }
		})
	}, `contracts: the state "s" hands over an empty unique token, which would match everywhere`},
	"golden: other publishes": {func(t *testing.T) {
		index := strings.Replace(oneOperation(`{"operationId":"a","method":"POST","path":"/a","status":204,"publishes":["B","A"]}`), `"formatVersion":1`, `"formatVersion":1,"publishesRecorded":true`, 1)
		calls := 0
		moduleCheck(t, index, nil, answer(204, ""), func(o *GoldenOptions) {
			o.Published = func() []string {
				calls++
				if calls == 1 {
					return []string{"SetUp"} // what the set-up published
				}
				return []string{"C", "A", "C"}
			}
		})
	}, `contracts: a in the state "s" published [A C], the golden master records [A B]`},
	"golden: an index that does not record publishes yet": {func(t *testing.T) {
		publishingRepo(t, publishingIndex)
		CheckGoldenMasters(t, publishingProvider(t, &testWindow{}))
	}, "index.json is stale: run with QITS_GOLDEN_UPDATE=true"},
	"golden: publishes other than the index records": {func(t *testing.T) {
		publishingRepo(t, strings.Replace(publishingIndexRecorded, `"Spawned"`, `"Other"`, 1))
		CheckGoldenMasters(t, publishingProvider(t, &testWindow{}))
	}, `contracts: a in the state "s" published [A B Spawned], the golden master records [A B Other]`},
	"golden: two recorders": {func(t *testing.T) {
		publishingRepo(t, publishingIndex)
		opts := publishingProvider(t, &testWindow{})
		opts.Published = func() []string { return nil }
		CheckGoldenMasters(t, opts)
	}, "contracts: GoldenOptions.Publishes, Published and PublishedEvents each record the publishes; set one"},
	"golden: a recorded header the state does not return": {func(t *testing.T) {
		moduleCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":204,"headers":{"Authorization":"{auth}"}}`), nil, answer(204, ""), nil)
	}, `contracts: {auth} names {auth}, which the state "s" does not return`},
	"golden: a module's master that differs, even when updating": {moduleDiffers,
		`contracts: a in the state "s" answers, frozen, not what golden-masters/s/a.json records (read-only here: the recorder that owns it rewrites it).`},
	"golden: a module's master that differs, with the diff": {moduleDiffers, `+   "a": 2`},
	"golden: a module without the file": {func(t *testing.T) {
		moduleCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":200,"file":"s/a.json"}`), nil, answer(200, `{}`), nil)
	}, `contracts: a in the state "s" records golden-masters/s/a.json, which the golden masters do not hold`},
	"golden: a module's master that is no JSON": {func(t *testing.T) {
		moduleCheck(t, oneOperation(`{"operationId":"a","method":"GET","path":"/a","status":200,"file":"s/a.json"}`), map[string]string{"s/a.json": "{"}, answer(200, `{}`), nil)
	}, `contracts: golden-masters/s/a.json is not JSON`},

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
	"kits: certificates with neither call": {func(t *testing.T) {
		fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease})
		CertificatesPact(t, certificatesMasters, CertificatesCalls{})
	}, "CertificatesPact needs at least one of CertificatesCalls.Fetch or IssueWorkload"},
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
		fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease, "internal/x/x.go": "package x\n\nimport \"example.test/qits-integrations-golib/trust\"\n\nvar _ = trust.NewAnchors\n"})
		Guard(t, GuardOptions{})
	}, "uses trust.NewAnchors, which has no pact kit yet"},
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

	"actions: a finding": {func(t *testing.T) {
		actionsRepo(t, strings.Replace(actionsDoc, "columns: [title]", "columns: [titel]", 1), "")
		CheckOpenAPI(t, OpenAPIOptions{Register: registerActions})
	}, `docs/openapi.yml: the command "books list" of GET /shop/api/shelves/{shelf}/books: output.columns names "titel"`},
	"actions: no lock file": {func(t *testing.T) {
		actionsRepo(t, actionsDoc, "")
		CheckOpenAPI(t, OpenAPIOptions{Register: registerActions})
	}, "docs/actions.lock.json is not committed yet: run once with QITS_GOLDEN_UPDATE=true"},
	"actions: a lock file of another version": {func(t *testing.T) {
		actionsRepo(t, strings.Replace(actionsDoc, "args: { shelf: }", "args: { shelf: { position: 1, option: --shelf } }", 1), actionsDoc)
		CheckOpenAPI(t, OpenAPIOptions{Register: registerActions})
	}, "docs/actions.lock.json is stale: run with QITS_GOLDEN_UPDATE=true"},
	"actions: a broken lock file": {func(t *testing.T) {
		actionsRepo(t, actionsDoc, "")
		write(t, filepath.FromSlash(ActionsLockFile), "<<<<<<<")
		CheckOpenAPI(t, OpenAPIOptions{Register: registerActions})
	}, "docs/actions.lock.json cannot be read"},
	"actions: an unreadable lock file": {func(t *testing.T) {
		actionsRepo(t, actionsDoc, "")
		write(t, filepath.FromSlash(ActionsLockFile+"/x"), "")
		CheckOpenAPI(t, OpenAPIOptions{Register: registerActions})
	}, "is a directory"},
	"actions: a break without a reason": {func(t *testing.T) {
		actionsRepo(t, actionsDoc+actionBreaks+": { books show: }\n", actionsDoc)
		CheckOpenAPI(t, OpenAPIOptions{Register: registerActions})
	}, `x-qits-action-breaks: "books show" has no reason`},
	"actions: no golden master": {func(t *testing.T) {
		actionsRepo(t, actionsDoc, actionsDoc)
		write(t, "golden-masters/index.json", oneOperation(`{"operationId":"listShelves","status":200},{"operationId":"listBooks","status":200},{"operationId":"addBook","status":400}`))
		CheckOpenAPI(t, OpenAPIOptions{Register: registerActions})
	}, `the command "books add" of POST /shop/api/shelves/{shelf}/books: no golden master records a success of addBook`},

	// CheckRoles
	"roles: no options": {func(t *testing.T) {
		CheckRoles(t, RolesOptions{})
	}, "RolesOptions needs Golden.BaseURL and Authorization"},
	"roles: an operation names none": {func(t *testing.T) {
		fakeRepo(t, map[string]string{OpenAPIFile: "paths:\n  /x:\n    get: { operationId: x }\n"})
		CheckOpenAPI(t, OpenAPIOptions{Register: func(m Mux) { m.Handle("GET /x", http.NotFoundHandler()) }})
	}, "x (GET /x): names no roles"},
	"roles: the service admits another role": {func(t *testing.T) {
		fakeRepo(t, map[string]string{OpenAPIFile: rolesDoc})
		mux := http.NewServeMux()
		registerRoles(mux, []roleRoute{{"GET /things", []string{"qits:admin", "qits:agent", "qits:desk"}}}, func(http.ResponseWriter, *http.Request) {})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		CheckRoles(t, RolesOptions{
			Golden:        GoldenOptions{BaseURL: srv.URL},
			Authorization: func(_ *testing.T, roles ...string) string { return "Bearer " + strings.Join(roles, ",") },
		})
	}, "listThings (GET /things) [qits:desk]: not named in the document, and answered 200, want 403"},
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
