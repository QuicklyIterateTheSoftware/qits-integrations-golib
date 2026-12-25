package contracts

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"testing"

	"github.com/pact-foundation/pact-go/v2/message"
	messagev4 "github.com/pact-foundation/pact-go/v2/message/v4"
	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"
)

// The payloads of published events (qits-5152): a provider's golden masters
// record them beside its answers (GoldenOptions.PublishedEvents), a consumer
// builds its message pact from the recording (GoldenMasters.EventPact), and the
// provider's Verify replays the recorded operation and holds the payload its
// own code published to that pact (Options.Golden).

// PublishedEvent is one event a request published.
type PublishedEvent struct {
	// Name is the event's name, as a listener subscribes to it.
	Name string
	// Payload is the event's own fields as the service's code handed them to
	// its bus (eventstream.Event.Payload). It is read as the bus sends it:
	// canonical JSON, keys sorted, null members left out, nil as {}.
	Payload any
}

// payloadWindow is GoldenOptions.PublishedEvents as a PublishWindow; it keeps
// the events of the window it closed last.
type payloadWindow struct {
	drain  func() []PublishedEvent
	events []PublishedEvent
}

func (w *payloadWindow) Start() { w.drain() }
func (w *payloadWindow) Stop() []string {
	w.events = w.drain()
	names := make([]string, len(w.events))
	for i, e := range w.events {
		names[i] = e.Name
	}
	return names
}

// goldenEvent is one published event in the index: its name, the file holding
// its payload, and the paths of the frozen values in it.
type goldenEvent struct {
	Name   string       `json:"name"`
	File   string       `json:"file"`
	Frozen frozenEvents `json:"frozen"`
}

type frozenEvents struct {
	IDs      []string `json:"ids"`
	Instants []string `json:"instants"`
	Strings  []string `json:"strings"`
	Keys     []string `json:"keys"`
}

// object is e as the index holds it.
func (e goldenEvent) object() *object {
	list := func(paths []string) []any {
		out := make([]any, len(paths))
		for i, p := range paths {
			out[i] = p
		}
		return out
	}
	frozen := newObject()
	frozen.set("ids", list(e.Frozen.IDs))
	frozen.set("instants", list(e.Frozen.Instants))
	frozen.set("strings", list(e.Frozen.Strings))
	if len(e.Frozen.Keys) > 0 {
		frozen.set("keys", list(e.Frozen.Keys))
	}
	o := newObject()
	o.set("name", e.Name)
	o.set("file", e.File)
	o.set("frozen", frozen)
	return o
}

// eventPayload is a payload as the bus sends it, read into ordered values.
func eventPayload(payload any) (any, error) {
	if payload == nil {
		return newObject(), nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	v, err := parseJSON(raw)
	if err != nil {
		return nil, err
	}
	return canonicalValue(v), nil
}

// canonicalValue is v with every object's keys sorted and its null members
// left out, as qits-eventstream-golib sends a payload.
func canonicalValue(v any) any {
	switch t := v.(type) {
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = canonicalValue(e)
		}
		return out
	case *object:
		out := newObject()
		for _, k := range sortedStrings(t.keys) {
			if t.vals[k] != nil {
				out.set(k, canonicalValue(t.vals[k]))
			}
		}
		return out
	}
	return v
}

// eventFileName is what an event's name may be, since a file is named by it.
var eventFileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// recordEvents freezes the payloads one request published and holds them to the
// golden masters, or writes them under the update. The events are sorted by
// name, those of one name in the order they were published. The payload of the
// first goes to <state slug>/<operationId>.<Event>.json, of the second to
// <operationId>.<Event>.2.json. The freezer has seen the answer already, so an
// id in both is the same id, and recording events changes no answer's file.
func recordEvents(t *testing.T, src goldenSource, index goldenIndex, state goldenState, op goldenOperation, freeze *freezer, events []PublishedEvent) []goldenEvent {
	what := fmt.Sprintf("%s in the state %q", op.OperationID, state.Name)
	return recordPayloads(t, src, index.PayloadsRecorded, what, path.Join(state.Slug, op.OperationID), op.Events, true, freeze, events)
}

// recordPayloads is recordEvents for what published the events (a request, or
// a scenario): their files are <prefix>.<Event>[.<n>].json, indexed the
// entries the index records for it, and inIndex false when the index records
// none at all (the caller says so once).
func recordPayloads(t *testing.T, src goldenSource, payloadsRecorded bool, what, prefix string, indexed []goldenEvent, inIndex bool, freeze *freezer, events []PublishedEvent) []goldenEvent {
	events = slices.Clone(events)
	sort.SliceStable(events, func(a, b int) bool { return events[a].Name < events[b].Name })
	recorded := []goldenEvent{}
	values := []any{}
	nth := map[string]int{}
	for _, e := range events {
		if !eventFileName.MatchString(e.Name) {
			t.Fatalf("contracts: %s published an event named %q, which cannot name a golden master", what, e.Name)
		}
		payload, err := eventPayload(e.Payload)
		if err != nil {
			t.Fatalf("contracts: %s published %s with a payload that is no JSON: %v", what, e.Name, err)
		}
		frozen, err := freeze.value(payload)
		if err != nil {
			t.Fatalf("contracts: the payload of %s: %v", e.Name, err)
		}
		nth[e.Name]++
		file := prefix + "." + e.Name
		if n := nth[e.Name]; n > 1 {
			file += fmt.Sprintf(".%d", n)
		}
		recorded = append(recorded, goldenEvent{Name: e.Name, File: file + ".json", Frozen: freeze.paths(payload)})
		values = append(values, frozen)
	}
	readOnly := src.fsys != nil
	if !payloadsRecorded && !Updating() {
		return recorded // the index fails as stale, once for all of them
	}
	if inIndex && (readOnly || !Updating()) {
		if want, got := eventEntries(indexed), eventEntries(recorded); want != got {
			t.Errorf("contracts: %s published events the index does not record so (run with %s=true and review the diff).\n%s",
				what, UpdateEnv, diffLines(want, got))
		}
	}
	for i, e := range recorded {
		committed, err := src.read(e.File)
		if readOnly {
			compareReadOnlyAs(t, what, e.File, committed, err, values[i])
			continue
		}
		if err == nil && !Updating() {
			if want, err := parseJSON(committed); err == nil && equalJSON(want, values[i]) {
				continue
			}
		}
		if failure := checkFile(filepath.Join(src.dir, filepath.FromSlash(e.File)), printJSON(values[i])); failure != "" {
			t.Error(failure)
		}
	}
	return recorded
}

// eventEntries are the index's entries of events, printed.
func eventEntries(list []goldenEvent) string {
	out := make([]any, len(list))
	for i, e := range list {
		out[i] = e.object()
	}
	return printJSON(out)
}

// paths are the places in v, not yet frozen, that hold what freezing changes,
// as the index names them: ids where every value is a UUID, instants where
// every value is an instant, strings where another text was frozen in part, keys
// for an object with a frozen member name (its members are at path.*).
func (f *freezer) paths(v any) frozenEvents {
	type seen struct{ ids, instants, others, changed int }
	places := map[string]*seen{}
	order := []string{}
	keys := []string{}
	var walk func(v any, p string)
	walk = func(v any, p string) {
		switch t := v.(type) {
		case string:
			at := places[p]
			if at == nil {
				at = &seen{}
				places[p] = at
				order = append(order, p)
			}
			switch {
			case wholeUUID.MatchString(t):
				at.ids++
			case isInstant(t):
				at.instants++
			default:
				at.others++
				if f.text(t) != t {
					at.changed++
				}
			}
		case []any:
			for _, e := range t {
				walk(e, p+"[*]")
			}
		case *object:
			for _, k := range t.keys {
				child := p + segment(k)
				if f.freezeTokens(k) != k {
					child = p + ".*"
					if !slices.Contains(keys, p) {
						keys = append(keys, p)
					}
				}
				walk(t.vals[k], child)
			}
		}
	}
	walk(v, "$")
	out := frozenEvents{Keys: keys}
	for _, p := range order {
		at := places[p]
		switch {
		case at.ids > 0 && at.instants+at.others == 0:
			out.IDs = append(out.IDs, p)
		case at.instants > 0 && at.ids+at.others == 0:
			out.Instants = append(out.Instants, p)
		case at.ids+at.instants+at.changed > 0:
			out.Strings = append(out.Strings, p)
		}
	}
	return out
}

// --- the consumer -----------------------------------------------------------------------------

// GoldenEvent is one event a consumer listens for, built from a recording:
// which published event, and what the consumer reads of its payload.
type GoldenEvent struct {
	// Event is the event's name.
	Event string
	// State and OperationID name the recorded request that published it.
	State       string
	OperationID string
	// Scenario names the recorded scenario that published it instead
	// (GoldenOptions.Scenarios), for an event no request publishes. Set either
	// Scenario or State and OperationID.
	Scenario string
	// Occurrence is which of the events of that name the request (or the
	// scenario) published, from 1; 0 is the first.
	Occurrence int
	// Listener is the ConsumerID of the durable listener the payload is handed
	// to, binding the message to it (Guard lists a listener's names that no
	// message is bound to). Empty, the message is bound to none, and its
	// interaction is as before.
	Listener string
	// Consumes are the payload paths the consumer reads, and so the only ones
	// the pact binds; spelled as GoldenRow.Consumes. At least one.
	Consumes []string
	// Exact, AnyLength and KeepsElements are as in GoldenRow: Exact binds a list
	// of strings by value (mentions, for a listener that acts on "desk"),
	// KeepsElements hands the listener each recorded element.
	Exact         []string
	AnyLength     []string
	KeepsElements []string
	// Handle gives the payload to the consumer's real listener and returns its
	// error. The payload holds what Consumes names and nothing else, so a
	// listener that reads more fails here.
	Handle func(ctx context.Context, payload []byte) error
}

// Message is one event interaction of a ConsumerPact.
type Message struct {
	// Event is the event's name; State and OperationID the provider's recorded
	// request that publishes it, Occurrence which one of that name, from 1.
	Event       string
	State       string
	Params      map[string]any
	OperationID string
	// Scenario is the provider's recorded scenario that publishes it instead of
	// a request; State is then ScenarioState(Scenario) and OperationID empty.
	Scenario   string
	Occurrence int
	// Listener is the ConsumerID of the listener the payload is handed to; ""
	// for none.
	Listener string
	// Content is the payload the consumer reads, with its matchers.
	Content any
	// Handle gives the payload to the consumer's real listener.
	Handle func(ctx context.Context, payload []byte) error
}

// Description is "<Event> published by <operationId>" (by <scenario> for a
// scenario's), then " (<n>)" for another than the first event of that name,
// then " to <listener>" when the message is bound to a listener:
// "PeerLinked published by link (2) to peer-links".
func (m Message) Description() string {
	by := m.OperationID
	if m.Scenario != "" {
		by = m.Scenario
	}
	d := m.Event + " published by " + by
	if m.Occurrence > 1 {
		d += fmt.Sprintf(" (%d)", m.Occurrence)
	}
	if m.Listener != "" {
		d += " to " + m.Listener
	}
	return d
}

// EventPact is the consumer's message pact of events this provider publishes,
// built from their recordings. It writes the file of the consumer's calls to the
// provider (<consumer>_<provider>.json): join the two with Merge. Every event's
// recording must exist.
func (g *GoldenMasters) EventPact(t *testing.T, consumerName string, events ...GoldenEvent) ConsumerPact {
	t.Helper()
	p := ConsumerPact{Consumer: consumerName, Provider: g.Repository}
	for _, e := range events {
		m, err := g.message(e)
		if err != nil {
			t.Fatal(err)
		}
		p.Messages = append(p.Messages, m)
	}
	return p
}

func (g *GoldenMasters) message(e GoldenEvent) (Message, error) {
	if e.Scenario != "" && (e.State != "" || e.OperationID != "") || e.Scenario == "" && (e.State == "" || e.OperationID == "") {
		return Message{}, fmt.Errorf("contracts: the pact of %s names either a Scenario or a State and an OperationID: %q, %q, %q", e.Event, e.Scenario, e.State, e.OperationID)
	}
	var op Operation
	var events []goldenEvent
	from := e.State + "/" + e.OperationID
	if e.Scenario != "" {
		s, ok := g.scenario(e.Scenario)
		if !ok {
			return Message{}, fmt.Errorf("contracts: needs the scenario %s of %s: %s records no such scenario", e.Scenario, g.Repository, g.Application)
		}
		op = Operation{State: ScenarioState(e.Scenario), Params: map[string]string{}, Query: map[string][]string{}}
		events, from = s.Events, "scenario "+e.Scenario
	} else {
		var err error
		if op, err = g.Operation(e.State, e.OperationID); err != nil {
			return Message{}, err
		}
		events = op.events
	}
	if len(e.Consumes) == 0 || e.Handle == nil {
		return Message{}, fmt.Errorf("contracts: the pact of %s needs Consumes and Handle", e.Event)
	}
	for _, p := range e.Exact {
		if err := exactIsConsumed(p, e.Consumes, e.KeepsElements); err != nil {
			return Message{}, err
		}
	}
	if !g.index.PayloadsRecorded {
		return Message{}, fmt.Errorf("contracts: needs the payload of %s: %s's golden masters record no payloads; the provider sets GoldenOptions.PublishedEvents", e.Event, g.Application)
	}
	occurrence := max(e.Occurrence, 1)
	recorded, ok := nthEvent(events, e.Event, occurrence)
	if !ok {
		return Message{}, fmt.Errorf("contracts: golden master %s records no event %s number %d", from, e.Event, occurrence)
	}
	raw, err := fs.ReadFile(g.fsys, path.Join(g.dir, recorded.File))
	if err != nil {
		return Message{}, fmt.Errorf("contracts: %s's golden master %s cannot be read: %w", g.Application, recorded.File, err)
	}
	payload, err := parseJSON(raw)
	if err != nil {
		return Message{}, fmt.Errorf("contracts: %s's golden master %s is not JSON: %w", g.Application, recorded.File, err)
	}
	// The payload's own frozen paths, not the answer's.
	op.ids, op.instants, op.keys, op.listFilteredTo = frozenSet(recorded.Frozen.IDs), frozenSet(recorded.Frozen.Instants), frozenSet(recorded.Frozen.Keys), ""
	op.strings = frozenSet(recorded.Frozen.Strings)
	content, err := responseBody(op, payload, e.Consumes, e.Exact, e.AnyLength, e.KeepsElements)
	if err != nil {
		return Message{}, fmt.Errorf("contracts: the payload of %s: %w", e.Event, err)
	}
	params := map[string]any{}
	for k, v := range op.Params {
		params[k] = v
	}
	return Message{Event: e.Event, State: op.State, Params: params, OperationID: e.OperationID, Scenario: e.Scenario,
		Occurrence: occurrence, Listener: e.Listener, Content: content, Handle: e.Handle}, nil
}

// scenario is the index's recording of the scenario name.
func (g *GoldenMasters) scenario(name string) (goldenScenario, bool) {
	for _, s := range g.index.Scenarios {
		if s.Name == name {
			return s, true
		}
	}
	return goldenScenario{}, false
}

func frozenSet(paths []string) map[string]bool {
	out := map[string]bool{}
	for _, p := range paths {
		out[p] = true
	}
	return out
}

// nthEvent is the n-th event named name, from 1.
func nthEvent(events []goldenEvent, name string, n int) (goldenEvent, bool) {
	for _, e := range events {
		if e.Name == name {
			if n--; n == 0 {
				return e, true
			}
		}
	}
	return goldenEvent{}, false
}

// runMessage gives one event to the consumer's listener and adds it to the pact
// file in dir, the one the rows are written to.
func (p ConsumerPact) runMessage(t *testing.T, dir string, m Message) {
	pact, err := messagev4.NewAsynchronousPact(messagev4.Config{Consumer: p.Consumer, Provider: p.Provider, PactDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	i := pact.AddAsynchronousMessage()
	if len(m.Params) > 0 {
		i = i.GivenWithParameter(models.ProviderState{Name: m.State, Parameters: m.Params})
	} else {
		i = i.Given(m.State)
	}
	i = i.AddExternalReference(eventReference, "app", p.Provider).
		AddExternalReference(eventReference, "event", m.Event)
	if m.Scenario != "" {
		i = i.AddExternalReference(eventReference, "scenario", m.Scenario)
	} else {
		i = i.AddExternalReference(eventReference, "operationId", m.OperationID)
	}
	if m.Occurrence > 1 {
		i = i.AddExternalReference(eventReference, "occurrence", fmt.Sprint(m.Occurrence))
	}
	if m.Listener != "" {
		i = i.AddExternalReference(eventReference, "listener", m.Listener)
	}
	// Verify reports the error of Handle to t itself.
	_ = i.ExpectsToReceive(m.Description()).WithJSONContent(m.Content).
		ConsumedBy(func(got messagev4.AsynchronousMessage) error { return m.Handle(t.Context(), got.Contents) }).
		Verify(t)
}

// eventReference is the comments.references entry of an event interaction: the
// app that publishes it, the event, the provider's operation (operationId) or
// scenario (scenario) whose recording it was built from, the occurrence past
// the first, and the listener it is bound to, when it is.
const eventReference = "qits-event"

// --- the provider -----------------------------------------------------------------------------

// EventReference is what an event interaction names: which event of which
// recorded request the provider has to publish.
type EventReference struct {
	Event       string
	State       string
	OperationID string
	// Scenario is set instead of OperationID for an event a scenario publishes
	// (GoldenOptions.Scenarios); State is then ScenarioState(Scenario).
	Scenario   string
	Occurrence int
	// Listener is the ConsumerID the consumer hands the payload to, "" when the
	// interaction names none.
	Listener string
}

// withPublished makes request verify an event interaction against the payload
// the provider's own code publishes: it replays the recorded request the
// interaction names (Options.Golden) and hands the verifier that payload. A
// provider's own handler for the description is kept.
func withPublished(t *testing.T, opts Options, request *provider.VerifyRequest, i Interaction) {
	if _, ok := request.MessageHandlers[i.Description]; ok || i.Event == nil {
		return
	}
	if opts.Golden.PublishedEvents == nil {
		by := i.Event.OperationID
		if i.Event.Scenario != "" {
			by = "the scenario " + i.Event.Scenario
		}
		t.Fatalf("contracts: a consumer reads the event %s; set Options.Golden, with PublishedEvents, so that it is verified against what %s publishes", i.Event.Event, by)
	}
	var payload json.RawMessage
	if i.Event.Scenario != "" {
		payload = scenarioPayload(t, opts.Golden, *i.Event)
	} else {
		payload = publishedPayload(t, opts.Golden, *i.Event)
	}
	request.MessageHandlers = message.Handlers{i.Description: func([]models.ProviderState) (message.Body, message.Metadata, error) {
		return payload, message.Metadata{"contentType": "application/json"}, nil
	}}
	// The replay set the state up (a scenario needs none); the verifier has
	// nothing left to do for it.
	request.StateHandlers = models.StateHandlers{i.Event.State: func(bool, models.ProviderState) (models.ProviderStateResponse, error) {
		return nil, nil
	}}
}

// publishedPayload sets the state up, sends the request the provider's index
// records for the operation, and returns the payload of the event it published.
func publishedPayload(t *testing.T, opts GoldenOptions, want EventReference) json.RawMessage {
	if (opts.Setup == nil) == (opts.State == nil) {
		t.Fatal("contracts: Options.Golden needs exactly one of Setup and State")
	}
	index, _, _ := readGoldenIndex(t, opts)
	for _, state := range index.States {
		if state.Name != want.State {
			continue
		}
		for _, op := range state.Operations {
			if op.OperationID != want.OperationID {
				continue
			}
			base, params, _ := setUpState(t, opts, state)
			req := goldenRequest(t, opts, base, params, state, op)
			opts.PublishedEvents() // what the set-up published
			res, err := opts.client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			answer, err := io.ReadAll(res.Body)
			res.Body.Close()
			events := opts.PublishedEvents()
			if err != nil {
				t.Fatal(err)
			}
			if res.StatusCode != op.Status {
				t.Fatalf("contracts: %s in the state %q answered %d, the golden master records %d: %s", op.OperationID, state.Name, res.StatusCode, op.Status, answer)
			}
			return nthPayload(t, events, want, fmt.Sprintf("%s in the state %q", op.OperationID, state.Name))
		}
	}
	t.Fatalf("contracts: a consumer reads the event %s of %s in the state %q, which the golden masters no longer record", want.Event, want.OperationID, want.State)
	return nil
}

// scenarioPayload runs the scenario the interaction names, from
// GoldenOptions.Scenarios, and returns the payload of the event it published.
func scenarioPayload(t *testing.T, opts GoldenOptions, want EventReference) json.RawMessage {
	for _, s := range opts.Scenarios {
		if s.Name != want.Scenario {
			continue
		}
		if s.Run == nil {
			t.Fatalf("contracts: the scenario %s has no Run", s.Name)
		}
		opts.PublishedEvents() // what came before
		err := s.Run(t.Context())
		events := opts.PublishedEvents()
		if err != nil {
			t.Fatalf("contracts: the scenario %s failed: %v", s.Name, err)
		}
		return nthPayload(t, events, want, "the scenario "+s.Name)
	}
	t.Fatalf("contracts: a consumer reads the event %s of the scenario %s, which Options.Golden.Scenarios no longer declare", want.Event, want.Scenario)
	return nil
}

// nthPayload is the payload of the event want names among events, which what
// published; it fails t when there is none.
func nthPayload(t *testing.T, events []PublishedEvent, want EventReference, what string) json.RawMessage {
	names := []string{}
	n := max(want.Occurrence, 1)
	for _, e := range events {
		names = append(names, e.Name)
		if e.Name != want.Event {
			continue
		}
		if n--; n > 0 {
			continue
		}
		payload, err := eventPayload(e.Payload)
		if err != nil {
			t.Fatalf("contracts: %s's payload is no JSON: %v", e.Name, err)
		}
		return json.RawMessage(printJSON(payload))
	}
	t.Fatalf("contracts: %s published %v, not the %s (number %d) a consumer reads", what, names, want.Event, max(want.Occurrence, 1))
	return nil
}
