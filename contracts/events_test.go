package contracts

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pact-foundation/pact-go/v2/provider"
)

const (
	linkID  = "7b9f2f0a-6d1e-4a51-9a35-2f6f2b1f0c01"
	linkTok = "k3x9q"
)

// linkIndex is hand-written, as a provider declares it: no publishes yet.
const linkIndex = `{"formatVersion":1,"provider":"qits-demo","states":[{"name":"two peers","slug":"two-peers","params":{"peer":"00000000-0000-4000-8000-000000000001"},"operations":[` +
	`{"operationId":"link","method":"PUT","path":"/links/{peer}","status":200,"file":"two-peers/link.json"},` +
	`{"operationId":"getLinks","method":"GET","path":"/links","status":204}]}]}`

// linkProvider is a provider whose PUT /links/{peer} publishes PeerLinked twice
// and AuditWritten once. shape changes PeerLinked's payload: a consumer's field
// "renamed" or "removed", an "extra" one, or "silent" for no event at all.
func linkProvider(t *testing.T, shape string) GoldenOptions {
	var mu sync.Mutex
	var published []PublishedEvent
	publish := func(name string, payload any) {
		mu.Lock()
		defer mu.Unlock()
		published = append(published, PublishedEvent{Name: name, Payload: payload})
	}
	linked := func(n int) map[string]any {
		p := map[string]any{
			"peerId": linkID, "name": "laptop-" + linkTok, "port": 27813, "at": fmt.Sprintf("2026-12-24T11:32:4%dZ", n),
			"note": nil, "paths": []any{map[string]any{"via": linkID, "micros": 850 + n}},
		}
		switch shape {
		case "renamed":
			p["peerName"] = p["name"]
			delete(p, "name")
		case "removed":
			delete(p, "port")
		case "extra":
			p["colour"] = "green"
		}
		return p
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if shape != "silent" {
			publish("PeerLinked", linked(1))
			publish("AuditWritten", nil)
			publish("PeerLinked", linked(2))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":%q}`, linkID)
	}))
	t.Cleanup(srv.Close)
	return GoldenOptions{
		BaseURL: srv.URL, Dir: "golden-masters",
		State: func(*testing.T, string) GoldenState {
			publish("SetUp", nil)
			return GoldenState{Params: map[string]any{"peer": linkID}, Tokens: []string{linkTok}}
		},
		PublishedEvents: func() []PublishedEvent {
			mu.Lock()
			defer mu.Unlock()
			events := published
			published = nil
			return events
		},
	}
}

// linkRepo is a repository with linkProvider's recorded golden masters.
func linkRepo(t *testing.T) string {
	root := fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease, "golden-masters/index.json": linkIndex})
	t.Setenv(UpdateEnv, "true")
	CheckGoldenMasters(t, linkProvider(t, ""))
	t.Setenv(UpdateEnv, "")
	return root
}

func readFile(t *testing.T, elements ...string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(elements...))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestTheUpdateRecordsWhatEachEventHolds(t *testing.T) {
	root := linkRepo(t)
	for file, want := range map[string]string{
		"link.json":                  "{\n  \"id\": \"00000000-0000-4000-8000-000000000001\"\n}\n",
		"link.AuditWritten.json":     "{}\n",
		"link.PeerLinked.json":       frozenPeerLinked(851),
		"link.PeerLinked.2.json":     frozenPeerLinked(852),
		"../two-peers/../index.json": linkIndexRecorded,
	} {
		if got := readFile(t, root, "golden-masters", "two-peers", file); got != want {
			t.Errorf("%s:\n%s", file, diffLines(want, got))
		}
	}
	CheckGoldenMasters(t, linkProvider(t, "")) // and holds to it

	// A stale payload file goes with the update.
	stale := filepath.Join(root, "golden-masters", "two-peers", "link.Gone.json")
	write(t, stale, "{}\n")
	t.Setenv(UpdateEnv, "true")
	CheckGoldenMasters(t, linkProvider(t, ""))
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("the stale payload is still there: %v", err)
	}
	readFile(t, root, "golden-masters", "two-peers", "link.PeerLinked.2.json")
	// An event that is no longer published takes its files and entries along.
	CheckGoldenMasters(t, linkProvider(t, "silent"))
	if _, err := os.Stat(filepath.Join(root, "golden-masters", "two-peers", "link.PeerLinked.json")); !os.IsNotExist(err) {
		t.Errorf("the payload of an event no longer published is still there: %v", err)
	}
	if index := readFile(t, root, "golden-masters", "index.json"); strings.Contains(index, `"events"`) || !strings.Contains(index, `"payloadsRecorded": true`) {
		t.Errorf("the index:\n%s", index)
	}
}

func frozenPeerLinked(micros int) string {
	return fmt.Sprintf(`{
  "at": "2026-01-01T00:00:00Z",
  "name": "laptop-00000001",
  "paths": [
    {
      "micros": %d,
      "via": "00000000-0000-4000-8000-000000000001"
    }
  ],
  "peerId": "00000000-0000-4000-8000-000000000001",
  "port": 27813
}
`, micros)
}

// The names stay the plain list every reader knows; the payloads are beside it.
const linkIndexRecorded = `{
  "formatVersion": 1,
  "provider": "qits-demo",
  "publishesRecorded": true,
  "payloadsRecorded": true,
  "states": [
    {
      "name": "two peers",
      "slug": "two-peers",
      "params": {
        "peer": "00000000-0000-4000-8000-000000000001"
      },
      "operations": [
        {
          "operationId": "link",
          "method": "PUT",
          "path": "/links/{peer}",
          "status": 200,
          "file": "two-peers/link.json",
          "publishes": [
            "AuditWritten",
            "PeerLinked"
          ],
          "events": [
            {
              "name": "AuditWritten",
              "file": "two-peers/link.AuditWritten.json",
              "frozen": {
                "ids": [],
                "instants": [],
                "strings": []
              }
            },
            {
              "name": "PeerLinked",
              "file": "two-peers/link.PeerLinked.json",
              "frozen": {
                "ids": [
                  "$.paths[*].via",
                  "$.peerId"
                ],
                "instants": [
                  "$.at"
                ],
                "strings": [
                  "$.name"
                ]
              }
            },
            {
              "name": "PeerLinked",
              "file": "two-peers/link.PeerLinked.2.json",
              "frozen": {
                "ids": [
                  "$.paths[*].via",
                  "$.peerId"
                ],
                "instants": [
                  "$.at"
                ],
                "strings": [
                  "$.name"
                ]
              }
            }
          ]
        },
        {
          "operationId": "getLinks",
          "method": "GET",
          "path": "/links",
          "status": 204
        }
      ]
    }
  ]
}
`

func TestPathsTellWhatAConsumerMayMatch(t *testing.T) {
	v, err := parseJSON([]byte(`{"mixed":["` + linkID + `","plain"],"text":"since 2026-12-24T11:32:41Z","plain":"x","by-` + linkTok + `":{"id":"` + linkID + `"}}`))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(newFreezer(linkTok).paths(v))
	if want := `{"ids":["$.*.id"],"instants":null,"strings":["$.mixed[*]","$.text"],"keys":["$"]}`; string(got) != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// linkPact is a consumer's pact of the call and of both PeerLinked events.
func linkPact(t *testing.T, masters fs.FS, handled *[]string) ConsumerPact {
	g := MustReadGoldenMasters(t, masters, "qits-demo-java-service")
	listen := func(_ context.Context, payload []byte) error {
		var e struct {
			Name   *string
			Port   int
			Colour string
		}
		if err := json.Unmarshal(payload, &e); err != nil {
			return err
		}
		if e.Name == nil || e.Port != 27813 {
			return fmt.Errorf("the listener reads %s", payload)
		}
		*handled = append(*handled, string(payload))
		return nil
	}
	calls := g.Pact(t, "qits-a-goservice", nil, GoldenRow{
		Trigger: OnSchedule("hourly"), State: "two peers", OperationID: "link", Consumes: []string{"id"},
		Call: func(ctx context.Context, base string, op Operation) error {
			req, err := http.NewRequestWithContext(ctx, op.Method, base+op.Example(op.Path), nil)
			if err != nil {
				return err
			}
			res, err := http.DefaultClient.Do(req)
			if err == nil {
				res.Body.Close()
			}
			return err
		}})
	event := GoldenEvent{Event: "PeerLinked", State: "two peers", OperationID: "link",
		Consumes: []string{"peerId", "name", "port", "at", "paths[].micros"}, Exact: []string{"port"}, Handle: listen}
	second := event
	second.Occurrence = 2
	merged := Merge(t, calls, g.EventPact(t, "qits-a-goservice", event, second))
	if len(merged) != 1 {
		t.Fatalf("%d pacts of one file", len(merged))
	}
	return merged[0]
}

// writeLinkPact writes linkPact to pacts/ of the repository.
func writeLinkPact(t *testing.T, root string) {
	var handled []string
	p := linkPact(t, os.DirFS(root), &handled)
	t.Setenv(UpdateEnv, "true")
	p.Run(t)
	t.Setenv(UpdateEnv, "")
	p.Run(t) // and holds to it
	if len(handled) != 4 || strings.Contains(handled[0], "via") {
		t.Fatalf("the listener got %q", handled)
	}
}

func TestAMessagePactIsBuiltFromTheRecordingAndVerifiedAgainstTheCode(t *testing.T) {
	root := linkRepo(t)
	writeLinkPact(t, root)
	pact, err := ReadPact(filepath.Join(root, "pacts", "qits-a-goservice_qits-demo-java-service.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(pact.Interactions) != 3 {
		t.Fatalf("%d interactions, want the call and two events", len(pact.Interactions))
	}
	second := pact.Interactions[1]
	if second.Description != "PeerLinked published by link (2)" || second.OperationID != "link" || second.Event == nil ||
		*second.Event != (EventReference{Event: "PeerLinked", State: "two peers", OperationID: "link", Occurrence: 2}) {
		t.Fatalf("the second event reads %+v %+v", second, second.Event)
	}
	// A field no consumer reads is the provider's own.
	for _, shape := range []string{"", "extra"} {
		if ran := verifyLinks(t, shape); len(ran) != 3 {
			t.Fatalf("%d interactions verified", len(ran))
		}
	}
}

func verifyLinks(t *testing.T, shape string) []Execution {
	golden := linkProvider(t, shape)
	return Verify(t, Options{Provider: "qits-demo-java-service", PactDirs: []string{"pacts"}, Required: true, ReportDir: t.TempDir(),
		Golden: golden, Request: provider.VerifyRequest{ProviderBaseURL: golden.BaseURL}})
}

// TestAFieldAConsumerReadsCannotGo: the recording is untouched, so only the
// payload the provider's code publishes can tell.
func TestAFieldAConsumerReadsCannotGo(t *testing.T) {
	if shape := os.Getenv("CHILD_SHAPE"); os.Getenv(childEnv) != "" {
		writeLinkPact(t, linkRepo(t))
		verifyLinks(t, shape)
		return
	}
	for shape, want := range map[string]string{
		"renamed": "missing the following keys: name",
		"removed": "missing the following keys: port",
		"silent":  "published [], not the PeerLinked (number 1) a consumer reads",
	} {
		t.Run(shape, func(t *testing.T) {
			out, err := runChild(t, "TestAFieldAConsumerReadsCannotGo", "CHILD_SHAPE="+shape, DeployedPactsDirEnv+"=")
			if err == nil || !strings.Contains(out, want) ||
				!strings.Contains(out, "--- FAIL: TestAFieldAConsumerReadsCannotGo/qits-a-goservice/PeerLinked_published_by_link ") ||
				!strings.Contains(out, "--- PASS: TestAFieldAConsumerReadsCannotGo/qits-a-goservice/hourly:_link ") {
				t.Fatalf("want a failure naming %q:\n%s", want, out)
			}
		})
	}
}

// A module that records payloads is held to them; one that does not is
// replayed as before, though the provider could tell them.
func TestAModuleWithoutPayloadsIsReplayedAsBefore(t *testing.T) {
	root := linkRepo(t)
	opts := linkProvider(t, "")
	opts.Dir, opts.FS = "", os.DirFS(root)
	CheckGoldenMasters(t, opts)

	names := t.TempDir()
	index := linkIndexRecorded[:strings.Index(linkIndexRecorded, ",\n          \"events\"")] +
		linkIndexRecorded[strings.Index(linkIndexRecorded, "\n        },\n        {\n          \"operationId\": \"getLinks\""):]
	index = strings.Replace(index, "  \"payloadsRecorded\": true,\n", "", 1)
	write(t, filepath.Join(names, "golden-masters", "index.json"), index)
	write(t, filepath.Join(names, "golden-masters", "two-peers", "link.json"), readFile(t, root, "golden-masters", "two-peers", "link.json"))
	opts = linkProvider(t, "")
	opts.Dir, opts.FS = "", os.DirFS(names)
	CheckGoldenMasters(t, opts)
}

// eventFailures are cases of TestFailuresSayWhatIsWrong.
func init() {
	eventPact := func(change func(*GoldenEvent)) func(t *testing.T) {
		return func(t *testing.T) {
			e := GoldenEvent{Event: "PeerLinked", State: "two peers", OperationID: "link", Consumes: []string{"name"},
				Handle: func(context.Context, []byte) error { return nil }}
			change(&e)
			MustReadGoldenMasters(t, os.DirFS(linkRepo(t)), "qits-demo-java-service").EventPact(t, "qits-a-goservice", e).Run(t)
		}
	}
	for name, f := range map[string]failure{
		"events: an unrecorded payload": {func(t *testing.T) {
			fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease, "golden-masters/index.json": linkIndex})
			CheckGoldenMasters(t, linkProvider(t, ""))
		}, "index.json is stale"},
		"events: a payload that changed": {func(t *testing.T) { linkRepo(t); CheckGoldenMasters(t, linkProvider(t, "extra")) }, "link.PeerLinked.json is stale"},
		"events: an event that went":     {func(t *testing.T) { linkRepo(t); CheckGoldenMasters(t, linkProvider(t, "silent")) }, "published events the index does not record so"},
		"events: nothing holds them": {func(t *testing.T) {
			linkRepo(t)
			o := linkProvider(t, "")
			o.PublishedEvents = nil
			CheckGoldenMasters(t, o)
		}, "set GoldenOptions.PublishedEvents"},
		"events: a provider without them": {func(t *testing.T) {
			writeLinkPact(t, linkRepo(t))
			Verify(t, Options{Provider: "qits-demo-java-service", PactDirs: []string{"pacts"}, ReportDir: t.TempDir(),
				Request: provider.VerifyRequest{ProviderBaseURL: linkProvider(t, "").BaseURL}})
		}, "a consumer reads the event PeerLinked; set Options.Golden"},
		"events: a payload never recorded": {eventPact(func(e *GoldenEvent) { e.Occurrence = 3 }), "records no event PeerLinked number 3"},
		"events: a field never recorded":   {eventPact(func(e *GoldenEvent) { e.Consumes = []string{"title"} }), "consumes 'title', which the recorded body does not hold"},
		"events: nothing read":             {eventPact(func(e *GoldenEvent) { e.Consumes = nil }), "needs Consumes and Handle"},
		"events: the listener refuses":     {eventPact(func(e *GoldenEvent) { e.Handle = func(context.Context, []byte) error { return fmt.Errorf("no port") } }), "no port"},
	} {
		failures[name] = f
	}
}
