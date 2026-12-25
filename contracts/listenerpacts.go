package contracts

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// ListenerPactsFile is where Guard writes the listener listing, relative to
// the repository root: every durable listener, the names it subscribes to and
// which of them no message pact is bound to. It is a CI report: never
// committed, never compared, and nothing in it fails a test.
const ListenerPactsFile = ".qits-reports/listener-pacts.json"

// ExcludedListenerPrefix starts a GuardOptions.Excluded key that takes a
// durable listener off the listing: "listener:<ConsumerID>", with its reason.
// It is no call site or library use, and is not in the excluded-calls report.
const ExcludedListenerPrefix = "listener:"

// ListenerReport is the listener listing (formatVersion 1).
type ListenerReport struct {
	FormatVersion int `json:"formatVersion"`
	// Repository is the repository's name, as in ExcludedReport.
	Repository string `json:"repository"`
	// Listeners are sorted by ConsumerID.
	Listeners []ListenerPacts `json:"listeners"`
}

// ListenerPacts is one durable listener of the listing.
type ListenerPacts struct {
	ConsumerID string `json:"consumerId"`
	// Position is where the code declares it, "<repo-relative file>:<line>",
	// the first when it does so more than once; "" when it does not.
	Position string `json:"position"`
	// Names are the event names it subscribes to: the pact's
	// (ConsumerPact.ListenerNames), else the code's when Guard could read them;
	// trimmed, sorted and distinct, or just "*".
	Names []string `json:"names"`
	// NamesKnown is false when neither the pacts nor the code tell the names.
	NamesKnown bool `json:"namesKnown"`
	// Missing are the names no Message is bound to (Message.Listener and
	// Message.Event); empty for a wildcard or excluded listener.
	Missing []string `json:"missing"`
	// Wildcard is true for a listener of every event ("*"), whose message
	// pacts cannot be enumerated.
	Wildcard bool `json:"wildcard"`
	// Excluded is the reason of its "listener:<ConsumerID>" exclusion, "" when
	// it is not excluded.
	Excluded string `json:"excluded"`
}

// checkListenerNames fails on a listener whose names, as the code writes them,
// are not the names its pact passes. Names the guard cannot read, or a pact
// that passes none for the listener, are not compared.
func checkListenerNames(t *testing.T, sites []ListenerSite, pacts []ConsumerPact) {
	t.Helper()
	passed := pactListenerNames(pacts)
	for _, s := range sites {
		if s.Problem != "" || !s.NamesKnown {
			continue
		}
		want, ok := passed[s.ConsumerID]
		if !ok {
			continue
		}
		if code := listenerNames(s.Names); !slices.Equal(code, want) {
			t.Errorf("contracts: %s declares the durable listener %s with the names %v, and the test passes it %v in EventsCalls.Listeners; pass the names the code subscribes to", s.Where, s.ConsumerID, code, want)
		}
	}
}

// pactListenerNames are the names of every listener the pacts name, joined.
func pactListenerNames(pacts []ConsumerPact) map[string][]string {
	var joined map[string][]string
	for _, p := range pacts {
		joined = joinListenerNames(joined, p.ListenerNames)
	}
	if joined == nil {
		joined = map[string][]string{}
	}
	return joined
}

// listListeners logs, without failing, every name a durable listener
// subscribes to that no message pact is bound to, and writes the listing to
// ListenerPactsFile. An exclusion of a listener the code does not declare
// fails.
func listListeners(t *testing.T, root, repository string, sites []ListenerSite, opts GuardOptions) {
	t.Helper()
	names := pactListenerNames(opts.Pacts)
	bound := map[string]bool{}
	for _, p := range opts.Pacts {
		for _, m := range p.Messages {
			if m.Listener != "" {
				bound[m.Listener+"\x00"+m.Event] = true
			}
		}
	}
	type inCode struct {
		position   string
		names      []string
		namesKnown bool
	}
	code := map[string]*inCode{}
	readAll := true
	for _, s := range sites {
		if s.Problem != "" {
			readAll = false
			continue
		}
		if c, ok := code[s.ConsumerID]; ok {
			if s.NamesKnown && !c.namesKnown {
				c.names, c.namesKnown = s.Names, true
			}
			continue
		}
		code[s.ConsumerID] = &inCode{position: listenerPosition(root, s.Where), names: s.Names, namesKnown: s.NamesKnown}
	}
	excluded := map[string]string{}
	for key, reason := range opts.Excluded {
		id, ok := strings.CutPrefix(key, ExcludedListenerPrefix)
		if !ok {
			continue
		}
		excluded[id] = reason
		if _, declared := code[id]; !declared && readAll {
			t.Errorf("contracts: GuardOptions.Excluded names %s, and the code declares no durable listener %s", key, id)
		}
	}
	ids := map[string]bool{}
	for id := range names {
		ids[id] = true
	}
	for id := range code {
		ids[id] = true
	}
	report := ListenerReport{FormatVersion: 1, Repository: repository, Listeners: []ListenerPacts{}}
	for _, id := range sortedKeys(ids) {
		l := ListenerPacts{ConsumerID: id, Names: []string{}, Missing: []string{}, Excluded: excluded[id]}
		if c, ok := code[id]; ok {
			l.Position = c.position
			if c.namesKnown {
				l.Names, l.NamesKnown = listenerNames(c.names), true
			}
		}
		if n, ok := names[id]; ok {
			l.Names, l.NamesKnown = n, true
		}
		if l.Names == nil {
			l.Names = []string{}
		}
		l.Wildcard = slices.Contains(l.Names, everyEvent)
		switch {
		case l.Excluded != "":
		case l.Wildcard:
			t.Logf("contracts: the listener %s takes every event (\"*\"): its message pacts cannot be listed", id)
		default:
			for _, name := range l.Names {
				if !bound[id+"\x00"+name] {
					l.Missing = append(l.Missing, name)
					t.Logf("contracts: the listener %s subscribes to %s, and no message pact is bound to it (GoldenEvent.Listener); exclude %s%s with a reason if none can be", id, name, ExcludedListenerPrefix, id)
				}
			}
		}
		report.Listeners = append(report.Listeners, l)
	}
	writeListenerReport(t, root, report)
}

// listenerPosition is where ("<file>:<line>:<column>", as go/token prints it)
// as "<repo-relative file>:<line>".
func listenerPosition(root, where string) string {
	file, line := splitPosition(where)
	if f, l := splitPosition(file); l != "" {
		file, line = f, l
	}
	if rel, err := filepath.Rel(root, file); err == nil && !strings.HasPrefix(rel, "..") {
		file = rel
	}
	return filepath.ToSlash(file) + ":" + line
}

// renderListenerReport is the listing as written: indented by two, HTML not
// escaped, a trailing newline.
func renderListenerReport(r ListenerReport) string {
	sort.Slice(r.Listeners, func(i, j int) bool { return r.Listeners[i].ConsumerID < r.Listeners[j].ConsumerID })
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(r); err != nil {
		panic(err) // plain strings and bools always encode
	}
	return b.String()
}

func writeListenerReport(t *testing.T, root string, r ListenerReport) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(ListenerPactsFile))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Errorf("contracts: writing %s: %v", ListenerPactsFile, err)
		return
	}
	if err := os.WriteFile(path, []byte(renderListenerReport(r)), 0o644); err != nil {
		t.Errorf("contracts: writing %s: %v", ListenerPactsFile, err)
	}
}
