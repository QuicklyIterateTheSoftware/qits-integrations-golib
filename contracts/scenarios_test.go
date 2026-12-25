package contracts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pact-foundation/pact-go/v2/provider"
)

// certIndex is hand-written, as a provider declares it: one request, which
// publishes nothing, and no scenarios yet.
const certIndex = `{"formatVersion":1,"provider":"qits-demo","states":[{"name":"a cert","slug":"a-cert","params":{},"operations":[` +
	`{"operationId":"getCert","method":"GET","path":"/cert","status":200,"file":"a-cert/getCert.json"}]}]}`

// certProvider is a provider whose certificate renewal, run off any request,
// publishes CertificateIssued twice and AuditWritten once: the scenario
// "renewal". shape changes it: "renamed" renames the field a consumer reads,
// "silent" publishes nothing, "failing" makes the renewal fail, "none"
// declares no scenario, "two" declares a second, "rotation".
func certProvider(t *testing.T, shape string) GoldenOptions {
	var mu sync.Mutex
	var published []PublishedEvent
	publish := func(name string, payload any) {
		mu.Lock()
		defer mu.Unlock()
		published = append(published, PublishedEvent{Name: name, Payload: payload})
	}
	// renew is the service's own issuing code, as a scenario drives it.
	renew := func(context.Context) error {
		if shape == "failing" {
			return errors.New("the issuer is down")
		}
		if shape == "silent" {
			return nil
		}
		for n := 1; n <= 2; n++ {
			p := map[string]any{"certificateId": fmt.Sprintf("0c7d2f0a-6d1e-4a51-9a35-2f6f2b1f0c0%d", n), "name": "edge", "notAfter": "2027-03-24T00:00:00Z"}
			if shape == "renamed" {
				p["commonName"] = p["name"]
				delete(p, "name")
			}
			publish("CertificateIssued", p)
			if n == 1 {
				publish("AuditWritten", nil)
			}
		}
		return nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"name":"edge"}`)
	}))
	t.Cleanup(srv.Close)
	opts := GoldenOptions{
		BaseURL: srv.URL, Dir: "golden-masters",
		Setup: func(*testing.T, string) map[string]any { publish("SetUp", nil); return nil },
		PublishedEvents: func() []PublishedEvent {
			mu.Lock()
			defer mu.Unlock()
			events := published
			published = nil
			return events
		},
		Scenarios: []EventScenario{{Name: "renewal", Run: renew}},
	}
	switch shape {
	case "none":
		opts.Scenarios = nil
	case "two":
		opts.Scenarios = append(opts.Scenarios, EventScenario{Name: "rotation", Run: func(context.Context) error {
			publish("KeyRotated", map[string]any{"at": "2026-12-25T10:00:00Z"})
			return nil
		}})
	}
	return opts
}

// certRepo is a repository with certProvider's recorded golden masters.
func certRepo(t *testing.T) string {
	root := fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease, "golden-masters/index.json": certIndex})
	t.Setenv(UpdateEnv, "true")
	CheckGoldenMasters(t, certProvider(t, ""))
	t.Setenv(UpdateEnv, "")
	return root
}

// certIndexRecorded is certIndex as the update writes it without scenarios.
const certIndexRecorded = `{
  "formatVersion": 1,
  "provider": "qits-demo",
  "publishesRecorded": true,
  "payloadsRecorded": true,
  "states": [
    {
      "name": "a cert",
      "slug": "a-cert",
      "params": {},
      "operations": [
        {
          "operationId": "getCert",
          "method": "GET",
          "path": "/cert",
          "status": 200,
          "file": "a-cert/getCert.json"
        }
      ]
    }
  ]
}
`

// The scenarios are the index's last member; the rest is as without them.
var certIndexWithScenario = strings.TrimSuffix(certIndexRecorded, "\n  ]\n}\n") + `
  ],
  "scenarios": [
    {
      "name": "renewal",
      "events": [
        {
          "name": "AuditWritten",
          "file": "events/renewal.AuditWritten.json",
          "frozen": {
            "ids": [],
            "instants": [],
            "strings": []
          }
        },
        {
          "name": "CertificateIssued",
          "file": "events/renewal.CertificateIssued.json",
          "frozen": {
            "ids": [
              "$.certificateId"
            ],
            "instants": [
              "$.notAfter"
            ],
            "strings": []
          }
        },
        {
          "name": "CertificateIssued",
          "file": "events/renewal.CertificateIssued.2.json",
          "frozen": {
            "ids": [
              "$.certificateId"
            ],
            "instants": [
              "$.notAfter"
            ],
            "strings": []
          }
        }
      ]
    }
  ]
}
`

func frozenCertificate(n int) string {
	return fmt.Sprintf("{\n  \"certificateId\": \"00000000-0000-4000-8000-%012x\",\n  \"name\": \"edge\",\n  \"notAfter\": \"2026-01-01T00:00:00Z\"\n}\n", n)
}

func TestAScenarioRecordsTheEventsNoRequestPublishes(t *testing.T) {
	root := certRepo(t)
	gm := filepath.Join(root, "golden-masters")
	for file, want := range map[string]string{
		"index.json":                              certIndexWithScenario,
		"a-cert/getCert.json":                     "{\n  \"name\": \"edge\"\n}\n",
		"events/renewal.AuditWritten.json":        "{}\n",
		"events/renewal.CertificateIssued.json":   frozenCertificate(1),
		"events/renewal.CertificateIssued.2.json": frozenCertificate(2), // a freezer of its own per scenario
	} {
		if got := readFile(t, gm, file); got != want {
			t.Errorf("%s:\n%s", file, diffLines(want, got))
		}
	}
	CheckGoldenMasters(t, certProvider(t, "")) // and holds to it

	// Released recordings are read with their scenarios.
	opts := certProvider(t, "")
	opts.Dir, opts.FS = "", os.DirFS(root)
	CheckGoldenMasters(t, opts)

	// A second scenario is written beside the first, sorted by name.
	t.Setenv(UpdateEnv, "true")
	CheckGoldenMasters(t, certProvider(t, "two"))
	if index := readFile(t, gm, "index.json"); !strings.Contains(index, `"name": "rotation",`) ||
		strings.Index(index, `"name": "renewal"`) > strings.Index(index, `"name": "rotation"`) {
		t.Errorf("the index:\n%s", index)
	}
	readFile(t, gm, "events", "rotation.KeyRotated.json")

	// A scenario no longer declared takes its member and files along.
	CheckGoldenMasters(t, certProvider(t, "none"))
	if got := readFile(t, gm, "index.json"); got != certIndexRecorded {
		t.Errorf("the index without scenarios:\n%s", diffLines(certIndexRecorded, got))
	}
	if _, err := os.Stat(filepath.Join(gm, "events", "renewal.CertificateIssued.json")); !os.IsNotExist(err) {
		t.Errorf("the payload of a scenario no longer declared is still there: %v", err)
	}
}

// Without scenarios the index is written as before: no "scenarios" member,
// so every index of a provider that declares none stays as it is.
func TestAnIndexWithoutScenariosIsUnchanged(t *testing.T) {
	root := linkRepo(t)
	if got := readFile(t, root, "golden-masters", "index.json"); got != linkIndexRecorded {
		t.Fatalf("the index:\n%s", diffLines(linkIndexRecorded, got))
	}
	got, err := indexWithPublishes([]byte(linkIndexRecorded), nil, nil, nil)
	if err != nil || got != linkIndexRecorded {
		t.Fatalf("the index rewritten: %v\n%s", err, diffLines(linkIndexRecorded, got))
	}
}

// certEvent is a consumer's GoldenEvent of the second CertificateIssued of the
// renewal, bound to its listener cert-holder.
func certEvent(handled *[]string) GoldenEvent {
	return GoldenEvent{Event: "CertificateIssued", Scenario: "renewal", Occurrence: 2, Listener: "cert-holder",
		Consumes: []string{"certificateId", "name", "notAfter"},
		Handle: func(_ context.Context, payload []byte) error {
			var e struct{ CertificateID, Name string }
			if err := json.Unmarshal(payload, &e); err != nil {
				return err
			}
			if e.Name == "" || e.CertificateID == "" {
				return fmt.Errorf("the listener reads %s", payload)
			}
			*handled = append(*handled, string(payload))
			return nil
		}}
}

// writeCertPact writes the consumer's pact of the renewal to pacts/.
func writeCertPact(t *testing.T, root string) {
	var handled []string
	p := MustReadGoldenMasters(t, os.DirFS(root), "qits-demo-java-service").EventPact(t, "qits-a-goservice", certEvent(&handled))
	t.Setenv(UpdateEnv, "true")
	p.Run(t)
	t.Setenv(UpdateEnv, "")
	p.Run(t) // and holds to it
	if len(handled) != 2 {
		t.Fatalf("the listener got %q", handled)
	}
}

func verifyCerts(t *testing.T, shape string, operations ...string) []Execution {
	golden := certProvider(t, shape)
	return Verify(t, Options{Provider: "qits-demo-java-service", PactDirs: []string{"pacts"}, Required: true, ReportDir: t.TempDir(),
		Operations: operations, Golden: golden, Request: provider.VerifyRequest{ProviderBaseURL: golden.BaseURL}})
}

func TestAMessagePactOfAScenarioIsVerifiedAgainstTheCode(t *testing.T) {
	root := certRepo(t)
	writeCertPact(t, root)
	file := filepath.Join(root, "pacts", "qits-a-goservice_qits-demo-java-service.json")
	pact, err := ReadPact(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(pact.Interactions) != 1 {
		t.Fatalf("%d interactions", len(pact.Interactions))
	}
	i := pact.Interactions[0]
	want := EventReference{Event: "CertificateIssued", State: "scenario renewal", Scenario: "renewal", Occurrence: 2, Listener: "cert-holder"}
	if i.Description != "CertificateIssued published by renewal (2) to cert-holder" || i.OperationID != "" || i.Event == nil || *i.Event != want {
		t.Fatalf("the interaction reads %+v %+v", i, i.Event)
	}
	raw := readFile(t, file)
	for _, s := range []string{`"name": "scenario renewal"`, `"scenario": "renewal"`, `"listener": "cert-holder"`, `"occurrence": 2`, `"content": {`} {
		if !strings.Contains(raw, s) {
			t.Errorf("the pact holds no %s:\n%s", s, raw)
		}
	}
	if strings.Contains(raw, "operationId") || strings.Contains(raw, `"params"`) {
		t.Errorf("a scenario's pact names an operation or params:\n%s", raw)
	}
	if ran := verifyCerts(t, ""); len(ran) != 1 || ran[0].Interactions[0].Verification.Result != ResultOK {
		t.Fatalf("verified %+v", ran)
	}
	// A provider that serves some operations only still verifies its scenarios.
	if ran := verifyCerts(t, "", "getCert"); len(ran) != 1 || ran[0].Interactions[0].Verification.Result != ResultOK {
		t.Fatalf("verified with Operations %+v", ran)
	}
}

// TestAFieldAConsumerReadsOfAScenarioCannotGo: the recording is untouched, so
// only what the scenario publishes now can tell.
func TestAFieldAConsumerReadsOfAScenarioCannotGo(t *testing.T) {
	if shape := os.Getenv("CHILD_SHAPE"); os.Getenv(childEnv) != "" {
		writeCertPact(t, certRepo(t))
		verifyCerts(t, shape)
		return
	}
	for shape, want := range map[string]string{
		"renamed": "missing the following keys: name",
		"silent":  "the scenario renewal published [], not the CertificateIssued (number 2) a consumer reads",
		"failing": "the scenario renewal failed: the issuer is down",
		"none":    "a consumer reads the event CertificateIssued of the scenario renewal, which Options.Golden.Scenarios no longer declare",
	} {
		t.Run(shape, func(t *testing.T) {
			out, err := runChild(t, "TestAFieldAConsumerReadsOfAScenarioCannotGo", "CHILD_SHAPE="+shape, DeployedPactsDirEnv+"=")
			if err == nil || !strings.Contains(out, want) ||
				!strings.Contains(out, "--- FAIL: TestAFieldAConsumerReadsOfAScenarioCannotGo/qits-a-goservice/CertificateIssued_published_by_renewal_(2)_to_cert-holder ") {
				t.Fatalf("want a failure naming %q:\n%s", want, out)
			}
		})
	}
}

func TestAMessageBoundToAListenerSaysSo(t *testing.T) {
	for m, want := range map[*Message]string{
		{Event: "PeerLinked", OperationID: "link"}:                                      "PeerLinked published by link",
		{Event: "PeerLinked", OperationID: "link", Occurrence: 2}:                       "PeerLinked published by link (2)",
		{Event: "PeerLinked", OperationID: "link", Listener: "peers"}:                   "PeerLinked published by link to peers",
		{Event: "PeerLinked", OperationID: "link", Occurrence: 3, Listener: "peers"}:    "PeerLinked published by link (3) to peers",
		{Event: "CertificateIssued", Scenario: "renewal", OperationID: "ignored"}:       "CertificateIssued published by renewal",
		{Event: "CertificateIssued", Scenario: "renewal", Occurrence: 1, Listener: "h"}: "CertificateIssued published by renewal to h",
	} {
		if got := m.Description(); got != want {
			t.Errorf("%+v: %q, want %q", *m, got, want)
		}
	}
	// Bound to a listener, an operation's message carries it too.
	root := linkRepo(t)
	var handled []string
	g := MustReadGoldenMasters(t, os.DirFS(root), "qits-demo-java-service")
	e := GoldenEvent{Event: "AuditWritten", State: "two peers", OperationID: "link", Listener: "audit", Consumes: []string{"$"},
		Handle: func(_ context.Context, p []byte) error { handled = append(handled, string(p)); return nil }}
	p := g.EventPact(t, "qits-b-goservice", e)
	t.Setenv(UpdateEnv, "true")
	p.Run(t)
	t.Setenv(UpdateEnv, "")
	pact, err := ReadPact(filepath.Join(root, "pacts", "qits-b-goservice_qits-demo-java-service.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := pact.Interactions[0]; got.Description != "AuditWritten published by link to audit" || got.OperationID != "link" ||
		*got.Event != (EventReference{Event: "AuditWritten", State: "two peers", OperationID: "link", Occurrence: 1, Listener: "audit"}) {
		t.Fatalf("the interaction reads %+v %+v", got, got.Event)
	}
}

// Without the new options a message pact is the one it was: the references
// are app, event and operationId (and occurrence), nothing else.
func TestAMessagePactWithoutAListenerIsUnchanged(t *testing.T) {
	root := linkRepo(t)
	writeLinkPact(t, root)
	var doc struct {
		Messages []struct {
			Description string `json:"description"`
			Comments    struct {
				References map[string]map[string]any `json:"references"`
			} `json:"comments"`
		} `json:"interactions"`
	}
	if err := json.Unmarshal([]byte(readFile(t, root, "pacts", "qits-a-goservice_qits-demo-java-service.json")), &doc); err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, m := range doc.Messages {
		if ref, ok := m.Comments.References[eventReference]; ok {
			got = append(got, fmt.Sprintf("%s %v", m.Description, ref))
		}
	}
	want := "PeerLinked published by link map[app:qits-demo-java-service event:PeerLinked operationId:link]," +
		"PeerLinked published by link (2) map[app:qits-demo-java-service event:PeerLinked occurrence:2 operationId:link]"
	if strings.Join(got, ",") != want {
		t.Fatalf("the references:\n%s\nwant\n%s", strings.Join(got, ","), want)
	}
}

func TestAGoldenEventNamesAScenarioOrARequest(t *testing.T) {
	g := MustReadGoldenMasters(t, os.DirFS(certRepo(t)), "qits-demo-java-service")
	handle := func(context.Context, []byte) error { return nil }
	for name, e := range map[string]GoldenEvent{
		"both":          {Scenario: "renewal", State: "a cert", OperationID: "getCert"},
		"a state alone": {State: "a cert"},
		"neither":       {},
	} {
		e.Event, e.Consumes, e.Handle = "CertificateIssued", []string{"name"}, handle
		if _, err := g.message(e); err == nil || !strings.Contains(err.Error(), "names either a Scenario or a State and an OperationID") {
			t.Errorf("%s: %v", name, err)
		}
	}
	for want, e := range map[string]GoldenEvent{
		"records no such scenario": {Scenario: "rotation"},
		"golden master scenario renewal records no event CertificateIssued number 3": {Scenario: "renewal", Occurrence: 3},
	} {
		e.Event, e.Consumes, e.Handle = "CertificateIssued", []string{"name"}, handle
		if _, err := g.message(e); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q: %v", want, err)
		}
	}
}

// scenarioFailures are cases of TestFailuresSayWhatIsWrong.
func init() {
	for name, f := range map[string]failure{
		"scenarios: one the index does not record": {func(t *testing.T) { certRepo(t); CheckGoldenMasters(t, certProvider(t, "two")) },
			"index.json is stale: GoldenOptions.Scenarios declares the scenario rotation, which it does not record"},
		"scenarios: one no longer declared": {func(t *testing.T) { certRepo(t); CheckGoldenMasters(t, certProvider(t, "none")) },
			"index.json is stale: it records the scenario renewal, which GoldenOptions.Scenarios no longer declare"},
		"scenarios: a payload that changed": {func(t *testing.T) { certRepo(t); CheckGoldenMasters(t, certProvider(t, "renamed")) },
			"events/renewal.CertificateIssued.json is stale"},
		"scenarios: events that went": {func(t *testing.T) { certRepo(t); CheckGoldenMasters(t, certProvider(t, "silent")) },
			"the scenario renewal published events the index does not record so"},
		"scenarios: a failing run": {func(t *testing.T) { certRepo(t); CheckGoldenMasters(t, certProvider(t, "failing")) },
			"the scenario renewal failed: the issuer is down"},
		"scenarios: read-only, not recorded": {func(t *testing.T) {
			root := certRepo(t)
			o := certProvider(t, "two")
			o.Dir, o.FS = "", os.DirFS(root)
			CheckGoldenMasters(t, o)
		}, "declares the scenario rotation, which the golden masters (read-only here) do not record"},
		"scenarios: read-only, changed": {func(t *testing.T) {
			root := certRepo(t)
			o := certProvider(t, "renamed")
			o.Dir, o.FS = "", os.DirFS(root)
			CheckGoldenMasters(t, o)
		}, "not what golden-masters/events/renewal.CertificateIssued.json records"},
		"scenarios: without payloads": {func(t *testing.T) {
			fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease, "golden-masters/index.json": certIndex})
			o := certProvider(t, "")
			o.PublishedEvents, o.Published = nil, func() []string { return nil }
			CheckGoldenMasters(t, o)
		}, "GoldenOptions.Scenarios record the events a scenario publishes; set GoldenOptions.PublishedEvents"},
		"scenarios: a name no file can have": {func(t *testing.T) {
			fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease, "golden-masters/index.json": certIndex})
			o := certProvider(t, "")
			o.Scenarios[0].Name = "../renewal"
			CheckGoldenMasters(t, o)
		}, `the scenario "../renewal" cannot name a golden master`},
		"scenarios: one name twice": {func(t *testing.T) {
			fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease, "golden-masters/index.json": certIndex})
			o := certProvider(t, "")
			o.Scenarios = append(o.Scenarios, o.Scenarios[0])
			CheckGoldenMasters(t, o)
		}, "two scenarios are named renewal"},
		"scenarios: a provider without them": {func(t *testing.T) {
			writeCertPact(t, certRepo(t))
			Verify(t, Options{Provider: "qits-demo-java-service", PactDirs: []string{"pacts"}, ReportDir: t.TempDir(),
				Request: provider.VerifyRequest{ProviderBaseURL: certProvider(t, "").BaseURL}})
		}, "set Options.Golden, with PublishedEvents, so that it is verified against what the scenario renewal publishes"},
	} {
		failures[name] = f
	}
}
