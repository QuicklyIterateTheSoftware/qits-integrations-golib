package contracts

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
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

// busExcluded lets through what busGuard's messages leave open: whole
// listeners, and single events of the others.
var busExcluded = map[string]string{
	"listener:bare":                      "its names are set by the operator",
	"listener:computed":                  "its names are built at run time",
	"listener:every":                     "it stores every event as it comes",
	"listener:builds/BuildSuccessful":    "no provider records it yet",
	"listener:certs/CertificateExpiring": "no provider records it yet",
	"listener:renames/BuildSuccessful":   "no provider records it yet",
	"listener:renames/RepositoryRenamed": "no provider records it yet",
}

// busExcept is busExcluded without the keys.
func busExcept(keys ...string) map[string]string {
	out := maps.Clone(busExcluded)
	for _, k := range keys {
		delete(out, k)
	}
	return out
}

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
      "excluded": "its names are set by the operator"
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
      "excluded": "it stores every event as it comes"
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

// An exclusion with a reason lets a listener, or one event of it, pass. The
// listing still names an event excluded on its own as missing.
func TestAnExclusionLetsAListenerWithoutAMessagePactPass(t *testing.T) {
	root := busRepo(t)
	busGuard(t, busListeners(nil), busExcluded)
	if got := readFile(t, root, ListenerPactsFile); got != busListing {
		t.Errorf("the listing:\n%s", diffLines(busListing, got))
	}
}

// guardErrors are the errors a child's Guard reported, without their
// "file:line: contracts: ".
func guardErrors(out string) []string {
	var errs []string
	for _, line := range strings.Split(out, "\n") {
		if _, e, ok := strings.Cut(line, ": contracts: "); ok {
			errs = append(errs, e)
		}
	}
	return errs
}

// messageErrors are the cases of TestGuardFailsOnAListenerEventWithoutAMessagePact:
// what the test passes, and every error Guard answers, whole.
var messageErrors = map[string]struct {
	calls    func(map[string][]string)
	excluded map[string]string
	want     []string
}{
	"an event no message is bound to": {
		excluded: busExcept("listener:builds/BuildSuccessful"),
		want: []string{`internal/bus/bus.go:14 declares the durable listener builds, which subscribes to BuildSuccessful, and no message pact is bound to it; ` +
			`build one with GoldenMasters.EventPact from the golden masters of the service that publishes it (GoldenEvent{Event: "BuildSuccessful", Listener: "builds", ...}) and pass it in GuardOptions.Pacts, ` +
			`or exclude the event: GuardOptions.Excluded["listener:builds/BuildSuccessful"] = "<reason>" ("listener:builds" excludes every event of the listener)`},
	},
	"each event of a listener on its own": {
		excluded: busExcept("listener:renames/BuildSuccessful", "listener:renames/RepositoryRenamed"),
		want: []string{
			`internal/bus/bus.go:15 declares the durable listener renames, which subscribes to BuildSuccessful, and no message pact is bound to it; ` +
				`build one with GoldenMasters.EventPact from the golden masters of the service that publishes it (GoldenEvent{Event: "BuildSuccessful", Listener: "renames", ...}) and pass it in GuardOptions.Pacts, ` +
				`or exclude the event: GuardOptions.Excluded["listener:renames/BuildSuccessful"] = "<reason>" ("listener:renames" excludes every event of the listener)`,
			`internal/bus/bus.go:15 declares the durable listener renames, which subscribes to RepositoryRenamed, and no message pact is bound to it; ` +
				`build one with GoldenMasters.EventPact from the golden masters of the service that publishes it (GoldenEvent{Event: "RepositoryRenamed", Listener: "renames", ...}) and pass it in GuardOptions.Pacts, ` +
				`or exclude the event: GuardOptions.Excluded["listener:renames/RepositoryRenamed"] = "<reason>" ("listener:renames" excludes every event of the listener)`,
		},
	},
	"names only the test tells": {
		excluded: busExcept("listener:computed"),
		want: []string{`internal/bus/bus.go:17 declares the durable listener computed, which subscribes to X, and no message pact is bound to it; ` +
			`build one with GoldenMasters.EventPact from the golden masters of the service that publishes it (GoldenEvent{Event: "X", Listener: "computed", ...}) and pass it in GuardOptions.Pacts, ` +
			`or exclude the event: GuardOptions.Excluded["listener:computed/X"] = "<reason>" ("listener:computed" excludes every event of the listener)`},
	},
	"names nobody tells": {
		calls:    func(names map[string][]string) { names["computed"] = nil },
		excluded: busExcept("listener:computed"),
		want: []string{`internal/bus/bus.go:17 declares the durable listener computed, and neither the code nor the test tells which events it subscribes to, so the guard cannot hold them to message pacts; ` +
			`write its Names as a []string{...} of strings and constants of its package, or pass them in EventsCalls.Listeners (CatchUpListener.Names), or exclude the listener: GuardOptions.Excluded["listener:computed"] = "<reason>"`},
	},
	"every event": {
		excluded: busExcept("listener:every"),
		want: []string{`internal/bus/bus.go:18 declares the durable listener every, which takes every event ("*"), so its message pacts cannot be listed; ` +
			`subscribe to the events it reads by name, or exclude the listener: GuardOptions.Excluded["listener:every"] = "<reason>"`},
	},
	"an exclusion of an event the listener does not subscribe to": {
		excluded: with(busExcluded, "listener:builds/BuildCancelled", "gone"),
		want:     []string{`GuardOptions.Excluded names listener:builds/BuildCancelled, and the durable listener builds (internal/bus/bus.go:14) does not subscribe to BuildCancelled, only to [BuildFailed BuildSuccessful]`},
	},
	"an exclusion of an event of no listener": {
		excluded: with(busExcluded, "listener:ghost/BuildFailed", "gone"),
		want:     []string{`GuardOptions.Excluded names listener:ghost/BuildFailed, and the code declares no durable listener ghost`},
	},
	"an exclusion of an event without a reason": {
		excluded: with(busExcluded, "listener:builds/BuildSuccessful", " "),
		want:     []string{`the exclusion of listener:builds/BuildSuccessful has no reason`},
	},
}

func with(excluded map[string]string, key, reason string) map[string]string {
	out := maps.Clone(excluded)
	out[key] = reason
	return out
}

func TestGuardFailsOnAListenerEventWithoutAMessagePact(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		c := messageErrors[os.Getenv("CHILD_CASE")]
		root := busRepo(t)
		busGuard(t, busListeners(c.calls), c.excluded)
		if err := os.WriteFile(os.Getenv("CHILD_LISTING"), []byte(readFile(t, root, ListenerPactsFile)), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, name := range sortedKeys(messageErrors) {
		t.Run(name, func(t *testing.T) {
			listing := filepath.Join(t.TempDir(), "listing.json")
			out, err := runChild(t, "TestGuardFailsOnAListenerEventWithoutAMessagePact", "CHILD_CASE="+name, "CHILD_LISTING="+listing)
			if err == nil {
				t.Errorf("the guard passed:\n%s", out)
			}
			if got, want := strings.Join(guardErrors(out), "\n"), strings.Join(messageErrors[name].want, "\n"); got != want {
				t.Errorf("the guard said:\n%s\nwant:\n%s\n\n%s", got, want, out)
			}
			// A failing run leaves the listing too.
			if raw, err := os.ReadFile(listing); err != nil || !strings.Contains(string(raw), `"consumerId": "renames"`) {
				t.Errorf("the listing is %s, %v", raw, err)
			}
		})
	}
}

// A ConsumerID may hold a slash: a declared listener's whole name comes before
// "<ConsumerID>/<Event>".
func TestAnExclusionOfAListenerWithASlashInItsName(t *testing.T) {
	fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease, "internal/bus/bus.go": `package bus

import es "example.test/qits-eventstream-golib"

func Listeners() []es.Listener {
	return []es.Listener{
		{ConsumerID: "demo/all", Names: []string{"A", "B"}},
		{ConsumerID: "demo/one", Names: []string{"A"}},
	}
}
`})
	Guard(t, GuardOptions{
		Pacts: []ConsumerPact{EventsPact(t, eventsMasters, withListeners(
			CatchUpListener{ConsumerID: "demo/all", Names: []string{"A", "B"}}, CatchUpListener{ConsumerID: "demo/one", Names: []string{"A"}}))},
		Excluded: map[string]string{"listener:demo/all": "why", "listener:demo/one/A": "why"},
	})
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
