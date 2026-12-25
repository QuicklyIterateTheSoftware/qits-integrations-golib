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

	"github.com/pact-foundation/pact-go/v2/provider"
)

// GoldenRow.KeepsElements and an Exact list (qits-5252): the consumer gets a
// recorded list as it is, and the pact binds each element by its own shape, or
// the whole list by value.

const sourcesRecorded = `{"mentions":["developer","desk"],"empty":[],"object":{"k":"v"},"sources":[` +
	`{"application":"one","path":"/one","port":1},` +
	`{"application":"two","path":"/two","port":null,"note":"n"}]}`

func listBody(t *testing.T, op Operation, recorded string, exact, anyLength, keeps []string) (string, error) {
	t.Helper()
	body, err := responseBody(op, pj(t, recorded), []string{"$"}, exact, anyLength, keeps)
	if err != nil {
		return "", err
	}
	return marshal(t, body), nil
}

func TestExactBindsAListOfScalars(t *testing.T) {
	got, err := listBody(t, answerOp(nil, nil, nil), `{"mentions":["developer","desk"],"mixed":["a",1,true,null],"empty":[]}`,
		[]string{"mentions", "$.mixed", "empty"}, nil, nil)
	if want := `{"empty":[],"mentions":["developer","desk"],"mixed":["a",1,true,null]}`; err != nil || got != want {
		t.Fatalf("got %s, %v, want %s", got, err, want)
	}
}

func TestKeepsElementsBindsEachElementByItsOwnShape(t *testing.T) {
	like := func(v string) string {
		return `{"specification":"2.0.0","pact:matcher:type":"type","value":` + v + `}`
	}
	number := func(v string) string { return `{"pact:matcher:type":"number","value":` + v + `}` }
	got, err := listBody(t, answerOp(nil, nil, nil), `{"mentions":["developer","desk"],"sources":[{"application":"one","port":1},{"application":"two","port":null,"note":"n"},3]}`,
		[]string{"sources[].application"}, nil, []string{"mentions"})
	if err == nil {
		t.Fatalf("exact crossed a list that is not kept: %s", got)
	}
	got, err = listBody(t, answerOp(nil, nil, nil), `{"mentions":["developer","desk"],"sources":[{"application":"one","port":1},{"application":"two","port":null,"note":"n"},3]}`,
		[]string{"sources[].application"}, nil, []string{"mentions", "$.sources"})
	want := `{"mentions":[` + like(`"developer"`) + `,` + like(`"desk"`) + `],"sources":[{"application":"one","port":` + number("1") +
		`},{"application":"two","note":` + like(`"n"`) + `,"port":null},` + number("3") + `]}`
	if err != nil || got != want {
		t.Fatalf("got  %s, %v\nwant %s", got, err, want)
	}
}

// Only the consumed fields reach the pact, a frozen value keeps its regex, and
// an AnyLength list inside a kept one is as ever.
func TestKeepsElementsHoldsTheConsumedFieldsOnly(t *testing.T) {
	op := answerOp([]string{"$.pins[*].id"}, nil, nil)
	recorded := `{"pins":[{"id":"` + uuidA + `","name":"a","shas":["s1"],"x":1},{"id":"` + uuidA + `","name":"b","shas":[],"x":2}]}`
	body, err := responseBody(op, pj(t, recorded), []string{"pins[].id", "pins[].name", "pins[].shas"}, []string{"pins[].name"},
		[]string{"pins[].shas"}, []string{"pins"})
	if err != nil {
		t.Fatal(err)
	}
	pins := body.(map[string]any)["pins"].([]any)
	for i, name := range []string{"a", "b"} {
		pin := pins[i].(map[string]any)
		if shas := pin["shas"].(map[string]any); len(pin) != 3 || pin["name"] != name || shas["min"] != 0 || shas["max"] != nil ||
			!strings.Contains(marshal(t, pin["id"]), "0-9a-fA-F") {
			t.Errorf("pin %d: %s", i, marshal(t, pin))
		}
	}
	// A kept list inside a kept one; one of them recorded no element.
	got, err := listBody(t, answerOp(nil, nil, nil), `{"a":[{"b":["x","y"]},{"b":[]}]}`, []string{"a[].b"}, nil, []string{"a"})
	if want := `{"a":[{"b":["x","y"]},{"b":[]}]}`; err != nil || got != want {
		t.Errorf("an exact list in a kept one: %s, %v", got, err)
	}
	got, err = listBody(t, answerOp(nil, nil, nil), `{"a":[{"b":[null]},{"b":[]}]}`, nil, nil, []string{"a", "a[].b"})
	if want := `{"a":[{"b":[null]},{"b":[]}]}`; err != nil || got != want {
		t.Errorf("a kept list in a kept one: %s, %v", got, err)
	}
}

func TestListsThatCannotBeKeptAreRefused(t *testing.T) {
	filtered := answerOp(nil, nil, nil)
	filtered.listFilteredTo = "$.sources"
	filteredText := answerOp(nil, nil, nil)
	filteredText.listFilteredTo = "$.mentions"
	partly := answerOp(nil, nil, nil)
	partly.strings = map[string]bool{"$.mentions[*]": true, "$.sources[*].path": true}
	plain := answerOp(nil, nil, nil)
	s := func(paths ...string) []string { return paths }
	for _, c := range []struct {
		name                    string
		op                      Operation
		exact, anyLength, keeps []string
		want                    string
	}{
		{"exact objects", plain, s("sources"), nil, nil, "exact names $.sources, whose element 0 is no single string, number or boolean; name the list in KeepsElements, and in Exact the fields to bind"},
		{"exact an object", plain, s("object"), nil, nil, "exact names $.object, which is no single string, number or boolean, nor a list of them"},
		{"exact frozen ids", answerOp(s("$.mentions[*]"), nil, nil), s("mentions"), nil, nil, "exact names $.mentions, whose elements are frozen values that differ between runs"},
		{"exact text frozen in part", partly, s("mentions"), nil, nil, "whose elements are frozen values"},
		{"exact field frozen in part", partly, s("sources[].path"), nil, s("sources"), "exact names $.sources[*].path, a frozen value that differs between runs"},
		{"exact filtered", filteredText, s("mentions"), nil, nil, "exact names $.mentions, the list the recording filtered to its state"},
		{"exact and any length", plain, s("mentions"), s("mentions"), nil, "$.mentions is named in Exact, which binds its length, and in AnyLength, which does not"},
		{"kept and any length", plain, nil, s("sources"), s("sources"), "$.sources is named in KeepsElements, which binds its length, and in AnyLength, which does not"},
		{"kept and exact", plain, s("mentions"), nil, s("mentions"), "$.mentions is named in KeepsElements and in Exact, which keeps the elements already"},
		{"kept filtered", filtered, nil, nil, s("sources"), "KeepsElements names $.sources, the list the recording filtered to its state"},
		{"kept empty", plain, nil, nil, s("empty"), "KeepsElements names 'empty', of which no element is recorded"},
		{"kept no list", plain, nil, nil, s("sources[].path"), "KeepsElements names 'sources[].path', which is no list the consumed answer holds"},
		{"kept no path", plain, nil, nil, s("a..b"), "'a..b' is not a path"},
		{"exact in no element", plain, s("sources[].gone"), nil, s("sources"), "exact names $.sources[*].gone, which the answer does not hold as a leaf or a list of leaves"},
	} {
		if _, err := listBody(t, c.op, sourcesRecorded, c.exact, c.anyLength, c.keeps); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v\nwant %s", c.name, err, c.want)
		}
	}
	for _, anyLength := range [][]string{nil, {"a"}} {
		_, err := listBody(t, plain, `{"a":[{"b":["x"]},{"b":["y","z"]}]}`, nil, anyLength, s("a[].b"))
		if want := "KeepsElements names $.a[*].b, which is inside the list $.a; name that one in KeepsElements too"; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("AnyLength %v: %v\nwant %s", anyLength, err, want)
		}
	}
	for _, c := range []struct {
		exact string
		keeps []string
		want  string
	}{
		{"names[].application", nil, "exact 'names[].application' crosses the array $.names, where one recorded value cannot stand for every element; name that list in KeepsElements"},
		{"names[].a[].b", s("names"), "crosses the array $.names[*].a"},
		{"names[].a[].b", s("$.names[*].a", "names"), ""},
		{"mentions[]", s("mentions"), "exact 'mentions[]' crosses an array, naming each of its elements; name the list itself"},
		{"names[].application", s("a..b"), "is not a path"},
	} {
		if err := exactIsConsumed(c.exact, s("$"), c.keeps); (c.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s with %v: %v\nwant %s", c.exact, c.keeps, err, c.want)
		}
	}
	g := MustReadGoldenMasters(t, idpMasters, "qits-idp-service")
	if _, err := g.row(GoldenRow{State: "a published signing key", OperationID: "getJwks", KeepsElements: s("keys")}); err == nil || !strings.Contains(err.Error(), "but the row consumes nothing") {
		t.Errorf("a row that consumes nothing: %v", err)
	}
}

// --- through the real pact library ------------------------------------------------------------

const wikiIndex = `{"formatVersion":1,"provider":"qits-demo","states":[{"name":"sources","slug":"sources","params":{},"operations":[` +
	`{"operationId":"announce","method":"POST","path":"/sources","status":200,"file":"sources/announce.json"}]}]}`

// wikiProvider answers and publishes the same body: body, whose lists are mentions and sources.
func wikiProvider(t *testing.T, body string) GoldenOptions {
	var published []PublishedEvent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		published = append(published, PublishedEvent{Name: "SourcesChanged", Payload: json.RawMessage(body)})
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return GoldenOptions{
		BaseURL: srv.URL, Dir: "golden-masters", Setup: func(*testing.T, string) map[string]any { return nil },
		PublishedEvents: func() []PublishedEvent {
			out := published
			published = nil
			return out
		},
	}
}

const wikiBody = `{"mentions":["developer","desk"],"sources":[{"application":"one","note":"n","path":"/one"},{"application":"two","path":"/two"}]}`

// wikiPact is the call and the event, each with both lists; what the consumer
// got goes to got.
func wikiPact(t *testing.T, root string, got *[]string) ConsumerPact {
	g := MustReadGoldenMasters(t, os.DirFS(root), "qits-demo-java-service")
	consumes, exact, keeps := []string{"mentions", "sources"}, []string{"mentions", "sources[].application"}, []string{"sources"}
	calls := g.Pact(t, "qits-a-goservice", nil, GoldenRow{
		Trigger: OnSchedule("hourly"), State: "sources", OperationID: "announce", Consumes: consumes, Exact: exact, KeepsElements: keeps,
		Call: func(ctx context.Context, base string, op Operation) error {
			req, err := http.NewRequestWithContext(ctx, op.Method, base+op.Path, nil)
			if err != nil {
				return err
			}
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				return err
			}
			defer res.Body.Close()
			raw, err := io.ReadAll(res.Body)
			*got = append(*got, string(raw))
			return err
		}})
	events := g.EventPact(t, "qits-a-goservice", GoldenEvent{
		Event: "SourcesChanged", State: "sources", OperationID: "announce", Consumes: consumes, Exact: exact, KeepsElements: keeps,
		Handle: func(_ context.Context, payload []byte) error {
			*got = append(*got, string(payload))
			return nil
		}})
	return Merge(t, calls, events)[0]
}

// writeWikiPact records wikiBody and writes the pact to pacts/.
func writeWikiPact(t *testing.T) (root string, got []string) {
	root = fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease, "golden-masters/index.json": wikiIndex})
	t.Setenv(UpdateEnv, "true")
	CheckGoldenMasters(t, wikiProvider(t, wikiBody))
	wikiPact(t, root, &got).Run(t)
	t.Setenv(UpdateEnv, "")
	return root, got
}

func TestTheConsumerGetsTheRecordedElements(t *testing.T) {
	root, got := writeWikiPact(t)
	if len(got) != 2 {
		t.Fatalf("the consumer got %q", got)
	}
	for _, raw := range got {
		if s := marshal(t, toPlain(canonicalValue(pj(t, raw)))); s != wikiBody {
			t.Errorf("the consumer got %s\nrecorded        %s", s, wikiBody)
		}
	}
	pact := readFile(t, root, "pacts", "qits-a-goservice_qits-demo-java-service.json")
	for _, rule := range []string{`"$.sources[0].path"`, `"$.sources[1].path"`, `"$.sources[0].note"`} {
		if strings.Count(pact, rule) != 2 {
			t.Errorf("no rule at %s in\n%s", rule, pact)
		}
	}
	for _, rule := range []string{`"$.sources"`, `"$.mentions`, `].application"`} {
		if strings.Contains(pact, rule) {
			t.Errorf("a rule at %s in\n%s", rule, pact)
		}
	}
}

// TestTheProviderIsHeldToKeptAndExactLists: what the provider may and may not
// answer and publish, by the real verifier.
func TestTheProviderIsHeldToKeptAndExactLists(t *testing.T) {
	if body := os.Getenv("CHILD_BODY"); os.Getenv(childEnv) != "" {
		writeWikiPact(t)
		golden := wikiProvider(t, body)
		Verify(t, Options{Provider: "qits-demo-java-service", PactDirs: []string{"pacts"}, Required: true, ReportDir: os.Getenv("CHILD_REPORTS"),
			Golden: golden, Request: provider.VerifyRequest{ProviderBaseURL: golden.BaseURL}})
		return
	}
	sources := `[{"application":"one","note":"n","path":"/one"},{"application":"two","path":"/two"}]`
	body := func(mentions, sources string) string {
		return fmt.Sprintf(`{"mentions":%s,"sources":%s}`, mentions, sources)
	}
	for _, c := range []struct {
		name, body string
		passes     bool
	}{
		{"as recorded", wikiBody, true},
		{"other values in the fields bound by type", body(`["developer","desk"]`, `[{"application":"one","note":"x","path":"/x"},{"application":"two","path":"/y","more":1}]`), true},
		{"another mention", body(`["developer","person"]`, sources), false},
		{"the mentions in another order", body(`["desk","developer"]`, sources), false},
		{"one mention less", body(`["developer"]`, sources), false},
		{"one mention more", body(`["developer","desk","person"]`, sources), false},
		{"another application", body(`["developer","desk"]`, `[{"application":"one","note":"n","path":"/one"},{"application":"one","path":"/two"}]`), false},
		{"one source less", body(`["developer","desk"]`, `[{"application":"one","note":"n","path":"/one"}]`), false},
		{"one source more", body(`["developer","desk"]`, `[{"application":"one","note":"n","path":"/one"},{"application":"two","path":"/two"},{"application":"three","path":"/3"}]`), false},
		{"a path of another type", body(`["developer","desk"]`, `[{"application":"one","note":"n","path":"/one"},{"application":"two","path":2}]`), false},
		{"a field only one element has, gone", body(`["developer","desk"]`, `[{"application":"one","path":"/one"},{"application":"two","path":"/two"}]`), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			out, err := runChild(t, "TestTheProviderIsHeldToKeptAndExactLists", "CHILD_BODY="+c.body, "CHILD_REPORTS="+dir, DeployedPactsDirEnv+"=")
			if c.passes != (err == nil) {
				t.Fatalf("passes = %v, want %v:\n%s", err == nil, c.passes, out)
			}
			// Both the answer and the event say so.
			want := "failed"
			if c.passes {
				want = "OK"
			}
			r := readReport(t, filepath.Join(dir, "go-qits-demo-java-service.json"))
			if len(r.Execution) != 2 {
				t.Fatalf("%d interactions verified:\n%s", len(r.Execution), out)
			}
			for i, e := range r.Execution {
				if got := e.Interactions[0].Verification.Result; got != want {
					t.Errorf("interaction %d: %s, want %s:\n%s", i, got, want, out)
				}
			}
		})
	}
}
