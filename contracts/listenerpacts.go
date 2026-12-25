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
// committed, never compared.
const ListenerPactsFile = ".qits-reports/listener-pacts.json"

// ExcludedListenerPrefix starts a GuardOptions.Excluded key that lets a durable
// listener's events pass without a message pact, with its reason:
// "listener:<ConsumerID>" every event of the listener,
// "listener:<ConsumerID>/<Event>" that one. It must match the code: a listener
// it declares, an event that listener subscribes to. It is no call site or
// library use, and is not in the excluded-calls report.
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
	// Message.Event), one with an exclusion of its own
	// ("listener:<ConsumerID>/<Event>") included; empty for a wildcard or
	// excluded listener.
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

// checkListenerPacts fails on every name a durable listener subscribes to that
// no message pact is bound to and no exclusion lets through, on a listener of
// every event ("*") that is not excluded, on one whose names neither the code
// nor the test tells, and on an exclusion that matches nothing in the code. It
// writes the listing to ListenerPactsFile.
func checkListenerPacts(t *testing.T, root, repository string, sites []ListenerSite, opts GuardOptions) {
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
	excluded := map[string]string{}                  // ConsumerID → reason
	excludedEvents := map[string]map[string]string{} // ConsumerID → event → reason
	for _, key := range sortedKeys(opts.Excluded) {
		id, ok := strings.CutPrefix(key, ExcludedListenerPrefix)
		if !ok {
			continue
		}
		event := ""
		// A ConsumerID with a slash of its own is matched first.
		if i := strings.LastIndex(id, "/"); i >= 0 && code[id] == nil {
			id, event = id[:i], id[i+1:]
		}
		if code[id] == nil && readAll {
			t.Errorf("contracts: GuardOptions.Excluded names %s, and the code declares no durable listener %s", key, id)
		}
		if event == "" {
			excluded[id] = opts.Excluded[key]
			continue
		}
		if excludedEvents[id] == nil {
			excludedEvents[id] = map[string]string{}
		}
		excludedEvents[id][event] = opts.Excluded[key]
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
		c := code[id]
		if c != nil {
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
		if l.Excluded == "" && !l.Wildcard {
			for _, name := range l.Names {
				if !bound[id+"\x00"+name] {
					l.Missing = append(l.Missing, name)
				}
			}
		}
		report.Listeners = append(report.Listeners, l)
		if c == nil {
			continue // guardListeners fails on a listener the code does not declare
		}
		checkListener(t, l, excludedEvents[id])
	}
	writeListenerReport(t, root, report)
}

// checkListener fails on what a listener the code declares lacks: its names,
// or a message pact of one of them; and on an exclusion of an event it does
// not subscribe to.
func checkListener(t *testing.T, l ListenerPacts, excludedEvents map[string]string) {
	t.Helper()
	key := ExcludedListenerPrefix + l.ConsumerID
	if len(l.Names) == 0 {
		if l.Excluded == "" {
			t.Errorf("contracts: %s declares the durable listener %s, and neither the code nor the test tells which events it subscribes to, so the guard cannot hold them to message pacts; "+
				"write its Names as a []string{...} of strings and constants of its package, or pass them in EventsCalls.Listeners (CatchUpListener.Names), or exclude the listener: GuardOptions.Excluded[%q] = \"<reason>\"",
				l.Position, l.ConsumerID, key)
		}
		return
	}
	for _, event := range sortedKeys(excludedEvents) {
		if !slices.Contains(l.Names, event) {
			t.Errorf("contracts: GuardOptions.Excluded names %s/%s, and the durable listener %s (%s) does not subscribe to %s, only to %v", key, event, l.ConsumerID, l.Position, event, l.Names)
		}
	}
	if l.Wildcard && l.Excluded == "" {
		t.Errorf("contracts: %s declares the durable listener %s, which takes every event (%q), so its message pacts cannot be listed; "+
			"subscribe to the events it reads by name, or exclude the listener: GuardOptions.Excluded[%q] = \"<reason>\"",
			l.Position, l.ConsumerID, everyEvent, key)
	}
	for _, event := range l.Missing {
		if excludedEvents[event] != "" {
			continue
		}
		t.Errorf("contracts: %s declares the durable listener %s, which subscribes to %s, and no message pact is bound to it; "+
			"build one with GoldenMasters.EventPact from the golden masters of the service that publishes it (GoldenEvent{Event: %q, Listener: %q, ...}) and pass it in GuardOptions.Pacts, "+
			"or exclude the event: GuardOptions.Excluded[%q] = \"<reason>\" (%q excludes every event of the listener)",
			l.Position, l.ConsumerID, event, event, l.ConsumerID, key+"/"+event, key)
	}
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
