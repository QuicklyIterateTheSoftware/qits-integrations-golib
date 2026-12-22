package contracts

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"
)

// fakeRepo makes a repository of a Go service in a temporary directory and
// moves the test into it: a .git directory, a go.mod that requires both
// platform libraries, and files.
func fakeRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	write(t, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/main\n")
	write(t, filepath.Join(root, "go.mod"), "module example.test/qits-demo-service\n\ngo 1.27.0\n\nrequire (\n"+
		"\texample.test/qits-integrations-golib v0.20261204.1\n\texample.test/qits-eventstream-golib v0.20261204.2\n)\n")
	for name, content := range files {
		write(t, filepath.Join(root, name), content)
	}
	t.Chdir(root)
	return root
}

const declaredRelease = `archetype: go-service
contracts:
  application: qits-demo
  provider: qits-demo-java-service
  golden-masters: { from: golden-masters/, packages: [maven, npm] }
  pacts:
    qits-idp-service: { packages: [maven] }
    qits-events-service: { packages: [maven] }
`

func TestReadDeclaration(t *testing.T) {
	root := fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease})
	d, err := ReadDeclaration(root)
	if err != nil {
		t.Fatal(err)
	}
	want := Declaration{Repository: "qits-demo-service", Application: "qits-demo", Provider: "qits-demo-java-service",
		ProviderDeclared: true, GoldenMasters: "golden-masters", Pacts: []string{"qits-idp-service", "qits-events-service"}}
	if fmt.Sprint(d) != fmt.Sprint(want) {
		t.Fatalf("declaration = %+v\nwant %+v", d, want)
	}
	write(t, filepath.Join(root, ReleaseConfig), "archetype: go-service\n")
	if d, err = ReadDeclaration(root); err != nil || d.Provider != "qits-demo-service" || d.ProviderDeclared {
		t.Fatalf("without contracts: %+v %v", d, err)
	}
}

// The providers' golden masters the kits are built from in these tests: copies of the
// states the kits read, laid out as the golden-masters modules lay them out.
var (
	idpMasters    = os.DirFS(must(filepath.Abs("testdata/golden-masters/qits-idp")))
	eventsMasters = os.DirFS(must(filepath.Abs("testdata/golden-masters/qits-events")))
)

func must(s string, err error) string {
	if err != nil {
		panic(err)
	}
	return s
}

// The calls the kits are run with here: plain requests that ask what auth
// and eventstream ask. The libraries' own probes are tested where they live.
var fakeIdpCalls = IdpCalls{
	Discover: func(ctx context.Context, c *http.Client, idp string) error {
		return getJSON(ctx, c, idp+"/.well-known/openid-configuration", "jwks_uri")
	},
	JWKS: func(ctx context.Context, c *http.Client, url, _ string) error {
		return getJSON(ctx, c, url, "keys")
	},
	Mint: func(ctx context.Context, c *http.Client, url, id, secret string) error {
		req, _ := http.NewRequestWithContext(ctx, "POST", url, strings.NewReader("audience=qits-platform&grant_type=client_credentials"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetBasicAuth(id, secret)
		return send(c, req, 200)
	},
}

const pactEventBody = `{"description":null,"environment":null,"name":"DeploymentActive","occurredAt":"2026-01-01T00:00:00Z","onBehalfOf":null,"originTraceId":null,"parentId":null,"payload":"{\"application\":\"qits-eventstream-pact\"}","publisher":"qits-eventstream-golib"}`

var fakeEventsCalls = EventsCalls{
	Body: pactEventBody,
	Publish: func(ctx context.Context, c *http.Client, base, id string) error {
		req, _ := http.NewRequestWithContext(ctx, "PUT", base+"/events/api/events/"+id, strings.NewReader(pactEventBody))
		req.Header.Set("Content-Type", "application/json")
		return send(c, req, 201)
	},
}

func getJSON(ctx context.Context, c *http.Client, url, key string) error {
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var v map[string]any
	if err := json.NewDecoder(res.Body).Decode(&v); err != nil {
		return err
	}
	if _, ok := v[key]; !ok {
		return fmt.Errorf("no %s in %v", key, v)
	}
	return nil
}

func send(c *http.Client, req *http.Request, want int) error {
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, res.Body)
	res.Body.Close()
	if res.StatusCode != want {
		return fmt.Errorf("status %d", res.StatusCode)
	}
	return nil
}

func TestKitsWriteThePactsAndThenHoldThem(t *testing.T) {
	root := fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease})
	t.Setenv(UpdateEnv, "true")
	idp, events := IdpPact(t, idpMasters, fakeIdpCalls), EventsPact(t, eventsMasters, fakeEventsCalls)
	idp.Run(t)
	events.Run(t)
	if t.Failed() {
		return
	}
	file := filepath.Join(root, PactsDir, "qits-demo-service_qits-integrations-golib_qits-idp-service.json")
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var pact struct {
		Consumer     struct{ Name string }
		Provider     struct{ Name string }
		Metadata     map[string]any
		Interactions []struct {
			Description string
			Comments    struct {
				References map[string]map[string]string
			}
		}
	}
	if err := json.Unmarshal(raw, &pact); err != nil {
		t.Fatal(err)
	}
	if pact.Consumer.Name != "qits-demo-service" || pact.Provider.Name != "qits-idp-service" || len(pact.Interactions) != 3 {
		t.Fatalf("pact = %+v", pact)
	}
	if _, ok := pact.Metadata["pactRust"]; ok || len(pact.Metadata) != 1 {
		t.Fatalf("metadata keeps more than the specification: %v", pact.Metadata)
	}
	first := pact.Interactions[0]
	if first.Description != "auth.ClientCredentials: issueToken" {
		t.Fatalf("interactions are not sorted: %s first", first.Description)
	}
	refs := first.Comments.References
	if refs["qits-call"]["app"] != "qits-idp-service" || refs["qits-call"]["operationId"] != "issueToken" ||
		refs["qits-trigger"]["app"] != "qits-demo-service" || refs["qits-trigger"]["kind"] != "call" ||
		refs["qits-via"]["repository"] != "qits-integrations-golib" || refs["qits-via"]["version"] != "v0.20261204.1" {
		t.Fatalf("references = %v", refs)
	}
	if _, err := os.Stat(filepath.Join(root, PactsDir, "qits-demo-service_qits-eventstream-golib_qits-events-service.json")); err != nil {
		t.Fatal(err)
	}

	// Without the update the committed files are current, and a new library
	// version alone rewrites the file in place.
	t.Setenv(UpdateEnv, "")
	IdpPact(t, idpMasters, fakeIdpCalls).Run(t)
	moved := IdpPact(t, idpMasters, fakeIdpCalls)
	moved.Via.Version = "v0.20261205.1"
	moved.Run(t)
	if raw, _ := os.ReadFile(file); !strings.Contains(string(raw), `"version": "v0.20261205.1"`) {
		t.Fatalf("the via version was not refreshed:\n%s", raw)
	}
}

func childStalePact(t *testing.T) {
	fakeRepo(t, map[string]string{
		ReleaseConfig: declaredRelease,
		PactsDir + "/qits-demo-service_qits-eventstream-golib_qits-events-service.json": "{}\n",
	})
	EventsPact(t, eventsMasters, fakeEventsCalls).Run(t)
}

func TestAStalePactFails(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		childStalePact(t)
		return
	}
	out, err := runChild(t, "TestAStalePactFails")
	if err == nil || !strings.Contains(out, "is stale: run with QITS_GOLDEN_UPDATE=true") {
		t.Fatalf("a stale pact passed:\n%s", out)
	}
}

const clientCode = `package client

import (
	"net/http"

	"example.test/qits-integrations-golib/auth"
	"example.test/qits-integrations-golib/telemetry"
	es "example.test/qits-eventstream-golib"
)

type Client struct{ base string }

func (c *Client) Thing() error {
	req, _ := http.NewRequest("GET", c.base+"/things", nil)
	_, err := http.DefaultClient.Do(req)
	return err
}

func Start() {
	_, _ = auth.FromEnv()
	_ = auth.NewValidator()
	_, _ = es.New(es.Options{})
	_, _ = telemetry.Setup(nil, telemetry.Options{})
}
`

func TestScanCallsFindsCallSitesAndLibraries(t *testing.T) {
	root := fakeRepo(t, map[string]string{
		"internal/client/client.go":      clientCode,
		"internal/client/client_test.go": "package client\n\nimport \"net/http\"\n\nvar _, _ = http.Get(\"x\")\n",
		"testdata/x.go":                  "package x\n\nimport \"net/http\"\n\nvar _, _ = http.Get(\"x\")\n",
	})
	sites, uses, err := ScanCalls(root)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(sites) != "map[internal/client.Client.Thing:http.NewRequest]" {
		t.Fatalf("sites = %v", sites)
	}
	if len(uses) != 4 || uses["auth.ClientCredentials"] == "" || uses["auth.Validator"] == "" ||
		uses["eventstream.New"] == "" || uses["telemetry.Setup"] == "" {
		t.Fatalf("uses = %v", uses)
	}
}

func childGuard(t *testing.T) {
	fakeRepo(t, map[string]string{
		ReleaseConfig:               "contracts:\n  application: qits-demo\n  pacts:\n    qits-idp-service: { packages: [maven] }\n",
		"internal/client/client.go": clientCode,
	})
	rows := []Row{{OperationID: "listThings", Client: "internal/client.Client.Gone"}}
	pacts := []ConsumerPact{IdpPact(t, idpMasters, fakeIdpCalls), {Consumer: "qits-demo-service", Provider: "qits-thing-service", Rows: rows}}
	if os.Getenv("CHILD_PASS") != "" {
		write(t, ReleaseConfig, declaredRelease+"    qits-thing-service: { packages: [maven] }\n")
		pacts = append(pacts, EventsPact(t, eventsMasters, fakeEventsCalls))
		pacts[1].Rows[0].Client = "internal/client.Client.Thing"
	}
	Guard(t, GuardOptions{Pacts: pacts})
}

func TestGuardFailsOnAnUncoveredCall(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		childGuard(t)
		return
	}
	out, err := runChild(t, "TestGuardFailsOnAnUncoveredCall")
	for _, want := range []string{
		"internal/client.Client.Thing makes an outbound call (http.NewRequest) and no pact row names it",
		"a pact row names the call site internal/client.Client.Gone, which the code does not have",
		"uses eventstream.New, which calls qits-events-service publishEvent, and no pact holds that operation",
		"declares no contracts.pacts.qits-thing-service",
	} {
		if err == nil || !strings.Contains(out, want) {
			t.Errorf("the guard did not say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "telemetry") {
		t.Errorf("the guard asked for a pact of the exempt telemetry export:\n%s", out)
	}
	if out, err := runChild(t, "TestGuardFailsOnAnUncoveredCall", "CHILD_PASS=1"); err != nil {
		t.Fatalf("the guard failed with every call covered:\n%s", out)
	}
}

const goldenIndexJSON = `{
  "formatVersion": 1,
  "provider": "qits-demo",
  "states": [
    {
      "name": "a thing exists",
      "slug": "a-thing-exists",
      "params": {"thingId": "00000000-0000-4000-8000-000000000001"},
      "dependsOn": [],
      "operations": [
        {"operationId": "listThings", "method": "GET", "path": "/demo/api/things", "status": 200,
         "file": "a-thing-exists/listThings.json",
         "frozen": {"ids": ["$.things[*].id"], "instants": ["$.things[*].at"], "strings": [], "listFilteredTo": "$.things"}},
        {"operationId": "renameThing", "method": "PUT", "path": "/demo/api/things/{thingId}", "query": {"by": "{thingId}"},
         "body": {"id": "{thingId}", "name": "two"}, "status": 200,
         "responseHeaders": {"Git-Commit-Sha": "0000000000000000000000000000000000000001"},
         "file": null, "frozen": {"ids": [], "instants": [], "strings": [], "responseHeaders": ["Git-Commit-Sha"], "listFilteredTo": null}}
      ]
    }
  ]
}
`

const goldenList = "{\n  \"things\": [\n    {\n      \"id\": \"00000000-0000-4000-8000-000000000001\",\n      \"at\": \"2026-01-01T00:00:00Z\",\n      \"head\": \"0000000000000000000000000000000000000001\"\n    }\n  ]\n}\n"

// demoProvider answers listThings with the state's thing and another one some
// other test left behind, and renameThing with the head sha.
func demoProvider(t *testing.T, thing *string, extra string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer demo" {
			w.WriteHeader(401)
			return
		}
		switch {
		case r.Method == "GET" && r.URL.Path == "/demo/api/things":
			fmt.Fprintf(w, `{"things":[{"id":"%s","at":"2026-12-04T10:11:12.123Z","head":"ab%s"%s},{"id":"11111111-2222-4333-8444-555555555555","at":"2026-12-04T10:11:12Z","head":"x"}]}`,
				*thing, strings.Repeat("c", 38), extra)
		case r.Method == "PUT" && r.URL.Path == "/demo/api/things/"+*thing && r.URL.Query().Get("by") == *thing:
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["id"] != *thing || body["name"] != "two" || r.Header.Get("Content-Type") != "application/json" {
				w.WriteHeader(400)
				return
			}
			w.Header().Set("Git-Commit-Sha", "ab"+strings.Repeat("c", 38))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func goldenRun(t *testing.T, extra string) {
	fakeRepo(t, map[string]string{
		ReleaseConfig:               declaredRelease,
		"golden-masters/index.json": goldenIndexJSON,
		"golden-masters/a-thing-exists/listThings.json": goldenList,
	})
	thing := ""
	srv := demoProvider(t, &thing, extra)
	CheckGoldenMasters(t, GoldenOptions{
		BaseURL: srv.URL,
		Setup: func(t *testing.T, state string) map[string]any {
			thing = "9f0c1a2b-3c4d-4e5f-8a6b-7c8d9e0f1a2b"
			return map[string]any{"thingId": thing}
		},
		Prepare: func(r *http.Request) { r.Header.Set("Authorization", "Bearer demo") },
	})
}

func TestGoldenMastersReplayAndFreeze(t *testing.T) { goldenRun(t, "") }

func childGoldenChanged(t *testing.T) { goldenRun(t, `,"new":"field"`) }

func TestAChangedAnswerFailsTheGoldenMaster(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		childGoldenChanged(t)
		return
	}
	out, err := runChild(t, "TestAChangedAnswerFailsTheGoldenMaster")
	if err == nil || !strings.Contains(out, "listThings.json is stale") || !strings.Contains(out, `"new": "field"`) {
		t.Fatalf("a changed answer passed:\n%s", out)
	}
}

const openAPIDoc = `openapi: 3.1.0
security: [{ SecurityScheme: ["qits:admin"] }]
x-qits-subtrees:
  /git/:
    get:
      operationId: gitRead
paths:
  /demo/api/things:
    get:
      operationId: listThings
  /demo/api/things/{thingId}:
    put:
      operationId: renameThing
  /git/{repoId}:
    get:
      operationId: describeRepository
`

func registerDemo(m Mux) {
	ok := func(http.ResponseWriter, *http.Request) {}
	m.HandleFunc("GET /demo/api/things", ok)
	m.HandleFunc("PUT /demo/api/things/{id...}", ok)
	m.HandleFunc("/git/", ok)
	if os.Getenv("CHILD_EXTRA") != "" {
		m.HandleFunc("DELETE /demo/api/things/{id}", ok)
	}
}

func childOpenAPI(t *testing.T) {
	doc := openAPIDoc
	if os.Getenv("CHILD_EXTRA") != "" {
		doc += "  /demo/api/other:\n    get:\n      operationId: other\n"
	}
	fakeRepo(t, map[string]string{OpenAPIFile: doc})
	CheckOpenAPI(t, OpenAPIOptions{Register: registerDemo})
}

func TestOpenAPIMatchesTheRoutes(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		childOpenAPI(t)
		return
	}
	if out, err := runChild(t, "TestOpenAPIMatchesTheRoutes"); err != nil {
		t.Fatalf("a matching document failed:\n%s", out)
	}
	out, err := runChild(t, "TestOpenAPIMatchesTheRoutes", "CHILD_EXTRA=1")
	if err == nil || !strings.Contains(out, "the route DELETE /demo/api/things/{id} is not in docs/openapi.yml") ||
		!strings.Contains(out, "documents GET /demo/api/other (other), and no route serves it") {
		t.Fatalf("drift passed:\n%s", out)
	}
}

func TestVerifyReadsTheDeclaredProvider(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		pacts, _ := filepath.Abs("testdata/pacts")
		fakeRepo(t, map[string]string{ReleaseConfig: strings.Replace(declaredRelease, "qits-demo-java-service", "qits-test-service", 1)})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"1","name":"one"}`))
		}))
		defer srv.Close()
		Verify(t, Options{Request: provider.VerifyRequest{ProviderBaseURL: srv.URL, StateHandlers: models.StateHandlers{
			"a thing exists": func(bool, models.ProviderState) (models.ProviderStateResponse, error) { return nil, nil },
		}}, DeployedPactsDir: pacts, ReportDir: t.TempDir()})
		return
	}
	out, _ := runChild(t, "TestVerifyReadsTheDeclaredProvider")
	if !strings.Contains(out, "qits-test-consumer/get_a_thing") {
		t.Fatalf("the declared provider's pacts were not verified:\n%s", out)
	}
}
