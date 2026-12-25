package contracts

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The catch-up reads as qits-eventstream-golib makes them: plain requests
// that send its queries. The library's own probes are tested where they live.
var fakeCatchUpCalls = func() EventsCalls {
	c := fakeEventsCalls
	c.PageSize = 200
	c.Newest = func(ctx context.Context, cl *http.Client, base string, names []string) (bool, error) {
		n, _, err := readEvents(ctx, cl, base, names, url.Values{"limit": {"1"}})
		return n > 0, err
	}
	c.After = func(ctx context.Context, cl *http.Client, base string, names []string) (int, bool, error) {
		return readEvents(ctx, cl, base, names, url.Values{"limit": {"200"}, "order": {"stored"}})
	}
	return c
}()

func readEvents(ctx context.Context, cl *http.Client, base string, names []string, q url.Values) (int, bool, error) {
	if len(names) > 0 && names[0] != "*" {
		q.Set("name", strings.Join(names, ","))
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", base+"/events/api/events?"+q.Encode(), nil)
	res, err := cl.Do(req)
	if err != nil {
		return 0, false, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return 0, false, fmt.Errorf("status %d", res.StatusCode)
	}
	var p struct {
		Events     []map[string]any
		NextCursor *string
	}
	if err := json.NewDecoder(res.Body).Decode(&p); err != nil {
		return 0, false, err
	}
	return len(p.Events), p.NextCursor == nil, nil
}

func TestEventsPactHoldsTheCatchUpReads(t *testing.T) {
	root := fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease})
	t.Setenv(UpdateEnv, "true")
	calls := fakeCatchUpCalls
	calls.Listeners = []CatchUpListener{
		{ConsumerID: "release-facts", Names: []string{"SCMRelease", "BuildSuccessful", "SCMRelease"}},
		{ConsumerID: "everything", Names: []string{"*"}, ReplayFromEpoch: true},
		{ConsumerID: "nothing"},
	}
	p := EventsPact(t, eventsMasters, calls)
	var got []string
	for _, r := range p.Rows {
		got = append(got, r.Description()+" ["+r.State+"]")
	}
	want := []string{
		"eventstream.Bus.Publish: publishEvent (a new id) [no event with the given id]",
		"eventstream.Bus.Publish: publishEvent (a reused id) [an event with the given id]",
		"eventstream.Bus.initialize(release-facts): listEvents (2 names) [no events]",
		"eventstream.Bus.CatchUp(release-facts): listEvents (2 names) [no events]",
		"eventstream.Bus.CatchUp(everything): listEvents (every name) [a few recent events]",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	p.Run(t)
	if t.Failed() {
		return
	}
	raw, err := os.ReadFile(filepath.Join(root, PactsDir, "qits-demo-service_qits-eventstream-golib_qits-events-service.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pact struct {
		Interactions []struct {
			Description    string
			ProviderStates []struct {
				Name   string
				Params map[string]string
			}
			Request struct {
				Path  string
				Query map[string][]string
			}
			Comments struct{ References map[string]map[string]string }
		}
	}
	if err := json.Unmarshal(raw, &pact); err != nil {
		t.Fatal(err)
	}
	queries := map[string]string{}
	for _, i := range pact.Interactions {
		queries[i.Description] = fmt.Sprint(i.Request.Query)
		if strings.HasPrefix(i.Description, "eventstream.Bus.CatchUp(everything)") {
			if i.ProviderStates[0].Params["ticketEventId"] == "" || i.Comments.References["qits-trigger"]["kind"] != "schedule" {
				t.Errorf("the every-name page lacks its state params or schedule trigger: %+v", i)
			}
		}
	}
	for d, q := range map[string]string{
		"eventstream.Bus.initialize(release-facts): listEvents (2 names)": "map[limit:[1] name:[BuildSuccessful,SCMRelease]]",
		"eventstream.Bus.CatchUp(release-facts): listEvents (2 names)":    "map[limit:[200] name:[BuildSuccessful,SCMRelease] order:[stored]]",
		"eventstream.Bus.CatchUp(everything): listEvents (every name)":    "map[limit:[200] order:[stored]]",
	} {
		if queries[d] != q {
			t.Errorf("%s sends %s, want %s", d, queries[d], q)
		}
	}
}

func TestEventsPactRefusesListenersWithoutTheirCalls(t *testing.T) {
	for name, calls := range map[string]EventsCalls{
		"no reads": {Listeners: []CatchUpListener{{ConsumerID: "a", Names: []string{"X"}}}},
		"no id":    withListeners(CatchUpListener{Names: []string{"X"}}),
		"twice":    withListeners(CatchUpListener{ConsumerID: "a"}, CatchUpListener{ConsumerID: "a"}),
	} {
		if _, err := catchUpRows(MustReadGoldenMasters(t, eventsMasters, "qits-events-service"), calls); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func withListeners(ls ...CatchUpListener) EventsCalls {
	c := fakeCatchUpCalls
	c.Listeners = ls
	return c
}

const listenerCode = `package client

import es "example.test/qits-eventstream-golib"

const auditConsumer = "audit"

func Start() {
	_, _ = es.New(es.Options{Listeners: []es.Listener{{ConsumerID: "facts", Names: []string{"SCMRelease"}}, audit()}})
}

func audit() es.Listener {
	return es.Listener{ConsumerID: auditConsumer, Names: []string{"*"}}
}
`

func TestScanListenersReadsTheConsumerIDs(t *testing.T) {
	root := fakeRepo(t, map[string]string{
		"internal/client/client.go": listenerCode,
		"internal/other/other.go": "package other\n\nimport \"example.test/qits-eventstream-golib\"\n\n" +
			"var id = \"x\"\n\nvar L = eventstream.Listener{ConsumerID: id}\n",
		"internal/client/client_test.go": "package client\n\nimport (\n\t\"testing\"\n\tes \"example.test/qits-eventstream-golib\"\n)\n\n" +
			"var _ = es.Listener{ConsumerID: \"test-only\"}\n\nfunc TestX(*testing.T) {}\n",
	})
	sites, err := ScanListeners(root)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range sites {
		got = append(got, s.ConsumerID+"|"+s.Problem)
	}
	want := "facts|,audit|,|its ConsumerID id is not a string constant of its package"
	if strings.Join(got, ",") != want {
		t.Fatalf("listeners = %s\nwant %s", strings.Join(got, ","), want)
	}
}

func childListenerGuard(t *testing.T) {
	fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease, "internal/client/client.go": listenerCode})
	calls := fakeEventsCalls
	var messages ConsumerPact
	var excluded map[string]string
	switch os.Getenv("CHILD_CASE") {
	case "one":
		calls = withListeners(CatchUpListener{ConsumerID: "facts", Names: []string{"SCMRelease"}},
			CatchUpListener{ConsumerID: "gone", Names: []string{"X"}})
	case "all":
		calls = withListeners(CatchUpListener{ConsumerID: "facts", Names: []string{"SCMRelease"}},
			CatchUpListener{ConsumerID: "audit", Names: []string{"*"}})
		messages = ConsumerPact{Consumer: "qits-demo-service", Provider: "qits-events-service", Messages: []Message{
			{Event: "SCMRelease", Scenario: "release", Listener: "facts"}}}
		excluded = map[string]string{"listener:audit": "it stores every event as it comes"}
	}
	pacts := []ConsumerPact{EventsPact(t, eventsMasters, calls)}
	if messages.Consumer != "" {
		pacts = append(pacts, messages)
	}
	Guard(t, GuardOptions{Pacts: pacts, Excluded: excluded})
}

func TestGuardWantsTheCatchUpReadsOfEveryListener(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		childListenerGuard(t)
		return
	}
	name := "TestGuardWantsTheCatchUpReadsOfEveryListener"
	out, err := runChild(t, name)
	for _, want := range []string{
		"uses eventstream.Listener, which calls qits-events-service listEvents, and no pact holds that operation",
		"declares the durable listener facts, and no pact holds its catch-up reads",
		"declares the durable listener audit, and no pact holds its catch-up reads",
	} {
		if err == nil || !strings.Contains(out, want) {
			t.Errorf("the guard did not say %q:\n%s", want, out)
		}
	}
	out, err = runChild(t, name, "CHILD_CASE=one")
	for _, want := range []string{
		"declares the durable listener audit, and no pact holds its catch-up reads",
		"a pact holds the catch-up reads of the listener gone, which the code does not declare",
	} {
		if err == nil || !strings.Contains(out, want) {
			t.Errorf("with one listener pacted, the guard did not say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "listener facts, and no pact") {
		t.Errorf("the guard named the pacted listener facts:\n%s", out)
	}
	if out, err := runChild(t, name, "CHILD_CASE=all"); err != nil {
		t.Fatalf("the guard failed with every listener pacted:\n%s", out)
	}
}
