package contracts

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pact-foundation/pact-go/v2/provider"
)

// deskIndex is of a provider whose own test holds the answers. Each operation
// has something CheckGoldenMasters could not replay as it stands: a param the
// index froze otherwise, an answer or a header the file does not say, a text
// answer, a form, a binary body, a param inside a longer string, a redirect.
const deskIndex = `{"formatVersion":1,"provider":"qits-demo","states":[{"name":"a desk","slug":"a-desk","params":{"peer":"frozen-by-other-rules"},"operations":[` +
	`{"operationId":"open","method":"POST","path":"/desks","body":{"subject":"agent-{peer}","{peer}":"{unknown}"},"status":200,"responseHeaders":{"ETag":"other"},"file":"a-desk/open.json"},` +
	`{"operationId":"page","method":"GET","path":"/page","status":200,"file":"a-desk/page.json","frozen":{"listFilteredTo":"$.rows"}},` +
	`{"operationId":"grant","method":"POST","path":"/grant","contentType":"application/x-www-form-urlencoded","body":"kind=a&subject={peer}","status":200,"file":"a-desk/grant.json"},` +
	`{"operationId":"upload","method":"PUT","path":"/logo","contentType":"image/png","bodyBase64":"iVBORwAKGgo=","status":204},` +
	`{"operationId":"authorize","method":"GET","path":"/authorize","contentType":"text/csv","status":303}]}]}`

// The answer files, as the provider's own test wrote them.
var deskAnswers = map[string]string{
	"a-desk/open.json":  "{\"desk\": \"desk-one\", \"peer\":\"frozen-by-other-rules\"}",
	"a-desk/page.json":  "\"a page\"",
	"a-desk/grant.json": "{ }\n",
	// Not in the index: the provider's own test knows what it is.
	"a-desk/notes.json": "{}",
	"other/open.x.json": "{}",
}

const deskID = "5d0c2f0a-6d1e-4a51-9a35-2f6f2b1f0c02"

// deskProvider serves deskIndex: every operation publishes what it was asked,
// so a request sent otherwise than recorded publishes something else or is a
// 400. shape "renamed" renames a field of Granted and of DeskClosed, "refused"
// answers grant 403.
func deskProvider(t *testing.T, shape string) GoldenOptions {
	var mu sync.Mutex
	var published []PublishedEvent
	publish := func(name string, payload map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		if shape == "renamed" && payload["subject"] != nil {
			payload["principal"] = payload["subject"]
			delete(payload, "subject")
		}
		published = append(published, PublishedEvent{Name: name, Payload: payload})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body, contentType := string(raw), r.Header.Get("Content-Type")
		switch r.URL.Path {
		case "/desks":
			var asked map[string]string
			if err := json.Unmarshal(raw, &asked); err != nil || contentType != "application/json" || asked[linkID] != "{unknown}" {
				http.Error(w, "asked "+contentType+" "+body, http.StatusBadRequest)
				return
			}
			publish("DeskOpened", map[string]any{"deskId": deskID, "subject": asked["subject"]})
			w.Header().Set("ETag", "one")
			// Another id before the desk's, so the desk's number is the answer's.
			_, _ = fmt.Fprintf(w, `{"first":"00000000-1111-4000-8000-000000000001","desk":%q}`, deskID)
		case "/page":
			_, _ = fmt.Fprint(w, "<html>no JSON</html>")
		case "/grant":
			if shape == "refused" {
				http.Error(w, "refused", http.StatusForbidden)
				return
			}
			form, _ := url.ParseQuery(body)
			publish("Granted", map[string]any{"subject": form.Get("subject"), "sent": contentType + " " + body})
			_, _ = fmt.Fprint(w, `{"granted":true}`)
		case "/logo":
			publish("LogoStored", map[string]any{"sent": fmt.Sprintf("%s %x", contentType, raw)})
			w.WriteHeader(http.StatusNoContent)
		case "/authorize":
			publish("Authorized", map[string]any{"contentType": contentType})
			http.Redirect(w, r, "/followed", http.StatusSeeOther)
		default:
			publish("Followed", nil)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return GoldenOptions{
		BaseURL: srv.URL, Dir: "golden-masters", AnswersHeldElsewhere: true,
		Setup: func(*testing.T, string) map[string]any { return map[string]any{"peer": linkID} },
		PublishedEvents: func() []PublishedEvent {
			mu.Lock()
			defer mu.Unlock()
			events := published
			published = nil
			return events
		},
		Scenarios: []EventScenario{{Name: "closing", Run: func(context.Context) error {
			publish("DeskClosed", map[string]any{"subject": "agent"})
			return nil
		}}},
	}
}

// deskRepo is a repository whose own test recorded the answers, with the
// events deskProvider publishes recorded beside them.
func deskRepo(t *testing.T) string {
	files := map[string]string{ReleaseConfig: declaredRelease, "golden-masters/index.json": deskIndex}
	for file, text := range deskAnswers {
		files["golden-masters/"+file] = text
	}
	root := fakeRepo(t, files)
	t.Setenv(UpdateEnv, "true")
	CheckGoldenMasters(t, deskProvider(t, ""))
	t.Setenv(UpdateEnv, "")
	return root
}

func holdDeskAnswers(t *testing.T, root string) {
	t.Helper()
	for file, want := range deskAnswers {
		if got := readFile(t, root, "golden-masters", file); got != want {
			t.Errorf("the answer file %s was rewritten:\n%s", file, got)
		}
	}
}

func TestAnswersHeldElsewhereRecordOnlyWhatIsPublished(t *testing.T) {
	root := deskRepo(t)
	gm := filepath.Join(root, "golden-masters")
	holdDeskAnswers(t, root)
	for file, want := range map[string]string{
		// The desk is the third id: the param's, the answer's first, its own.
		"a-desk/open.DeskOpened.json":      "{\n  \"deskId\": \"00000000-0000-4000-8000-000000000003\",\n  \"subject\": \"agent-00000000-0000-4000-8000-000000000001\"\n}\n",
		"a-desk/grant.Granted.json":        "{\n  \"sent\": \"application/x-www-form-urlencoded kind=a&subject=00000000-0000-4000-8000-000000000001\",\n  \"subject\": \"00000000-0000-4000-8000-000000000001\"\n}\n",
		"a-desk/upload.LogoStored.json":    "{\n  \"sent\": \"image/png 89504e47000a1a0a\"\n}\n",
		"a-desk/authorize.Authorized.json": "{\n  \"contentType\": \"\"\n}\n", // no body, no media type
		"events/closing.DeskClosed.json":   "{\n  \"subject\": \"agent\"\n}\n",
	} {
		if got := readFile(t, gm, file); got != want {
			t.Errorf("%s:\n%s", file, diffLines(want, got))
		}
	}
	index := readFile(t, gm, "index.json")
	for _, s := range []string{`"publishesRecorded": true`, `"payloadsRecorded": true`, `"peer": "frozen-by-other-rules"`,
		`"bodyBase64": "iVBORwAKGgo="`, `"file": "a-desk/open.DeskOpened.json"`, `"name": "closing"`} {
		if !strings.Contains(index, s) {
			t.Errorf("the index holds no %s:\n%s", s, index)
		}
	}
	if strings.Contains(index, "Followed") {
		t.Errorf("the redirect was followed:\n%s", index)
	}
	CheckGoldenMasters(t, deskProvider(t, "")) // and holds to it

	// Of the operations served only, the others keep their entries and files.
	some := deskProvider(t, "")
	some.Operations = []string{"grant"}
	CheckGoldenMasters(t, some)

	// The update takes an event's stale file, and no other.
	for _, stale := range []string{"a-desk/open.Gone.json", "a-desk/grant.Granted.2.json", "events/gone.DeskClosed.json"} {
		write(t, filepath.Join(gm, stale), "{}\n")
	}
	t.Setenv(UpdateEnv, "true")
	CheckGoldenMasters(t, deskProvider(t, ""))
	for _, stale := range []string{"a-desk/open.Gone.json", "a-desk/grant.Granted.2.json", "events/gone.DeskClosed.json"} {
		if _, err := os.Stat(filepath.Join(gm, stale)); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", stale, err)
		}
	}
	holdDeskAnswers(t, root)
	if got := readFile(t, gm, "index.json"); got != index {
		t.Errorf("the index changed:\n%s", diffLines(index, got))
	}
}

// Taking the option off renumbers no event: the freezer has seen the answer.
func TestAnswersHeldElsewhereNumbersTheEventsAsWithout(t *testing.T) {
	root := linkRepo(t)
	want := readFile(t, root, "golden-masters", "index.json")
	opts := linkProvider(t, "")
	opts.AnswersHeldElsewhere = true
	CheckGoldenMasters(t, opts)
	t.Setenv(UpdateEnv, "true")
	opts = linkProvider(t, "")
	opts.AnswersHeldElsewhere = true
	CheckGoldenMasters(t, opts)
	if got := readFile(t, root, "golden-masters", "index.json"); got != want {
		t.Errorf("the index changed:\n%s", diffLines(want, got))
	}
	t.Setenv(UpdateEnv, "")
	CheckGoldenMasters(t, linkProvider(t, ""))
}

func TestWhichFilesHoldAnEvent(t *testing.T) {
	index := goldenIndex{States: []goldenState{{Slug: "a-desk", Operations: []goldenOperation{{OperationID: "open"}}}}}
	for file, want := range map[string]bool{
		"a-desk/open.DeskOpened.json": true, "a-desk/open.DeskOpened.2.json": true, "events/closing.DeskClosed.json": true,
		"a-desk/open.json": false, "a-desk/close.DeskClosed.json": false, "other/open.DeskOpened.json": false, "golden-masters/a-desk/open.X.json": false,
	} {
		if index.holdsEvent(file) != want {
			t.Errorf("%s: want %v", file, want)
		}
	}
	index.States[0].Slug = "events"
	if index.holdsEvent("events/old.json") {
		t.Error("an answer of a state with the slug events is no event")
	}
}

// writeDeskPact writes a consumer's pact of two requests' events and the
// scenario's.
func writeDeskPact(t *testing.T, root string) {
	handle := func(_ context.Context, payload []byte) error {
		if !strings.Contains(string(payload), "subject") && !strings.Contains(string(payload), "contentType") {
			return fmt.Errorf("the listener reads %s", payload)
		}
		return nil
	}
	p := MustReadGoldenMasters(t, os.DirFS(root), "qits-demo-java-service").EventPact(t, "qits-a-goservice",
		GoldenEvent{Event: "Granted", State: "a desk", OperationID: "grant", Consumes: []string{"subject"}, Handle: handle},
		GoldenEvent{Event: "Authorized", State: "a desk", OperationID: "authorize", Consumes: []string{"contentType"}, Handle: handle},
		GoldenEvent{Event: "DeskClosed", Scenario: "closing", Consumes: []string{"subject"}, Handle: handle})
	t.Setenv(UpdateEnv, "true")
	p.Run(t)
	t.Setenv(UpdateEnv, "")
}

func verifyDesk(t *testing.T, shape string) []Execution {
	golden := deskProvider(t, shape)
	return Verify(t, Options{Provider: "qits-demo-java-service", PactDirs: []string{"pacts"}, Required: true, ReportDir: t.TempDir(),
		Golden: golden, Request: provider.VerifyRequest{ProviderBaseURL: golden.BaseURL}})
}

// Verify sends the request the index records as the recording did: the form
// with its media type, the redirect not followed.
func TestAnswersHeldElsewhereAreVerifiedWithTheSameRequest(t *testing.T) {
	if shape := os.Getenv("CHILD_SHAPE"); os.Getenv(childEnv) != "" {
		writeDeskPact(t, deskRepo(t))
		verifyDesk(t, shape)
		return
	}
	writeDeskPact(t, deskRepo(t))
	if ran := verifyDesk(t, ""); len(ran) != 3 {
		t.Fatalf("%d interactions verified", len(ran))
	}
	out, err := runChild(t, "TestAnswersHeldElsewhereAreVerifiedWithTheSameRequest", "CHILD_SHAPE=renamed", DeployedPactsDirEnv+"=")
	for _, want := range []string{"missing the following keys: subject",
		"/qits-a-goservice/Granted_published_by_grant ", "/qits-a-goservice/DeskClosed_published_by_closing "} {
		if err == nil || !strings.Contains(out, want) {
			t.Fatalf("want a failure naming %q:\n%s", want, out)
		}
	}
}

// heldFailures are cases of TestFailuresSayWhatIsWrong.
func init() {
	check := func(change func(root string, o *GoldenOptions), shape string) func(t *testing.T) {
		return func(t *testing.T) {
			root := deskRepo(t)
			o := deskProvider(t, shape)
			change(root, &o)
			CheckGoldenMasters(t, o)
		}
	}
	same := func(string, *GoldenOptions) {}
	for name, f := range map[string]failure{
		"held: a module's masters": {check(func(root string, o *GoldenOptions) { o.Dir, o.FS = "", os.DirFS(root) }, ""),
			"GoldenOptions.AnswersHeldElsewhere is for the golden masters this provider records itself"},
		"held: another status":       {check(same, "refused"), "answered 403, the golden master records 200"},
		"held: a payload that moved": {check(same, "renamed"), "grant.Granted.json is stale"},
		"held: a stale event file": {check(func(root string, _ *GoldenOptions) {
			_ = os.WriteFile(filepath.Join(root, "golden-masters", "a-desk", "open.Gone.json"), []byte("{}"), 0o644)
		}, ""), "open.Gone.json is a golden master no interaction of the index records"},
		"held: without the option": {check(func(_ string, o *GoldenOptions) { o.AnswersHeldElsewhere = false }, ""),
			"the state \"a desk\" returns the params"},
		"golden: a body that is no base64": {func(t *testing.T) {
			goldenCheck(t, oneOperation(`{"operationId":"a","method":"PUT","path":"/a","bodyBase64":"!!","status":204}`), nil, http.NotFound)
		}, "bodyBase64: illegal base64"},
	} {
		failures[name] = f
	}
}
