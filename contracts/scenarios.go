package contracts

import (
	"context"
	"path"
	"sort"
	"testing"
)

// Event scenarios (qits-5156): the events a provider publishes off any request
// (a release step, a certificate's issuance, a deployer's loop) are recorded by
// a scenario of its own, so a consumer can build its message pact of them as it
// does of the events a request publishes.

// EventScenario is one recording of events no request publishes.
type EventScenario struct {
	// Name names the scenario: its files (events/<Name>.<Event>.json), its
	// entry in the index, and the provider state of a consumer's pact
	// (ScenarioState). Spelled as an event's name may be: letters, digits, '_',
	// '.' and '-', a letter or digit first; unique among the scenarios.
	Name string
	// Run drives the service's own publishing code, as high up as a test can
	// drive it (the release step, the issuer, one round of the loop), never a
	// payload built by hand: the events it publishes, through the bus
	// GoldenOptions.PublishedEvents drains, are what is recorded and, in
	// Verify, what a consumer's pact is held to. An error fails the test.
	Run func(ctx context.Context) error
}

// scenarioDir is where the payloads of the scenarios are, in the
// golden-masters directory.
const scenarioDir = "events"

// scenarioStatePrefix starts the provider state of a scenario's message.
const scenarioStatePrefix = "scenario "

// ScenarioState is the provider state of a message built from the scenario
// name: "scenario <name>". Verify needs no state handler for it; it runs the
// scenario.
func ScenarioState(name string) string { return scenarioStatePrefix + name }

// goldenScenario is one scenario in the index: its name and the events it
// published, as an operation's "events".
type goldenScenario struct {
	Name   string        `json:"name"`
	Events []goldenEvent `json:"events"`
}

// object is s as the index holds it.
func (s goldenScenario) object() *object {
	events := make([]any, len(s.Events))
	for i, e := range s.Events {
		events[i] = e.object()
	}
	o := newObject()
	o.set("name", s.Name)
	o.set("events", events)
	return o
}

// validScenarios fails t on a scenario that cannot be recorded, and returns the
// scenarios sorted by name.
func validScenarios(t *testing.T, opts GoldenOptions) []EventScenario {
	t.Helper()
	if len(opts.Scenarios) == 0 {
		return nil
	}
	if opts.PublishedEvents == nil {
		t.Fatal("contracts: GoldenOptions.Scenarios record the events a scenario publishes; set GoldenOptions.PublishedEvents")
	}
	seen := map[string]bool{}
	for _, s := range opts.Scenarios {
		if !eventFileName.MatchString(s.Name) {
			t.Fatalf("contracts: the scenario %q cannot name a golden master: letters, digits, '_', '.' and '-', a letter or digit first", s.Name)
		}
		if seen[s.Name] {
			t.Fatalf("contracts: two scenarios are named %s", s.Name)
		}
		seen[s.Name] = true
		if s.Run == nil {
			t.Fatalf("contracts: the scenario %s has no Run", s.Name)
		}
	}
	sorted := append([]EventScenario(nil), opts.Scenarios...)
	sort.Slice(sorted, func(a, b int) bool { return sorted[a].Name < sorted[b].Name })
	return sorted
}

// checkScenarios runs every scenario of opts, each in a subtest
// "scenario/<name>", and records what it published as recordEvents records a
// request's events, in events/<scenario>.<Event>[.<n>].json. It names the
// files in named, and returns the scenarios as the index is to record them,
// sorted by name. A scenario the options declare and the index does not
// record, or the other way round, makes the index stale; with FS (read-only)
// a declared one the index does not record fails, and one only the index
// records is logged, as an operation left out is.
func checkScenarios(t *testing.T, opts GoldenOptions, src goldenSource, index goldenIndex, named map[string]bool) []goldenScenario {
	t.Helper()
	declared := validScenarios(t, opts)
	if len(declared) > 0 {
		for _, s := range index.States {
			if s.Slug == scenarioDir {
				t.Fatalf("contracts: the state %q has the slug %s, the directory of the scenarios' payloads; rename it", s.Name, scenarioDir)
			}
		}
	}
	recorded := map[string]goldenScenario{}
	for _, s := range index.Scenarios {
		recorded[s.Name] = s
	}
	readOnly := src.fsys != nil
	// Under the update the index is rewritten; before payloads are recorded
	// at all, it fails as stale once, for everything.
	judged := !Updating() && index.PayloadsRecorded
	isDeclared := map[string]bool{}
	var out []goldenScenario
	for _, s := range declared {
		isDeclared[s.Name] = true
		in, inIndex := recorded[s.Name]
		switch {
		case !inIndex && readOnly:
			t.Errorf("contracts: GoldenOptions.Scenarios declares the scenario %s, which the golden masters (read-only here) do not record", s.Name)
			continue
		case !inIndex && judged:
			t.Errorf("contracts: index.json is stale: GoldenOptions.Scenarios declares the scenario %s, which it does not record; run with %s=true and review the diff", s.Name, UpdateEnv)
		}
		var events []goldenEvent
		ran := false
		t.Run("scenario/"+s.Name, func(t *testing.T) {
			opts.PublishedEvents() // what came before
			err := s.Run(t.Context())
			published := opts.PublishedEvents()
			if err != nil {
				t.Fatalf("contracts: the scenario %s failed: %v", s.Name, err)
			}
			what := "the scenario " + s.Name
			events = recordPayloads(t, src, index.PayloadsRecorded || readOnly, what, path.Join(scenarioDir, s.Name), in.Events, inIndex, newFreezer(), published)
			ran = true
		})
		if !ran {
			events = in.Events // what the index records, kept
		}
		for _, e := range events {
			named[e.File] = true
		}
		out = append(out, goldenScenario{Name: s.Name, Events: events})
	}
	for _, s := range index.Scenarios {
		if isDeclared[s.Name] {
			continue
		}
		switch {
		case readOnly:
			t.Logf("contracts: the golden masters record the scenario %s, which GoldenOptions.Scenarios do not declare: not run", s.Name)
		case !Updating():
			t.Errorf("contracts: index.json is stale: it records the scenario %s, which GoldenOptions.Scenarios no longer declare; run with %s=true and review the diff", s.Name, UpdateEnv)
		}
	}
	return out
}
