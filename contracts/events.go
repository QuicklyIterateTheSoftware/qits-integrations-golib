package contracts

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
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
	events = slices.Clone(events)
	sort.SliceStable(events, func(a, b int) bool { return events[a].Name < events[b].Name })
	recorded := []goldenEvent{}
	values := []any{}
	nth := map[string]int{}
	for _, e := range events {
		if !eventFileName.MatchString(e.Name) {
			t.Fatalf("contracts: %s in the state %q published an event named %q, which cannot name a golden master", op.OperationID, state.Name, e.Name)
		}
		payload, err := eventPayload(e.Payload)
		if err != nil {
			t.Fatalf("contracts: %s in the state %q published %s with a payload that is no JSON: %v", op.OperationID, state.Name, e.Name, err)
		}
		frozen, err := freeze.value(payload)
		if err != nil {
			t.Fatalf("contracts: the payload of %s: %v", e.Name, err)
		}
		nth[e.Name]++
		file := op.OperationID + "." + e.Name
		if n := nth[e.Name]; n > 1 {
			file += fmt.Sprintf(".%d", n)
		}
		recorded = append(recorded, goldenEvent{Name: e.Name, File: path.Join(state.Slug, file+".json"), Frozen: freeze.paths(payload)})
		values = append(values, frozen)
	}
	readOnly := src.fsys != nil
	if !index.PayloadsRecorded && !Updating() {
		return recorded // the index fails as stale, once for all of them
	}
	if readOnly || !Updating() {
		entries := func(list []goldenEvent) string {
			out := make([]any, len(list))
			for i, e := range list {
				out[i] = e.object()
			}
			return printJSON(out)
		}
		if want, got := entries(op.Events), entries(recorded); want != got {
			t.Errorf("contracts: %s in the state %q published events the index does not record so (run with %s=true and review the diff).\n%s",
				op.OperationID, state.Name, UpdateEnv, diffLines(want, got))
		}
	}
	for i, e := range recorded {
		committed, err := src.read(e.File)
		if readOnly {
			compareReadOnly(t, op, state, e.File, committed, err, values[i])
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
	// Occurrence is which of the events of that name the request published,
	// from 1; 0 is the first.
	Occurrence int
	// Consumes are the payload paths the consumer reads, and so the only ones
	// the pact binds; spelled as GoldenRow.Consumes. At least one.
	Consumes []string
	// Exact and AnyLength are as in GoldenRow.
	Exact     []string
	AnyLength []string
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
	Occurrence  int
	// Content is the payload the consumer reads, with its matchers.
	Content any
	// Handle gives the payload to the consumer's real listener.
	Handle func(ctx context.Context, payload []byte) error
}

// Description is "<Event> published by <operationId>", then "(<n>)" for
// another than the first event of that name.
func (m Message) Description() string {
	d := m.Event + " published by " + m.OperationID
	if m.Occurrence > 1 {
		d += fmt.Sprintf(" (%d)", m.Occurrence)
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
	op, err := g.Operation(e.State, e.OperationID)
	if err != nil {
		return Message{}, err
	}
	if len(e.Consumes) == 0 || e.Handle == nil {
		return Message{}, fmt.Errorf("contracts: the pact of %s needs Consumes and Handle", e.Event)
	}
	for _, p := range e.Exact {
		if err := exactIsConsumed(p, e.Consumes); err != nil {
			return Message{}, err
		}
	}
	if !g.index.PayloadsRecorded {
		return Message{}, fmt.Errorf("contracts: needs the payload of %s: %s's golden masters record no payloads; the provider sets GoldenOptions.PublishedEvents", e.Event, g.Application)
	}
	occurrence := max(e.Occurrence, 1)
	recorded, ok := nthEvent(op.events, e.Event, occurrence)
	if !ok {
		return Message{}, fmt.Errorf("contracts: golden master %s/%s records no event %s number %d", e.State, e.OperationID, e.Event, occurrence)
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
	content, err := responseBody(op, payload, e.Consumes, e.Exact, e.AnyLength)
	if err != nil {
		return Message{}, fmt.Errorf("contracts: the payload of %s: %w", e.Event, err)
	}
	params := map[string]any{}
	for k, v := range op.Params {
		params[k] = v
	}
	return Message{Event: e.Event, State: e.State, Params: params, OperationID: e.OperationID, Occurrence: occurrence, Content: content, Handle: e.Handle}, nil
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
		AddExternalReference(eventReference, "event", m.Event).
		AddExternalReference(eventReference, "operationId", m.OperationID)
	if m.Occurrence > 1 {
		i = i.AddExternalReference(eventReference, "occurrence", fmt.Sprint(m.Occurrence))
	}
	// Verify reports the error of Handle to t itself.
	_ = i.ExpectsToReceive(m.Description()).WithJSONContent(m.Content).
		ConsumedBy(func(got messagev4.AsynchronousMessage) error { return m.Handle(t.Context(), got.Contents) }).
		Verify(t)
}

// eventReference is the comments.references entry of an event interaction: the
// app that publishes it, the event, and the provider's operation whose
// recording it was built from.
const eventReference = "qits-event"

// --- the provider -----------------------------------------------------------------------------

// EventReference is what an event interaction names: which event of which
// recorded request the provider has to publish.
type EventReference struct {
	Event       string
	State       string
	OperationID string
	Occurrence  int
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
		t.Fatalf("contracts: a consumer reads the event %s; set Options.Golden, with PublishedEvents, so that it is verified against what %s publishes", i.Event.Event, i.Event.OperationID)
	}
	payload := publishedPayload(t, opts.Golden, *i.Event)
	request.MessageHandlers = message.Handlers{i.Description: func([]models.ProviderState) (message.Body, message.Metadata, error) {
		return payload, message.Metadata{"contentType": "application/json"}, nil
	}}
	// The replay set the state up; the verifier has nothing left to do for it.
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
			res, err := http.DefaultClient.Do(req)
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
			t.Fatalf("contracts: %s in the state %q published %v, not the %s (number %d) a consumer reads", op.OperationID, state.Name, names, want.Event, max(want.Occurrence, 1))
		}
	}
	t.Fatalf("contracts: a consumer reads the event %s of %s in the state %q, which the golden masters no longer record", want.Event, want.OperationID, want.State)
	return nil
}
