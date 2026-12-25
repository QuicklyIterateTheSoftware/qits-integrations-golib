package contracts

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/pact-foundation/pact-go/v2/consumer"
	"github.com/pact-foundation/pact-go/v2/models"
)

// PactsDir is where a consumer commits its pacts, below the repository root:
// pacts/<consumer>_<provider>.json, or <consumer>_<library>_<provider>.json
// for a call a library makes. qits-ci packs pacts/*_<provider>.json into the
// maven package eu.wohlben.qits:<consumer>-pacts-<provider>, the same package
// a Java consumer publishes, so a Java provider verifies it unchanged.
const PactsDir = "pacts"

// Trigger is what makes a call: the entry point the platform reads from the
// pact's comments.references.qits-trigger.
type Trigger struct {
	// Kind is operation, command, event, schedule or call.
	Kind string
	// Key names Value in the reference: operationId for an operation, else the kind.
	Key string
	// Value is the operationId, the event, the schedule or the caller.
	Value string
}

// OnOperation: one of this service's own operations makes the call.
func OnOperation(operationID string) Trigger {
	return Trigger{Kind: "operation", Key: "operationId", Value: operationID}
}

// OnEvent: an event (StartupEvent, or a bus event) makes the call.
func OnEvent(event string) Trigger { return Trigger{Kind: "event", Key: "event", Value: event} }

// OnSchedule: a timer makes the call.
func OnSchedule(schedule string) Trigger {
	return Trigger{Kind: "schedule", Key: "schedule", Value: schedule}
}

// OnCall: another component of this service makes the call on its behalf,
// such as the token mint every outbound call needs.
func OnCall(caller string) Trigger { return Trigger{Kind: "call", Key: "call", Value: caller} }

// Via names the library that makes a call on the consumer's behalf. The pact
// stays the consumer's; the file and qits-via name the library.
type Via struct {
	// Repository is the library's repository name, e.g. qits-integrations-golib.
	Repository string
	// Artifact is the library's module path without the domain.
	Artifact string
	// Version is the version the consumer pins, from its go.mod.
	Version string
}

// Row is one interaction a consumer has with a provider.
type Row struct {
	// Trigger is what makes the call.
	Trigger Trigger
	// State is the provider state the answer needs, as the provider names it.
	State string
	// Params are the state's params, as the provider's golden masters record them.
	Params map[string]any
	// OperationID is the provider's operation.
	OperationID string
	// Variant tells two rows of one trigger and operation apart: "(a new id)".
	Variant string
	// Client is the call site in this repository the row covers, as Guard
	// names call sites: "<package dir>.<Func>" or "<package dir>.<Type>.<Method>".
	// Empty for a row of a library kit, which Guard matches by Library.
	Client string
	// Exchange sets the request and the answer on the interaction, which
	// already holds the state, the description and the references.
	Exchange func(*consumer.V4UnconfiguredInteraction) *consumer.V4InteractionWithResponse
	// Call makes the real call against the mock server at baseURL, through
	// the consumer's real client, and returns its error.
	Call func(ctx context.Context, baseURL string) error
}

// Description is "<trigger value>: <operationId>", then the variant: the rule
// the Java kit has, so (description, state) is unique.
func (r Row) Description() string {
	d := r.Trigger.Value + ": " + r.OperationID
	if r.Variant != "" {
		d += " " + r.Variant
	}
	return d
}

// ConsumerPact is everything one consumer asks one provider.
type ConsumerPact struct {
	// Consumer is this repository's name.
	Consumer string
	// Provider is the provider's repository name, e.g. qits-idp-service.
	Provider string
	// Via is set when a library makes the calls.
	Via *Via
	// Rows are the interactions.
	Rows []Row
	// Messages are the events of the provider the consumer listens for
	// (GoldenMasters.EventPact).
	Messages []Message
	// Listeners are the ConsumerIDs of the durable listeners whose catch-up
	// reads the rows hold (EventsPact sets them). Guard compares them with the
	// eventstream.Listener literals in the code.
	Listeners []string
	// ListenerNames are the event names each of those listeners subscribes
	// to, by ConsumerID, as EventsCalls.Listeners passes them (EventsPact sets
	// them): trimmed, sorted and distinct, or just "*". Guard holds them to the
	// Names the code writes, where it can read them, and fails on a name no
	// Message is bound to (Message.Listener).
	ListenerNames map[string][]string
}

// File is the committed pact's file name.
func (p ConsumerPact) File() string {
	if p.Via != nil && p.Via.Repository != p.Provider {
		return p.Consumer + "_" + p.Via.Repository + "_" + p.Provider + ".json"
	}
	return p.Consumer + "_" + p.Provider + ".json"
}

// Merge joins the pacts that write the same file (File(): one consumer,
// one provider, one library) into one, so two kits, or a kit and rows of the
// service's own, can share a pact. Rows, messages and listeners keep the order
// given, and the listeners' names are joined (copied, never shared);
// the merged pact sits where the first of them was. Pacts of one file must
// name the same Via; Run still fails on two rows with one description and
// state.
//
//	contracts.Merge(t, anchorsPact(t), contracts.CertificatesPact(t, gm.FS, calls))
func Merge(t *testing.T, pacts ...ConsumerPact) []ConsumerPact {
	t.Helper()
	merged, err := mergePacts(pacts)
	if err != nil {
		t.Fatal(err)
	}
	return merged
}

func mergePacts(pacts []ConsumerPact) ([]ConsumerPact, error) {
	var out []ConsumerPact
	at := map[string]int{}
	for _, p := range pacts {
		i, ok := at[p.File()]
		if !ok {
			at[p.File()] = len(out)
			p.Rows = append([]Row(nil), p.Rows...)
			p.Messages = append([]Message(nil), p.Messages...)
			p.Listeners = append([]string(nil), p.Listeners...)
			p.ListenerNames = joinListenerNames(nil, p.ListenerNames)
			out = append(out, p)
			continue
		}
		first := &out[i]
		if (first.Via == nil) != (p.Via == nil) || (p.Via != nil && *first.Via != *p.Via) {
			return nil, fmt.Errorf("contracts: two pacts write %s through different libraries or versions (%+v, %+v); they cannot be merged", p.File(), first.Via, p.Via)
		}
		first.Rows = append(first.Rows, p.Rows...)
		first.Messages = append(first.Messages, p.Messages...)
		first.Listeners = append(first.Listeners, p.Listeners...)
		first.ListenerNames = joinListenerNames(first.ListenerNames, p.ListenerNames)
	}
	return out, nil
}

// joinListenerNames is a copy of into with the names of from added, each
// listener's names normalised as EventsPact sends them; nil when both are
// empty, so a pact without names stays without.
func joinListenerNames(into, from map[string][]string) map[string][]string {
	if len(into)+len(from) == 0 {
		return nil
	}
	out := make(map[string][]string, len(into)+len(from))
	for _, m := range []map[string][]string{into, from} {
		for id, names := range m {
			out[id] = listenerNames(append(slices.Clone(out[id]), names...))
		}
	}
	return out
}

// sharedFiles are the pact files more than one of pacts writes.
func sharedFiles(pacts []ConsumerPact) []string {
	n := map[string]int{}
	for _, p := range pacts {
		n[p.File()]++
	}
	var shared []string
	for f, c := range n {
		if c > 1 {
			shared = append(shared, f)
		}
	}
	sort.Strings(shared)
	return shared
}

// Run runs every row against a pact mock server of its own (two rows may send
// the same request), each through the consumer's real client, and holds what
// was sent to the recorded path and params (checkSent). Then it compares the
// pact the rows make with the committed pacts/<File()>, or writes it when
// QITS_GOLDEN_UPDATE=true. The release publishes the committed file.
// Each message goes to the consumer's real listener and into the same file.
func (p ConsumerPact) Run(t *testing.T) {
	t.Helper()
	if p.Consumer == "" || p.Provider == "" || len(p.Rows)+len(p.Messages) == 0 {
		t.Fatalf("contracts: a consumer pact needs a consumer, a provider and rows or messages: %+v", p)
	}
	seen := map[string]bool{}
	for _, r := range p.Rows {
		key := r.Description() + "\x00" + r.State
		if seen[key] {
			t.Fatalf("contracts: two rows share the description and state %q [%s]", r.Description(), r.State)
		}
		seen[key] = true
	}
	for _, m := range p.Messages {
		key := m.Description() + "\x00" + m.State
		if seen[key] {
			t.Fatalf("contracts: two interactions share the description and state %q [%s]", m.Description(), m.State)
		}
		seen[key] = true
	}
	if os.Getenv("PACT_DO_NOT_TRACK") == "" {
		_ = os.Setenv("PACT_DO_NOT_TRACK", "true")
	}
	dir := t.TempDir()
	written := filepath.Join(dir, p.Consumer+"-"+p.Provider+".json")
	for _, row := range p.Rows {
		t.Run(row.Description(), func(t *testing.T) {
			mock, err := consumer.NewV4Pact(consumer.MockHTTPProviderConfig{
				Consumer: p.Consumer, Provider: p.Provider, PactDir: dir, LogDir: filepath.Join(dir, "logs"),
			})
			if err != nil {
				t.Fatal(err)
			}
			i := mock.AddInteraction()
			if len(row.Params) > 0 {
				i = i.GivenWithParameter(models.ProviderState{Name: row.State, Parameters: row.Params})
			} else {
				i = i.Given(row.State)
			}
			i = i.UponReceiving(row.Description()).
				AddExternalReference("qits-call", "app", p.Provider).
				AddExternalReference("qits-call", "operationId", row.OperationID).
				AddExternalReference("qits-trigger", "kind", row.Trigger.Kind).
				AddExternalReference("qits-trigger", "app", p.Consumer).
				AddExternalReference("qits-trigger", row.Trigger.Key, row.Trigger.Value)
			if p.Via != nil {
				i = i.AddExternalReference("qits-via", "repository", p.Via.Repository).
					AddExternalReference("qits-via", "artifact", p.Via.Artifact).
					AddExternalReference("qits-via", "version", p.Via.Version)
			}
			var sent sentRequests
			err = row.Exchange(i).ExecuteTest(t, func(c consumer.MockServerConfig) error {
				front, err := sent.front(fmt.Sprintf("http://%s:%d", c.Host, c.Port))
				if err != nil {
					return err
				}
				defer front.Close()
				return row.Call(t.Context(), front.URL)
			})
			if err != nil {
				t.Fatalf("contracts: %s: %v", row.Description(), err)
			}
			checkSent(t, written, row, sent.requests())
		})
	}
	for _, m := range p.Messages {
		t.Run(m.Description(), func(t *testing.T) { p.runMessage(t, dir, m) })
	}
	if t.Failed() {
		return
	}
	raw, err := os.ReadFile(written)
	if err != nil {
		t.Fatalf("contracts: pact-go wrote no pact: %v", err)
	}
	actual, err := NormalisePact(raw)
	if err != nil {
		t.Fatal(err)
	}
	committed := filepath.Join(RepositoryRoot("."), PactsDir, p.File())
	if refreshedViaVersion(committed, actual) {
		t.Logf("contracts: %s: only the library version moved; rewritten", committed)
		return
	}
	if failure := checkFile(committed, actual); failure != "" {
		t.Error(failure)
	}
}

// NormalisePact sorts a pact's interactions by description, then provider
// state, drops the writing library's versions from metadata (a library bump is
// no contract change, and a changed file republishes the package) and prints
// it with 2-space indentation.
func NormalisePact(raw []byte) (string, error) {
	v, err := parseJSON(raw)
	if err != nil {
		return "", fmt.Errorf("contracts: the pact is not JSON: %w", err)
	}
	pact, ok := v.(*object)
	if !ok {
		return "", fmt.Errorf("contracts: the pact is not an object")
	}
	if m, ok := pact.vals["metadata"].(*object); ok {
		for _, k := range append([]string(nil), m.keys...) {
			if k != "pactSpecification" {
				m.del(k)
			}
		}
	}
	if list, ok := pact.vals["interactions"].([]any); ok {
		sort.SliceStable(list, func(a, b int) bool {
			da, sa := interactionKey(list[a])
			db, sb := interactionKey(list[b])
			if da != db {
				return da < db
			}
			return sa < sb
		})
	}
	return printJSON(pact), nil
}

func interactionKey(v any) (string, string) {
	o, ok := v.(*object)
	if !ok {
		return "", ""
	}
	d, _ := o.vals["description"].(string)
	state := ""
	if states, ok := o.vals["providerStates"].([]any); ok && len(states) > 0 {
		if s, ok := states[0].(*object); ok {
			state, _ = s.vals["name"].(string)
		}
	}
	return d, state
}

var viaVersion = regexp.MustCompile(`("qits-via": \{[^}]*"version": )"[^"]*"`)

// refreshedViaVersion rewrites the committed pact when it differs from actual
// only in qits-via.version: the consumer moved to a new library version, which
// is no contract change (the Java kit does the same).
func refreshedViaVersion(committed, actual string) bool {
	if Updating() {
		return false
	}
	raw, err := os.ReadFile(committed)
	if err != nil || string(raw) == actual {
		return false
	}
	mask := func(s string) string { return viaVersion.ReplaceAllString(s, `$1"*"`) }
	if mask(string(raw)) != mask(actual) {
		return false
	}
	return os.WriteFile(committed, []byte(actual), 0o644) == nil
}

// ViaModule is the Via of a library this repository requires: its version is
// the one the root go.mod pins (a replace in go.work does not count).
func ViaModule(t *testing.T, repository string) *Via {
	t.Helper()
	root := RepositoryRoot(".")
	raw, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "require "))
		if len(f) >= 2 && strings.HasSuffix(f[0], "/"+repository) {
			return &Via{Repository: repository, Artifact: repository, Version: f[1]}
		}
	}
	t.Fatalf("contracts: the root go.mod requires no module of %s", repository)
	return nil
}
