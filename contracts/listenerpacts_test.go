package contracts

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// busCode declares its listeners' names in every way the guard reads, and in
// some it cannot.
const busCode = `package bus

import (
	es "example.test/qits-eventstream-golib"
	"example.test/qits-demo-service/internal/certificate"
)

const nameBuilt = "BuildSuccessful"

var watched = []string{"RepositoryRenamed", nameBuilt}

func Listeners() []es.Listener {
	return []es.Listener{
		{ConsumerID: "builds", Names: []string{nameBuilt, "BuildFailed"}},
		{ConsumerID: "renames", Names: watched},
		{ConsumerID: "certs", Names: certificate.Events},
		{ConsumerID: "computed", Names: names()},
		{ConsumerID: "every", Names: []string{"*"}},
		{ConsumerID: "bare"},
	}
}

func names() []string { return append([]string(nil), watched...) }
`

func busRepo(t *testing.T) string {
	return fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease, "internal/bus/bus.go": busCode})
}

func TestScanListenersReadsTheNamesItCan(t *testing.T) {
	sites, err := ScanListeners(busRepo(t))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range sites {
		got = append(got, fmt.Sprintf("%s %v %v %q", s.ConsumerID, s.NamesKnown, s.Names, s.Problem))
	}
	want := []string{
		`builds true [BuildSuccessful BuildFailed] ""`,
		`renames true [RepositoryRenamed BuildSuccessful] ""`,
		`certs false [] ""`,
		`computed false [] ""`,
		`every true [*] ""`,
		`bare false [] ""`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sites:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// busListeners are the listeners as a test passes them; change edits them.
func busListeners(change func(map[string][]string)) EventsCalls {
	names := map[string][]string{
		"builds":   {"BuildFailed", "BuildSuccessful"},
		"renames":  {"BuildSuccessful", "RepositoryRenamed", "RepositoryRenamed"},
		"certs":    {"CertificateIssued", "CertificateExpiring"},
		"computed": {"X"},
		"every":    {"*"},
		"bare":     nil,
	}
	if change != nil {
		change(names)
	}
	var ls []CatchUpListener
	for _, id := range sortedKeys(names) {
		ls = append(ls, CatchUpListener{ConsumerID: id, Names: names[id]})
	}
	return withListeners(ls...)
}

// busGuard guards busRepo with two messages bound to listeners, one of a
// listener not bound to it, and the computed listener excluded.
func busGuard(t *testing.T, calls EventsCalls, excluded map[string]string) {
	messages := ConsumerPact{Consumer: "qits-demo-service", Provider: "qits-events-service", Messages: []Message{
		{Event: "BuildFailed", OperationID: "fail", Listener: "builds"},
		{Event: "CertificateIssued", Scenario: "issuance", Listener: "certs"},
		{Event: "BuildSuccessful", OperationID: "succeed"}, // bound to no listener
	}}
	Guard(t, GuardOptions{Pacts: []ConsumerPact{EventsPact(t, eventsMasters, calls), messages}, Excluded: excluded})
}

var busExcluded = map[string]string{"listener:computed": "its names are built at run time"}

const busListing = `{
  "formatVersion": 1,
  "repository": "qits-demo-service",
  "listeners": [
    {
      "consumerId": "bare",
      "position": "internal/bus/bus.go:19",
      "names": [],
      "namesKnown": true,
      "missing": [],
      "wildcard": false,
      "excluded": ""
    },
    {
      "consumerId": "builds",
      "position": "internal/bus/bus.go:14",
      "names": [
        "BuildFailed",
        "BuildSuccessful"
      ],
      "namesKnown": true,
      "missing": [
        "BuildSuccessful"
      ],
      "wildcard": false,
      "excluded": ""
    },
    {
      "consumerId": "certs",
      "position": "internal/bus/bus.go:16",
      "names": [
        "CertificateExpiring",
        "CertificateIssued"
      ],
      "namesKnown": true,
      "missing": [
        "CertificateExpiring"
      ],
      "wildcard": false,
      "excluded": ""
    },
    {
      "consumerId": "computed",
      "position": "internal/bus/bus.go:17",
      "names": [
        "X"
      ],
      "namesKnown": true,
      "missing": [],
      "wildcard": false,
      "excluded": "its names are built at run time"
    },
    {
      "consumerId": "every",
      "position": "internal/bus/bus.go:18",
      "names": [
        "*"
      ],
      "namesKnown": true,
      "missing": [],
      "wildcard": true,
      "excluded": ""
    },
    {
      "consumerId": "renames",
      "position": "internal/bus/bus.go:15",
      "names": [
        "BuildSuccessful",
        "RepositoryRenamed"
      ],
      "namesKnown": true,
      "missing": [
        "BuildSuccessful",
        "RepositoryRenamed"
      ],
      "wildcard": false,
      "excluded": ""
    }
  ]
}
`

// The listing never fails: the names without a message pact are logged and
// written to the report, and the test passes.
func TestGuardListsTheNamesNoMessagePactIsBoundTo(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		busRepo(t)
		busGuard(t, busListeners(nil), busExcluded)
		return
	}
	// The child first: it starts where the parent is, and fakeRepo moves it.
	out, err := runChild(t, "TestGuardListsTheNamesNoMessagePactIsBoundTo")
	if err != nil {
		t.Fatalf("the listing failed the test:\n%s", out)
	}
	for _, want := range []string{
		"the listener builds subscribes to BuildSuccessful, and no message pact is bound to it (GoldenEvent.Listener); exclude listener:builds with a reason if none can be",
		"the listener certs subscribes to CertificateExpiring, and no message pact",
		"the listener renames subscribes to BuildSuccessful, and no message pact",
		"the listener renames subscribes to RepositoryRenamed, and no message pact",
		`the listener every takes every event ("*"): its message pacts cannot be listed`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the guard did not log %q:\n%s", want, out)
		}
	}
	for _, not := range []string{"listener builds subscribes to BuildFailed", "listener computed", "listener bare", "certs subscribes to CertificateIssued"} {
		if strings.Contains(out, not) {
			t.Errorf("the guard logged %q:\n%s", not, out)
		}
	}
	root := busRepo(t)
	busGuard(t, busListeners(nil), busExcluded)
	if got := readFile(t, root, ListenerPactsFile); got != busListing {
		t.Errorf("the listing:\n%s", diffLines(busListing, got))
	}
}

// A repository with no listener gets an empty listing, and an exclusion of a
// listener never reaches the excluded-calls report.
func TestTheListingOfARepositoryWithoutListeners(t *testing.T) {
	root := fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease})
	Guard(t, GuardOptions{})
	want := "{\n  \"formatVersion\": 1,\n  \"repository\": \"qits-demo-service\",\n  \"listeners\": []\n}\n"
	if got := readFile(t, root, ListenerPactsFile); got != want {
		t.Errorf("the listing:\n%s", diffLines(want, got))
	}
	r := buildExcludedReport("qits-demo-service", map[string]string{"listener:x": "why", "internal/probe.Ping": "why"}, nil, nil, callPositions{})
	if len(r.Excluded) != 1 || r.Excluded[0].Name != "internal/probe.Ping" {
		t.Fatalf("the excluded-calls report holds %+v", r.Excluded)
	}
}

func TestGuardHoldsTheListenersNamesToTheCode(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		busRepo(t)
		excluded := busExcluded
		calls := busListeners(func(names map[string][]string) {
			switch os.Getenv("CHILD_CASE") {
			case "mismatch":
				names["builds"] = []string{"BuildSuccessful"}
				names["renames"] = []string{"RepositoryRenamed", "BuildSuccessful", "RepositoryDeleted"}
				names["certs"] = []string{"AnythingAtAll"} // the code's cannot be read
			case "exclusions":
				excluded = map[string]string{"listener:ghost": "gone", "listener:computed": " "}
			}
		})
		busGuard(t, calls, excluded)
		return
	}
	name := "TestGuardHoldsTheListenersNamesToTheCode"
	out, err := runChild(t, name, "CHILD_CASE=mismatch")
	for _, want := range []string{
		"bus.go:14:3 declares the durable listener builds with the names [BuildFailed BuildSuccessful], and the test passes it [BuildSuccessful] in EventsCalls.Listeners",
		"declares the durable listener renames with the names [BuildSuccessful RepositoryRenamed], and the test passes it [BuildSuccessful RepositoryDeleted RepositoryRenamed]",
	} {
		if err == nil || !strings.Contains(out, want) {
			t.Errorf("the guard did not say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "listener certs with the names") || strings.Contains(out, "listener computed with the names") {
		t.Errorf("the guard compared names it cannot read:\n%s", out)
	}
	out, err = runChild(t, name, "CHILD_CASE=exclusions")
	for _, want := range []string{
		"GuardOptions.Excluded names listener:ghost, and the code declares no durable listener ghost",
		"the exclusion of listener:computed has no reason",
	} {
		if err == nil || !strings.Contains(out, want) {
			t.Errorf("the guard did not say %q:\n%s", want, out)
		}
	}
}

// Merge joins the listeners' names into a map of its own.
func TestMergeJoinsTheListenersNames(t *testing.T) {
	busRepo(t)
	first := ConsumerPact{Consumer: "c", Provider: "p", ListenerNames: map[string][]string{"a": {"X"}}}
	second := ConsumerPact{Consumer: "c", Provider: "p", ListenerNames: map[string][]string{"a": {"Y", "X"}, "b": {"Z"}}}
	merged := Merge(t, first, second)
	if got := fmt.Sprint(merged[0].ListenerNames); got != "map[a:[X Y] b:[Z]]" {
		t.Fatalf("merged %s", got)
	}
	merged[0].ListenerNames["a"][0] = "changed"
	if first.ListenerNames["a"][0] != "X" {
		t.Fatal("the merged names alias the first pact's")
	}
	if Merge(t, ConsumerPact{Consumer: "c", Provider: "p"})[0].ListenerNames != nil {
		t.Fatal("a pact without names gained them")
	}
	if got := fmt.Sprint(EventsPact(t, eventsMasters, busListeners(nil)).ListenerNames); got !=
		"map[bare:[] builds:[BuildFailed BuildSuccessful] certs:[CertificateExpiring CertificateIssued] computed:[X] every:[*] renames:[BuildSuccessful RepositoryRenamed]]" {
		t.Fatalf("EventsPact's names %s", got)
	}
}
