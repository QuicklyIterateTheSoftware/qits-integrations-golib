package contracts

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// GoldenOptions say how CheckGoldenMasters reaches the provider.
type GoldenOptions struct {
	// BaseURL is the running provider, e.g. an httptest server.
	BaseURL string
	// Setup sets a provider state up, fresh, and returns its params: the
	// provider's own state handlers, the ones its pact verification uses.
	// Set exactly one of Setup and State.
	Setup func(t *testing.T, state string) map[string]any
	// State is Setup for a state that also hands over the unique tokens it
	// put into names, which freeze as the Java recorders freeze them.
	State func(t *testing.T, state string) GoldenState
	// Prepare changes each request before it is sent, e.g. to add a bearer.
	// The headers the index records for a request are set after it.
	Prepare func(*http.Request)
	// Dir is the golden-masters directory, relative to the repository root;
	// when empty, contracts.golden-masters.from of .config/qits/release.yml.
	Dir string
	// FS is a golden-masters module's tree (its FS): golden-masters/index.json
	// and the files beside it, read instead of Dir. It is read-only: nothing is
	// rewritten under QITS_GOLDEN_UPDATE=true, a difference fails, and no file
	// is held stale. Set FS or Dir, not both.
	FS fs.FS
	// Operations, when set, are the operations the provider serves: only
	// their interactions are replayed, the others are counted and left out.
	// A listed operation the index does not record fails.
	Operations []string
	// Publishes, when set, records the events each request publishes: the
	// recorder the provider's event bus reports to (a *publishes.Recorder
	// whose Observe is the bus's publish observer). Its window opens after the
	// state is set up, right before the request, and closes once the answer
	// is read, so nothing the set-up published counts. The names, sorted and
	// without repeats, must be those the index records under each operation's
	// "publishes"; in a Dir (not FS) the index is written with them and
	// "publishesRecorded": true under QITS_GOLDEN_UPDATE=true, as the Java
	// recorders write it. Set Publishes or Published, not both.
	Publishes PublishWindow
	// Published is Publishes as one function: it returns the names of the
	// events published since its last call. It is called right before each
	// request, to drop what the set-up published, and right after it.
	Published func() []string
	// PublishedEvents is Published with each event's payload: it returns the
	// events published since its last call, in order. The payloads are recorded
	// too, frozen as an answer is: one file per event, named by each operation's
	// "events" in the index, which then says "payloadsRecorded": true. A
	// consumer builds its message pact from them (GoldenMasters.EventPact). Set
	// one of Publishes, Published and PublishedEvents.
	PublishedEvents func() []PublishedEvent
	// VolatileParams are params left out of the check against the params the
	// index records. They are still expanded and frozen.
	VolatileParams []string
	// Scenarios record the events no request publishes (a release step, a
	// certificate's issuance, a deployer's loop), each under its name, so a
	// consumer can build its message pact of them as of the events a request
	// publishes (GoldenEvent.Scenario). They need PublishedEvents. The files are
	// events/<scenario>.<Event>.json, the index records them under "scenarios".
	Scenarios []EventScenario
	// AnswersHeldElsewhere is for a provider whose own test replays the
	// recorded answers, by freezing rules this package does not have. Every
	// interaction is still set up, sent and held to its status, and what it
	// publishes is recorded and compared as without the option; the answer, the
	// response headers and the state's params are neither compared nor written,
	// and an answer need not be JSON (answersheld.go). A redirect is not
	// followed: the recorded status is the operation's own. It needs a Dir, not
	// an FS.
	AnswersHeldElsewhere bool
}

// PublishWindow is a recorder of published events, as the publishes
// package's Recorder is one: Start opens a window, Stop closes it and returns
// the names of the events published inside it.
type PublishWindow interface {
	Start()
	Stop() []string
}

// drainWindow is GoldenOptions.Published as a PublishWindow.
type drainWindow func() []string

func (d drainWindow) Start()         { d() }
func (d drainWindow) Stop() []string { return d() }

// window is the recorder of GoldenOptions, nil when it sets none.
func (o GoldenOptions) window() PublishWindow {
	if o.Publishes != nil {
		return o.Publishes
	}
	if o.Published != nil {
		return drainWindow(o.Published)
	}
	if o.PublishedEvents != nil {
		return &payloadWindow{drain: o.PublishedEvents}
	}
	return nil
}

// GoldenState is a provider state as GoldenOptions.State sets it up.
type GoldenState struct {
	// Params are the state's params, by name.
	Params map[string]any
	// Tokens are the random tokens the state put into names to keep them
	// unique; each freezes to an 8-digit hex counter by first appearance.
	Tokens []string
	// BaseURL, when set, is where this state's requests go instead of
	// GoldenOptions.BaseURL: a provider started for the state.
	BaseURL string
}

// The golden-masters index (golden-masters/index.json), as the Java recorders
// write it and qits-ci packs it. Consumers write their pacts against it.
type goldenIndex struct {
	FormatVersion     int              `json:"formatVersion"`
	Provider          string           `json:"provider"`
	PublishesRecorded bool             `json:"publishesRecorded"`
	PayloadsRecorded  bool             `json:"payloadsRecorded"`
	States            []goldenState    `json:"states"`
	Scenarios         []goldenScenario `json:"scenarios"`
}

type goldenState struct {
	Name       string            `json:"name"`
	Slug       string            `json:"slug"`
	Params     map[string]string `json:"params"`
	Operations []goldenOperation `json:"operations"`
}

type goldenOperation struct {
	OperationID     string            `json:"operationId"`
	Method          string            `json:"method"`
	Path            string            `json:"path"`
	Query           map[string]any    `json:"query"`
	Headers         map[string]string `json:"headers"`
	ContentType     string            `json:"contentType"`
	Body            json.RawMessage   `json:"body"`
	BodyBase64      *string           `json:"bodyBase64"`
	Status          int               `json:"status"`
	ResponseHeaders map[string]string `json:"responseHeaders"`
	File            *string           `json:"file"`
	Publishes       []string          `json:"publishes"`
	Events          []goldenEvent     `json:"events"`
	Frozen          struct {
		ListFilteredTo *string `json:"listFilteredTo"`
	} `json:"frozen"`
}

// goldenSource is where the golden masters are read: a directory of the
// repository, which an update rewrites, or a module's read-only tree.
type goldenSource struct {
	dir  string
	fsys fs.FS
}

func (s goldenSource) read(name string) ([]byte, error) {
	if s.fsys != nil {
		return fs.ReadFile(s.fsys, path.Join("golden-masters", name))
	}
	return os.ReadFile(filepath.Join(s.dir, filepath.FromSlash(name)))
}

// readGoldenIndex reads the golden-masters index opts name, with where it was
// read and its bytes.
func readGoldenIndex(t *testing.T, opts GoldenOptions) (goldenIndex, goldenSource, []byte) {
	t.Helper()
	if opts.FS != nil && opts.Dir != "" {
		t.Fatal("contracts: GoldenOptions.FS and GoldenOptions.Dir both name the golden masters; set one")
	}
	if opts.FS != nil && opts.AnswersHeldElsewhere {
		t.Fatal("contracts: GoldenOptions.AnswersHeldElsewhere is for the golden masters this provider records itself, in a Dir; GoldenOptions.FS is another's recording, whose answers nothing else holds")
	}
	src := goldenSource{fsys: opts.FS}
	if src.fsys == nil {
		root := RepositoryRoot(".")
		dir := opts.Dir
		if dir == "" {
			d, err := ReadDeclaration(root)
			if err != nil {
				t.Fatal(err)
			}
			if d.GoldenMasters == "" {
				t.Fatalf("contracts: %s declares no contracts.golden-masters", ReleaseConfig)
			}
			dir = d.GoldenMasters
		}
		src.dir = filepath.Join(root, dir)
	}
	raw, err := src.read("index.json")
	if err != nil {
		t.Fatalf("contracts: reading the golden-masters index: %v", err)
	}
	var index goldenIndex
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatalf("contracts: the golden-masters index is not JSON: %v", err)
	}
	return index, src, raw
}

// CheckGoldenMasters keeps the provider's golden masters current. The index
// (golden-masters/index.json) declares every recorded interaction: a provider
// state, the request, the status, the response headers consumers read, the
// file holding the answer and the events it published. For each one this sets
// the state up, sends the request (with the headers the index records), and
// checks the status, the publishes, the frozen headers and the frozen answer
// against the committed file, which it rewrites under QITS_GOLDEN_UPDATE=true.
// The answer is frozen as the Java recorders freeze it (ids, shas, unique
// tokens, instants), its listFilteredTo array reduced to the entries naming a
// param of the state; an empty answer is null. A committed answer file that
// no interaction names fails as stale.
//
// With GoldenOptions.FS the masters are a module's, read-only: a Go provider
// that takes a Java one over replays the Java recordings, of the operations it
// serves (GoldenOptions.Operations), and never rewrites them.
//
// With GoldenOptions.Publishes, each request's window of published events is
// recorded and compared with the operation's "publishes"; under the update the
// index in Dir is written with them and "publishesRecorded": true, as the Java
// recorders write it (writeIndexPublishes).
//
// With GoldenOptions.PublishedEvents the payload of each event is recorded and
// compared too, in <state slug>/<operationId>.<Event>.json, frozen by the same
// rules. An index that records payloads needs PublishedEvents.
//
// GoldenOptions.Scenarios run after the states, each in a subtest
// "scenario/<name>": what each publishes is recorded as a request's events
// are, in events/<scenario>.<Event>.json, and the index's "scenarios" lists
// them (checkScenarios).
//
// With GoldenOptions.AnswersHeldElsewhere the answers are the provider's own
// test's to hold: no answer file is compared, written or removed.
//
// The index is otherwise the declaration and is never rewritten here. A Go
// provider that takes over a Java one starts from the Java index and files, so
// its consumers keep reading the same golden masters.
func CheckGoldenMasters(t *testing.T, opts GoldenOptions) {
	t.Helper()
	index, src, raw := readGoldenIndex(t, opts)
	if (opts.Setup == nil) == (opts.State == nil) {
		t.Fatal("contracts: GoldenOptions needs exactly one of Setup and State")
	}
	if countTrue(opts.Publishes != nil, opts.Published != nil, opts.PublishedEvents != nil) > 1 {
		t.Fatal("contracts: GoldenOptions.Publishes, Published and PublishedEvents each record the publishes; set one")
	}
	validScenarios(t, opts)
	if index.PayloadsRecorded && opts.PublishedEvents == nil && src.fsys == nil {
		t.Fatal("contracts: the golden masters record the payloads of published events; set GoldenOptions.PublishedEvents, or nothing holds them to the code")
	}
	// The publishes are recorded where the index records them, and in a
	// directory this provider writes, where the index is written with them.
	window := opts.window()
	if window != nil && !index.PublishesRecorded && src.fsys != nil {
		window = nil
	}
	published := map[string][]string{}
	events := map[string][]goldenEvent{} // of the operations whose payloads were recorded
	served := map[string]bool{}
	for _, op := range opts.Operations {
		served[op] = true
	}
	recorded := map[string]bool{}
	replayed, leftOut := 0, 0
	named := map[string]bool{"index.json": true}
	for _, state := range index.States {
		for _, op := range state.Operations {
			if op.File != nil {
				named[filepath.ToSlash(*op.File)] = true
			}
			recorded[op.OperationID] = true
			if len(served) > 0 && !served[op.OperationID] {
				for _, e := range op.Events {
					named[e.File] = true
				}
				leftOut++
				continue
			}
			replayed++
			key := state.Slug + "/" + op.OperationID
			t.Run(key, func(t *testing.T) {
				names, payloads, ok := replay(t, opts, window, src, index, state, op)
				if !ok {
					return
				}
				published[key] = names
				if payloads != nil {
					events[key] = payloads
				}
			})
			// What was just recorded, or, unreplayed, what the index records.
			payloads, ok := events[key]
			if !ok {
				payloads = op.Events
			}
			for _, e := range payloads {
				named[e.File] = true
			}
		}
	}
	if len(served) > 0 {
		for _, op := range sortedKeys(served) {
			if !recorded[op] {
				t.Errorf("contracts: %s is served but no golden master records it", op)
			}
		}
		t.Logf("contracts: %d recorded interactions replayed, %d left out: their operations are not in GoldenOptions.Operations", replayed, leftOut)
	}
	scenarios := checkScenarios(t, opts, src, index, named)
	if src.fsys != nil {
		return
	}
	if window != nil {
		recordedBefore := index.PublishesRecorded && (opts.PublishedEvents == nil || index.PayloadsRecorded)
		if opts.PublishedEvents == nil {
			events = nil
		}
		writeIndexPublishes(t, src.dir, raw, recordedBefore, published, events, scenarios)
	}
	_ = filepath.WalkDir(src.dir, func(file string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(file, ".json") {
			return err
		}
		rel, _ := filepath.Rel(src.dir, file)
		if rel = filepath.ToSlash(rel); !named[rel] {
			if opts.AnswersHeldElsewhere && !index.holdsEvent(rel) {
				return nil // the provider's own test holds the answer files
			}
			if Updating() {
				return os.Remove(file)
			}
			t.Errorf("contracts: %s is a golden master no interaction of the index records; delete it (or run with %s=true)", rel, UpdateEnv)
		}
		return nil
	})
}

var templateParam = regexp.MustCompile(`\{([A-Za-z0-9_]+)\}`)

// setUpState sets a provider state up and returns where its requests go, its
// params and its unique tokens.
func setUpState(t *testing.T, opts GoldenOptions, state goldenState) (string, map[string]string, []string) {
	base := opts.BaseURL
	var params map[string]string
	var tokens []string
	if opts.State != nil {
		s := opts.State(t, state.Name)
		params, tokens = stringParams(s.Params), s.Tokens
		if s.BaseURL != "" {
			base = s.BaseURL
		}
	} else {
		params = stringParams(opts.Setup(t, state.Name))
	}
	for _, tok := range tokens {
		if tok == "" {
			t.Fatalf("contracts: the state %q hands over an empty unique token, which would match everywhere", state.Name)
		}
	}
	return base, params, tokens
}

// goldenRequest is the request op records, with the params of its state.
func goldenRequest(t *testing.T, opts GoldenOptions, base string, params map[string]string, state goldenState, op goldenOperation) *http.Request {
	expand := func(s string) string {
		return templateParam.ReplaceAllStringFunc(s, func(m string) string {
			v, ok := params[m[1:len(m)-1]]
			if !ok {
				t.Fatalf("contracts: %s names %s, which the state %q does not return", s, m, state.Name)
			}
			return v
		})
	}

	target := strings.TrimRight(base, "/") + expand(op.Path)
	if len(op.Query) > 0 {
		q := url.Values{}
		for _, name := range sortedKeys(op.Query) {
			switch v := op.Query[name].(type) {
			case string:
				q.Add(name, expand(v))
			case []any:
				for _, e := range v {
					q.Add(name, expand(fmt.Sprint(e)))
				}
			}
		}
		target += "?" + q.Encode()
	}
	var body io.Reader
	contentType := ""
	if op.BodyBase64 != nil {
		raw, err := base64.StdEncoding.DecodeString(*op.BodyBase64)
		if err != nil {
			t.Fatalf("contracts: %s in the state %q: bodyBase64: %v", op.OperationID, state.Name, err)
		}
		body, contentType = bytes.NewReader(raw), "application/octet-stream"
	} else if len(op.Body) > 0 && string(op.Body) != "null" {
		v, err := parseJSON(op.Body)
		if err != nil {
			t.Fatal(err)
		}
		if s, ok := v.(string); ok {
			body, contentType = strings.NewReader(expand(s)), "text/plain"
		} else {
			body, contentType = strings.NewReader(printJSON(expandJSON(v, params))), "application/json"
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), op.Method, target, body)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		// The recorded media type is the body's: without a body it is not sent.
		if op.ContentType != "" {
			contentType = op.ContentType
		}
		req.Header.Set("Content-Type", contentType)
	}
	if opts.Prepare != nil {
		opts.Prepare(req)
	}
	// The recorded caller: a recorded Authorization replaces Prepare's.
	for _, name := range sortedKeys(op.Headers) {
		req.Header.Set(name, expand(op.Headers[name]))
	}
	return req
}

// replay replays one recorded interaction. With a window, it returns the
// names of the events the request published and true once they are recorded,
// and with GoldenOptions.PublishedEvents the recorded events (not nil).
func replay(t *testing.T, opts GoldenOptions, window PublishWindow, src goldenSource, index goldenIndex, state goldenState, op goldenOperation) ([]string, []goldenEvent, bool) {
	base, params, tokens := setUpState(t, opts, state)
	freeze := newFreezer(tokens...)
	freeze.seed(params, state.Params)
	frozenParams := map[string]string{}
	for _, k := range sortedKeys(params) {
		frozenParams[k] = freeze.param(params[k])
	}
	if !opts.AnswersHeldElsewhere && !equalParams(withoutKeys(frozenParams, opts.VolatileParams), withoutKeys(state.Params, opts.VolatileParams)) {
		t.Errorf("contracts: the state %q returns the params %v, frozen %v; the index records %v", state.Name, params, frozenParams, state.Params)
	}

	req := goldenRequest(t, opts, base, params, state, op)
	// The window is this one request: opened after the state is set up and
	// closed once the answer is read, as the Java recorders hold it.
	if window != nil {
		window.Start()
	}
	res, err := opts.client().Do(req)
	var answer []byte
	if err == nil {
		answer, err = io.ReadAll(res.Body)
		res.Body.Close()
	}
	var published []string
	if window != nil {
		published = eventNames(window.Stop())
	}
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != op.Status {
		t.Fatalf("contracts: %s %s in the state %q answered %d, the golden master records %d: %s", op.Method, op.Path, state.Name, res.StatusCode, op.Status, answer)
	}
	if want := eventNames(op.Publishes); window != nil && index.PublishesRecorded && (src.fsys != nil || !Updating()) && !slices.Equal(published, want) {
		t.Errorf("contracts: %s in the state %q published %v, the golden master records %v", op.OperationID, state.Name, published, want)
	}
	recorded := window != nil

	var frozen any
	if opts.AnswersHeldElsewhere {
		freeze.see(op, params, res.Header, answer)
		op.File, op.ResponseHeaders = nil, nil
	}
	if op.File != nil {
		var v any
		if len(bytes.TrimSpace(answer)) > 0 {
			if v, err = parseJSON(answer); err != nil {
				t.Fatalf("contracts: %s %s answered no JSON: %v: %s", op.Method, op.Path, err, answer)
			}
			if op.Frozen.ListFilteredTo != nil {
				v = filterList(t, v, *op.Frozen.ListFilteredTo, params)
			}
		}
		if frozen, err = freeze.value(v); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range sortedKeys(op.ResponseHeaders) {
		got := res.Header.Get(name)
		if got == "" {
			t.Errorf("contracts: %s carries no %s header", op.OperationID, name)
			continue
		}
		if got = freeze.freezeIDs(got); got != op.ResponseHeaders[name] {
			t.Errorf("contracts: %s's %s header is %q frozen, the golden master records %q", op.OperationID, name, got, op.ResponseHeaders[name])
		}
	}
	var events []goldenEvent
	if w, ok := window.(*payloadWindow); ok && (src.fsys == nil || index.PayloadsRecorded) {
		events = recordEvents(t, src, index, state, op, freeze, w.events)
	}
	if op.File == nil {
		return published, events, recorded
	}
	file := filepath.ToSlash(*op.File)
	committed, err := src.read(file)
	if src.fsys != nil {
		compareReadOnly(t, op, state, file, committed, err, frozen)
		return published, events, recorded
	}
	if err == nil && !Updating() {
		want, err := parseJSON(committed)
		if err == nil && equalJSON(want, frozen) {
			return published, events, recorded
		}
	}
	if failure := checkFile(filepath.Join(src.dir, filepath.FromSlash(file)), printJSON(frozen)); failure != "" {
		t.Error(failure)
	}
	return published, events, recorded
}

// compareReadOnly holds the frozen answer to a golden master of a module,
// which this provider cannot rewrite: the recorder that owns it does.
func compareReadOnly(t *testing.T, op goldenOperation, state goldenState, file string, committed []byte, err error, frozen any) {
	compareReadOnlyAs(t, fmt.Sprintf("%s in the state %q", op.OperationID, state.Name), file, committed, err, frozen)
}

// compareReadOnlyAs is compareReadOnly for what made the file (a request, or
// a scenario).
func compareReadOnlyAs(t *testing.T, what, file string, committed []byte, err error, frozen any) {
	if err != nil {
		t.Errorf("contracts: %s records golden-masters/%s, which the golden masters do not hold: %v", what, file, err)
		return
	}
	want, err := parseJSON(committed)
	if err != nil {
		t.Errorf("contracts: golden-masters/%s is not JSON: %v", file, err)
		return
	}
	if !equalJSON(want, frozen) {
		t.Errorf("contracts: %s answers, frozen, not what golden-masters/%s records (read-only here: the recorder that owns it rewrites it).\n%s",
			what, file, diffLines(printJSON(want), printJSON(frozen)))
	}
}

// eventNames are names sorted and without repeats, as the index records them.
func eventNames(names []string) []string {
	out := slices.Clone(names)
	sort.Strings(out)
	return slices.Compact(out)
}

func countTrue(conditions ...bool) int {
	n := 0
	for _, c := range conditions {
		if c {
			n++
		}
	}
	return n
}

// withoutKeys is m without the named keys.
func withoutKeys(m map[string]string, names []string) map[string]string {
	if len(names) == 0 {
		return m
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if !slices.Contains(names, k) {
			out[k] = v
		}
	}
	return out
}

func equalParams(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// expandJSON replaces every "{param}" in a string with the param, inside
// longer text too ("agent-{agentId}"), as the consumer's pact of the same
// recording does: in a value, and in a member name, as the Java recorders write
// a body keyed by a param (a map keyed by qualified id). Braces around anything
// but a param of the state stay as they are.
func expandJSON(v any, params map[string]string) any {
	switch t := v.(type) {
	case string:
		return templateParam.ReplaceAllStringFunc(t, func(m string) string {
			if p, ok := params[m[1:len(m)-1]]; ok {
				return p
			}
			return m
		})
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = expandJSON(e, params)
		}
		return out
	case *object:
		out := newObject()
		for _, k := range t.keys {
			name, _ := expandJSON(k, params).(string)
			out.set(name, expandJSON(t.vals[k], params))
		}
		return out
	}
	return v
}

// filterList keeps, in the array at $ or a $.a.b path, only the entries whose
// JSON names one of the state's param values: the rows the state made, not the
// ones other tests left behind.
func filterList(t *testing.T, v any, path string, params map[string]string) any {
	t.Helper()
	kept, err := filteredTo(v, path, params)
	if err != nil {
		t.Fatal(err)
	}
	return kept
}

// filteredTo is filterList, with an error for a path that leads to no array.
func filteredTo(v any, path string, params map[string]string) (any, error) {
	values := make([]string, 0, len(params))
	for _, p := range params {
		if p != "" {
			values = append(values, p)
		}
	}
	sort.Strings(values)
	filter := func(list []any) []any {
		kept := []any{}
		for _, e := range list {
			raw, _ := json.Marshal(toPlain(e))
			for _, p := range values {
				if bytes.Contains(raw, []byte(p)) {
					kept = append(kept, e)
					break
				}
			}
		}
		return kept
	}
	if path == "$" {
		list, ok := v.([]any)
		if !ok {
			return nil, fmt.Errorf("contracts: listFilteredTo %s is not an array", path)
		}
		return filter(list), nil
	}
	if !strings.HasPrefix(path, "$.") {
		return nil, fmt.Errorf("contracts: listFilteredTo %s is not a $.a.b path", path)
	}
	parts := strings.Split(path[2:], ".")
	node := v
	for _, p := range parts[:len(parts)-1] {
		o, ok := node.(*object)
		if !ok {
			return nil, fmt.Errorf("contracts: listFilteredTo %s does not lead to an array", path)
		}
		node = o.vals[p]
	}
	o, ok := node.(*object)
	if !ok {
		return nil, fmt.Errorf("contracts: listFilteredTo %s does not lead to an array", path)
	}
	list, ok := o.vals[parts[len(parts)-1]].([]any)
	if !ok {
		return nil, fmt.Errorf("contracts: listFilteredTo %s is not an array", path)
	}
	o.set(parts[len(parts)-1], filter(list))
	return v, nil
}
