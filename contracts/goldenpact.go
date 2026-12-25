package contracts

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/pact-foundation/pact-go/v2/consumer"
	"github.com/pact-foundation/pact-go/v2/matchers"
)

// Consumer pacts built from the provider's golden masters (qits-3182), as the
// Java consumers build theirs with qits-pact-consumer. A provider records what
// it answers per provider state (golden-masters/index.json and one file per
// state and operation) and publishes the tree as the Go module
// qits.<QITS_DOMAIN>/<application>-golden-masters, whose package
// goldenmasters holds it as FS. A consumer requires that module, so the
// dependency bumps move it like any other, and reads it with ReadGoldenMasters.
// A row then names the state, the operation and what the consumer reads of the
// answer; the request, the status and the matchers come from the recording.

// GoldenMasters is one provider's recorded answers.
type GoldenMasters struct {
	// Repository is the provider as a pact names it: qits-idp-service.
	Repository string
	// Application is the provider as its index names it: qits-idp.
	Application string
	fsys        fs.FS
	dir         string
	index       gmIndex
}

type gmIndex struct {
	FormatVersion    int              `json:"formatVersion"`
	Provider         string           `json:"provider"`
	PayloadsRecorded bool             `json:"payloadsRecorded"`
	States           []gmState        `json:"states"`
	Scenarios        []goldenScenario `json:"scenarios"`
}

type gmState struct {
	Name       string            `json:"name"`
	Params     map[string]string `json:"params"`
	Operations []gmOperation     `json:"operations"`
}

type gmOperation struct {
	OperationID     string            `json:"operationId"`
	Method          string            `json:"method"`
	Path            string            `json:"path"`
	Query           map[string]any    `json:"query"`
	ContentType     *string           `json:"contentType"`
	Body            json.RawMessage   `json:"body"`
	BodyBase64      *string           `json:"bodyBase64"`
	Status          int               `json:"status"`
	ResponseHeaders map[string]string `json:"responseHeaders"`
	File            string            `json:"file"`
	Events          []goldenEvent     `json:"events"`
	Frozen          struct {
		IDs            []string `json:"ids"`
		Instants       []string `json:"instants"`
		Strings        []string `json:"strings"`
		Keys           []string `json:"keys"`
		ListFilteredTo *string  `json:"listFilteredTo"`
	} `json:"frozen"`
}

// ReadGoldenMasters reads the golden masters in fsys, the FS of a provider's
// golden-masters module: golden-masters/index.json and the files it names.
// repository is the provider as the pact names it (qits-idp-service); the
// index names the application.
func ReadGoldenMasters(fsys fs.FS, repository string) (*GoldenMasters, error) {
	dir := "golden-masters"
	raw, err := fs.ReadFile(fsys, dir+"/index.json")
	if err != nil {
		return nil, fmt.Errorf("contracts: %s's golden masters hold no golden-masters/index.json: %w", repository, err)
	}
	var index gmIndex
	if err := json.Unmarshal(raw, &index); err != nil {
		return nil, fmt.Errorf("contracts: %s's golden-masters/index.json is not an index: %w", repository, err)
	}
	if index.FormatVersion != 1 {
		return nil, fmt.Errorf("contracts: %s's golden-masters/index.json is formatVersion %d; this reads formatVersion 1", repository, index.FormatVersion)
	}
	if index.Provider == "" {
		return nil, fmt.Errorf("contracts: %s's golden-masters/index.json names no provider", repository)
	}
	return &GoldenMasters{Repository: repository, Application: index.Provider, fsys: fsys, dir: dir, index: index}, nil
}

// MustReadGoldenMasters is ReadGoldenMasters, failing t on an error.
func MustReadGoldenMasters(t *testing.T, fsys fs.FS, repository string) *GoldenMasters {
	t.Helper()
	g, err := ReadGoldenMasters(fsys, repository)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// Operation is one recorded (state, operation), as the index describes it.
type Operation struct {
	State       string
	Params      map[string]string
	OperationID string
	Method      string
	// Path is the route alone, each {param} a state param.
	Path string
	// Query is the recorded query, each name with its values in order.
	Query map[string][]string
	// ContentType is the request body's media type; "" when the index names none.
	ContentType string
	// Body is the recorded JSON request body, or a JSON string for a non-JSON
	// body (a form); nil when there is none.
	Body json.RawMessage
	// BinaryBody is a binary request body (bodyBase64), decoded.
	BinaryBody []byte
	Status     int
	File       string
	// ResponseHeaders are the response headers the provider recorded.
	ResponseHeaders map[string]string
	ids, instants   map[string]bool
	keys            map[string]bool
	// strings are the paths whose text is frozen in part.
	strings        map[string]bool
	listFilteredTo string
	events         []goldenEvent
}

var paramPattern = regexp.MustCompile(`\{([A-Za-z0-9_]+)\}`)

// HasParam tells whether template names a state param.
func (o Operation) HasParam(template string) bool { return paramPattern.MatchString(template) }

func (o Operation) substitute(template string, value func(string) string) (string, error) {
	var missing string
	out := paramPattern.ReplaceAllStringFunc(template, func(m string) string {
		name := m[1 : len(m)-1]
		if _, ok := o.Params[name]; !ok {
			missing = name
			return m
		}
		return value(name)
	})
	if missing != "" {
		return "", fmt.Errorf("contracts: golden master %s/%s: %s names {%s}, which the state's params do not hold", o.State, o.OperationID, template, missing)
	}
	return out, nil
}

// Example is template with each {param} replaced by the state's frozen example.
func (o Operation) Example(template string) string {
	s, err := o.substitute(template, func(n string) string { return o.Params[n] })
	if err != nil {
		panic(err)
	}
	return s
}

// Expression is template as a provider-state expression: {param} becomes ${param}.
func (o Operation) Expression(template string) string {
	s, err := o.substitute(template, func(n string) string { return "${" + n + "}" })
	if err != nil {
		panic(err)
	}
	return s
}

// ResponseHeader is a recorded response header, the name compared without case.
func (o Operation) ResponseHeader(name string) (string, bool) {
	for k, v := range o.ResponseHeaders {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return "", false
}

func (g *GoldenMasters) state(name string) *gmState {
	for i := range g.index.States {
		if g.index.States[i].Name == name {
			return &g.index.States[i]
		}
	}
	return nil
}

// Recorded tells whether the provider recorded operationID in state.
func (g *GoldenMasters) Recorded(state, operationID string) bool {
	_, err := g.Operation(state, operationID)
	return err == nil
}

// Operation is the index entry for one (state, operation).
func (g *GoldenMasters) Operation(state, operationID string) (Operation, error) {
	s := g.state(state)
	if s == nil {
		return Operation{}, fmt.Errorf("contracts: needs provider state '%s' for %s in %s: %s records no such state", state, operationID, g.Repository, g.Application)
	}
	for _, op := range s.Operations {
		if op.OperationID == operationID {
			return toOperation(s, op)
		}
	}
	return Operation{}, fmt.Errorf("contracts: needs provider state '%s' for %s in %s: %s records the state without the operation", state, operationID, g.Repository, g.Application)
}

func toOperation(s *gmState, op gmOperation) (Operation, error) {
	o := Operation{
		State: s.Name, Params: s.Params, OperationID: op.OperationID, Method: op.Method, Path: op.Path,
		Query: map[string][]string{}, Body: op.Body, Status: op.Status, File: op.File, events: op.Events,
		ResponseHeaders: op.ResponseHeaders, ids: map[string]bool{}, instants: map[string]bool{}, keys: map[string]bool{},
	}
	if o.Params == nil {
		o.Params = map[string]string{}
	}
	if string(o.Body) == "null" {
		o.Body = nil
	}
	if at := strings.IndexByte(o.Path, '?'); at >= 0 {
		// A recording made before the query was its own object: the same query, moved out.
		q, err := url.ParseQuery(o.Path[at+1:])
		if err != nil {
			return Operation{}, fmt.Errorf("contracts: golden master %s/%s: the path's query: %w", s.Name, op.OperationID, err)
		}
		for k, v := range q {
			o.Query[k] = append(o.Query[k], v...)
		}
		o.Path = o.Path[:at]
	}
	for k, v := range op.Query {
		switch v := v.(type) {
		case []any:
			for _, e := range v {
				o.Query[k] = append(o.Query[k], fmt.Sprint(e))
			}
		default:
			o.Query[k] = append(o.Query[k], fmt.Sprint(v))
		}
	}
	if op.ContentType != nil {
		o.ContentType = *op.ContentType
	}
	if op.BodyBase64 != nil {
		b, err := base64.StdEncoding.DecodeString(*op.BodyBase64)
		if err != nil {
			return Operation{}, fmt.Errorf("contracts: golden master %s/%s: bodyBase64: %w", s.Name, op.OperationID, err)
		}
		o.BinaryBody = b
	}
	strs := map[string]bool{}
	o.strings = strs
	for _, p := range op.Frozen.Strings {
		strs[p] = true
	}
	for _, p := range op.Frozen.IDs {
		// A path listed as a string too holds values that are not a bare UUID: a type match.
		if !strs[p] {
			o.ids[p] = true
		}
	}
	for _, p := range op.Frozen.Instants {
		o.instants[p] = true
	}
	for _, p := range op.Frozen.Keys {
		o.keys[p] = true
	}
	if op.Frozen.ListFilteredTo != nil {
		o.listFilteredTo = *op.Frozen.ListFilteredTo
	}
	return o, nil
}

// Answer is the recorded answer for one (state, operation), parsed.
func (g *GoldenMasters) Answer(state, operationID string) (any, error) {
	op, err := g.Operation(state, operationID)
	if err != nil {
		return nil, err
	}
	raw, err := fs.ReadFile(g.fsys, path.Join(g.dir, op.File))
	if err != nil {
		return nil, fmt.Errorf("contracts: %s's golden master %s cannot be read: %w", g.Application, op.File, err)
	}
	v, err := parseJSON(raw)
	if err != nil {
		return nil, fmt.Errorf("contracts: %s's golden master %s is not JSON: %w", g.Application, op.File, err)
	}
	return v, nil
}

// GoldenRow is one row of a consumer pact built from golden masters: which
// recorded answer, what caused the call, and what the consumer reads of it.
// The request comes from the recording, so a row does not repeat it.
type GoldenRow struct {
	// Trigger is what makes the call.
	Trigger Trigger
	// State and OperationID name the recording.
	State       string
	OperationID string
	// Variant tells two rows of one trigger and operation apart.
	Variant string
	// Client is the call site in this repository the row covers, as Guard
	// names it; empty for a row of a library kit.
	Client string
	// Consumes are the body paths the consumer reads, and so the only ones the
	// pact binds: dot-separated keys, [] for the elements of an array
	// (keys[].kid), JSONPath spelling ($.keys[*].kid) read the same, $ alone
	// the whole body, {param} in a key the state's example. Empty: the
	// consumer reads the status only, and the answer has no body.
	Consumes []string
	// Exact are the leaves, and the lists of leaves, whose recorded value the
	// pact binds exactly; each at or beneath a consumed path, crossing no array
	// but those KeepsElements names (names[].application then binds each
	// element's own value). A list (mentions, never mentions[]) is bound to the
	// recorded elements in their order, no more and no fewer: strings, numbers,
	// booleans and nulls, of one kind or mixed; an empty one stays empty. A list
	// holding an object or another list is refused: name it in KeepsElements.
	Exact []string
	// AnyLength are arrays whose length the pact must not pin (pins[].shas:
	// a provider that answers one or two versions per element). Same path
	// spelling as Consumes; * stands for any one object key. Such an array
	// is matched by type with no length (min 0, no max), its template merged
	// from every element the recording holds at any path the pattern names;
	// with no element recorded there the row fails. The Java kit's
	// GoldenInteraction#anyLength.
	AnyLength []string
	// KeepsElements are lists whose recorded elements the consumer gets as they
	// are, instead of copies of one template (names, where two recorded sources
	// must not arrive as two equal ones). Same path spelling as AnyLength. Each
	// element is bound by its own shape, so they may differ in their keys, hold
	// a null, or be of different kinds. The provider then has to answer as many
	// elements as recorded, each matching the recorded one at its place in the
	// consumed fields: by type, a frozen id or instant by its form, a null as
	// null, and by value only what Exact names. So elements of one shape may
	// come in any order. A list inside another one can be kept only when that
	// one is kept too. Refused: a list AnyLength or Exact names as well, the
	// list the recording filtered to its state (listFilteredTo: the provider may
	// answer more), a path that names no recorded list, and one with no element
	// recorded.
	KeepsElements []string
	// RequestHeaders are headers the consumer sends that the recording does
	// not hold (Authorization); {param} in a value is a provider-state expression.
	RequestHeaders map[string]string
	// ReadsHeaders are response headers the consumer reads; each must be recorded.
	ReadsHeaders []string
	// Query, when not nil, is the query the consumer sends instead of the
	// recorded one, each value exact: a library whose request is its own.
	Query map[string]string
	// Body, when set, is the request body the consumer sends instead of the
	// recorded one, with BodyType its media type: a library whose request is
	// its own (the recording's is the provider's fixture, not a promise about
	// callers), as the Java eventstream pact does it.
	Body     []byte
	BodyType string
	// Call makes the real call against the mock server at baseURL through the
	// consumer's real client, given the recording, and returns its error.
	Call func(ctx context.Context, baseURL string, recorded Operation) error
}

// Pact is the consumer pact of rows against this provider: ConsumerPact.Run
// runs it and Guard holds the code to it. Every row's recording must exist.
func (g *GoldenMasters) Pact(t *testing.T, consumerName string, via *Via, rows ...GoldenRow) ConsumerPact {
	t.Helper()
	p := ConsumerPact{Consumer: consumerName, Provider: g.Repository, Via: via}
	for _, r := range rows {
		row, err := g.row(r)
		if err != nil {
			t.Fatal(err)
		}
		p.Rows = append(p.Rows, row)
	}
	return p
}

func (g *GoldenMasters) row(r GoldenRow) (Row, error) {
	op, err := g.Operation(r.State, r.OperationID)
	if err != nil {
		return Row{}, err
	}
	for _, p := range r.Exact {
		if err := exactIsConsumed(p, r.Consumes, r.KeepsElements); err != nil {
			return Row{}, err
		}
	}
	if len(r.Consumes) == 0 && len(r.KeepsElements) > 0 {
		return Row{}, fmt.Errorf("contracts: golden master %s/%s: KeepsElements names '%s', but the row consumes nothing", op.State, op.OperationID, r.KeepsElements[0])
	}
	var answer any
	if len(r.Consumes) > 0 {
		recorded, err := g.Answer(r.State, r.OperationID)
		if err != nil {
			return Row{}, err
		}
		answer, err = responseBody(op, recorded, r.Consumes, r.Exact, r.AnyLength, r.KeepsElements)
		if err != nil {
			return Row{}, err
		}
	}
	answerHeaders := map[string]string{}
	for _, name := range r.ReadsHeaders {
		v, ok := op.ResponseHeader(name)
		if !ok {
			return Row{}, fmt.Errorf("contracts: golden master %s/%s: reads the response header %s, which the recording does not hold", op.State, op.OperationID, name)
		}
		answerHeaders[name] = v
	}
	var reqBody any
	if r.Body == nil && op.BinaryBody == nil && op.Body != nil && op.Body[0] != '"' {
		v, err := parseJSON(op.Body)
		if err != nil {
			return Row{}, fmt.Errorf("contracts: golden master %s/%s: the request body: %w", op.State, op.OperationID, err)
		}
		reqBody = requestValue(op, v)
	}
	params := map[string]any{}
	for k, v := range op.Params {
		params[k] = v
	}
	exchange := func(i *consumer.V4UnconfiguredInteraction) *consumer.V4InteractionWithResponse {
		build := func(b *consumer.V4RequestBuilder) {
			if r.Query != nil {
				for _, name := range sortedKeys(r.Query) {
					b.Query(name, matchers.S(r.Query[name]))
				}
			}
			for _, name := range sortedKeys(op.Query) {
				if r.Query != nil {
					break
				}
				var values []matchers.Matcher
				for _, v := range op.Query[name] {
					values = append(values, valueMatcher(op, v))
				}
				b.Query(name, values...)
			}
			for _, name := range sortedKeys(r.RequestHeaders) {
				b.Header(name, valueMatcher(op, r.RequestHeaders[name]))
			}
			switch {
			case r.Body != nil:
				b.Header("Content-Type", matchers.S(r.BodyType))
				if bytes.IndexByte(r.Body, 0) >= 0 {
					setBinaryRequestBody(b, r.BodyType, r.Body)
				} else {
					b.Body(r.BodyType, r.Body)
				}
			case op.BinaryBody != nil:
				ct := or(op.ContentType, "application/octet-stream")
				b.Header("Content-Type", matchers.S(ct))
				setBinaryRequestBody(b, ct, op.BinaryBody)
			case op.Body != nil && op.Body[0] == '"':
				// A form or another non-JSON body: the recorded text, each {param} its example.
				var text string
				_ = json.Unmarshal(op.Body, &text)
				ct := or(op.ContentType, "text/plain")
				b.Header("Content-Type", matchers.S(ct))
				if form, ok := formBody(op, ct, text); ok {
					b.Body(ct, form)
				} else {
					b.Body(ct, []byte(op.Example(text)))
				}
			case reqBody != nil:
				ct := or(op.ContentType, "application/json")
				b.Header("Content-Type", matchers.S(ct))
				b.JSONBody(reqBody)
			}
		}
		var req *consumer.V4InteractionWithRequest
		if op.HasParam(op.Path) {
			req = i.WithRequestPathMatcher(consumer.Method(op.Method), matchers.FromProviderState(op.Expression(op.Path), op.Example(op.Path)), build)
		} else {
			req = i.WithRequest(consumer.Method(op.Method), op.Path, build)
		}
		return req.WillRespondWith(op.Status, func(b *consumer.V4ResponseBuilder) {
			for _, name := range sortedKeys(answerHeaders) {
				b.Header(name, matchers.Term(answerHeaders[name], ".+"))
			}
			if answer != nil {
				b.Header("Content-Type", answerContentType(op))
				b.JSONBody(answer)
			}
		})
	}
	return Row{
		Trigger: r.Trigger, State: r.State, Params: params, OperationID: r.OperationID, Variant: r.Variant,
		Client: r.Client, Exchange: exchange,
		Call: func(ctx context.Context, baseURL string) error { return r.Call(ctx, baseURL, op) },
	}, nil
}

func or(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// formBody is a form body that names a {param} in a field value, given to the
// pact FFI as a JSON object of its fields in recorded order: the FFI writes it
// as form text and each {param} field as a provider-state generator at
// $.<field>, as the Java pact does. ok is false for any other body, which
// stays the recorded text.
func formBody(op Operation, contentType, text string) ([]byte, bool) {
	media := strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0])
	if !strings.EqualFold(media, "application/x-www-form-urlencoded") || !op.HasParam(text) {
		return nil, false
	}
	var out bytes.Buffer
	out.WriteByte('{')
	seen := map[string]bool{}
	for i, pair := range strings.Split(text, "&") {
		rawKey, rawValue, _ := strings.Cut(pair, "=")
		key, err := url.QueryUnescape(rawKey)
		if err != nil {
			return nil, false
		}
		value, err := url.QueryUnescape(rawValue)
		if err != nil {
			return nil, false
		}
		key = op.Example(key)
		if seen[key] {
			// A repeated field has no single JSON member: keep the text.
			return nil, false
		}
		seen[key] = true
		var field any = value
		if op.HasParam(value) {
			field = matchers.FromProviderState(op.Expression(value), op.Example(value))
		}
		k, _ := json.Marshal(key)
		v, err := json.Marshal(field)
		if err != nil {
			return nil, false
		}
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(k)
		out.WriteByte(':')
		out.Write(v)
	}
	out.WriteByte('}')
	return out.Bytes(), true
}

// valueMatcher is a request value: exact, or a provider-state expression when it names a param.
func valueMatcher(op Operation, v string) matchers.Matcher {
	if op.HasParam(v) {
		return matchers.FromProviderState(op.Expression(v), op.Example(v))
	}
	return matchers.S(v)
}

// answerContentType is the Content-Type matcher of a JSON answer: application/json.*,
// or the recorded media type followed by anything when it names another one.
func answerContentType(op Operation) matchers.Matcher {
	recorded, _ := op.ResponseHeader("Content-Type")
	media := strings.TrimSpace(strings.SplitN(recorded, ";", 2)[0])
	if media == "" || strings.EqualFold(media, "application/json") {
		return matchers.Term("application/json", "application/json.*")
	}
	return matchers.Term(recorded, regexp.QuoteMeta(media)+".*")
}

// requestValue is the recorded JSON request, values exact, a "{param}" value
// a provider-state expression. A member name recorded that way is the example.
func requestValue(op Operation, v any) any {
	switch v := v.(type) {
	case *object:
		out := map[string]any{}
		for _, k := range v.keys {
			out[op.Example(k)] = requestValue(op, v.vals[k])
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = requestValue(op, e)
		}
		return out
	case string:
		if op.HasParam(v) {
			return matchers.FromProviderState(op.Expression(v), op.Example(v))
		}
		return v
	default:
		return toPlain(v)
	}
}

// --- the consumed answer --------------------------------------------------------------------

var segmentPattern = regexp.MustCompile(`^([^\[\]]*)((?:\[\])*)$`)

// steps are one path's steps: a key, or "[]" for the elements of an array.
func steps(p string) ([]string, error) {
	s := strings.ReplaceAll(p, "[*]", "[]")
	if s == "$" {
		return nil, nil
	}
	switch {
	case strings.HasPrefix(s, "$."):
		s = s[2:]
	case strings.HasPrefix(s, "$["):
		s = s[1:]
	}
	var out []string
	for _, seg := range strings.Split(s, ".") {
		m := segmentPattern.FindStringSubmatch(seg)
		if m == nil || (m[1] == "" && m[2] == "") {
			return nil, fmt.Errorf("contracts: '%s' is not a path", p)
		}
		if m[1] != "" {
			out = append(out, m[1])
		}
		for range len(m[2]) / 2 {
			out = append(out, "[]")
		}
	}
	return out, nil
}

// internal is steps as the path the builder walks: $.a.b, $.a[*].b.
func internal(walk []string) string {
	var b strings.Builder
	b.WriteString("$")
	for _, s := range walk {
		if s == "[]" {
			b.WriteString("[*]")
		} else {
			b.WriteString("." + s)
		}
	}
	return b.String()
}

// exactIsConsumed holds the Exact path p to the consumed paths and to the lists
// KeepsElements names, the only ones it may cross.
func exactIsConsumed(p string, consumes, keepsElements []string) error {
	walk, err := steps(p)
	if err != nil {
		return err
	}
	if len(walk) == 0 {
		return fmt.Errorf("contracts: exact '%s' names the whole body; exact binds one value", p)
	}
	if walk[len(walk)-1] == "[]" {
		return fmt.Errorf("contracts: exact '%s' crosses an array, naming each of its elements; name the list itself, which binds all of them", p)
	}
	kept, err := pathPatterns(keepsElements)
	if err != nil {
		return err
	}
	for i, s := range walk {
		if s == "[]" && !anyMatches(kept, internal(walk[:i])) {
			return fmt.Errorf("contracts: exact '%s' crosses the array %s, where one recorded value cannot stand for every element; name that list in KeepsElements to bind each element's own", p, internal(walk[:i]))
		}
		if s == "*" {
			return fmt.Errorf("contracts: exact '%s' crosses a keyed object, where one recorded value cannot stand for every element", p)
		}
	}
	for _, c := range consumes {
		read, err := steps(c)
		if err != nil {
			return err
		}
		whole := len(read) == 0 || read[len(read)-1] != "[]"
		if whole && len(read) <= len(walk) && strings.Join(walk[:len(read)], "\x00") == strings.Join(read, "\x00") {
			return nil
		}
	}
	return fmt.Errorf("contracts: exact '%s' is not consumed; consume it (or a path above it) first", p)
}

// pick says which keys to keep, and what to keep in an array's elements.
type pick struct {
	whole    bool
	keys     map[string]*pick
	order    []string
	elements *pick
}

func newPick() *pick { return &pick{keys: map[string]*pick{}} }

func holds(v any, walk []string) bool {
	if len(walk) == 0 {
		return true
	}
	step, rest := walk[0], walk[1:]
	if step == "[]" {
		list, ok := v.([]any)
		if !ok {
			return false
		}
		if len(list) == 0 {
			return true // an empty array holds every path below it: nothing recorded to bind
		}
		for _, e := range list {
			if holds(e, rest) {
				return true
			}
		}
		return false
	}
	o, ok := v.(*object)
	if !ok {
		return false
	}
	child, ok := o.get(step)
	return ok && holds(child, rest)
}

// consumed is the recorded body cut down to the consumed paths.
func consumed(op Operation, body any, consumes []string) (any, error) {
	root := newPick()
	for _, c := range consumes {
		walk, err := steps(op.Example(c))
		if err != nil {
			return nil, err
		}
		if !holds(body, walk) {
			return nil, fmt.Errorf("contracts: golden master %s/%s: consumes '%s', which the recorded body does not hold", op.State, op.OperationID, c)
		}
		node := root
		for _, s := range walk {
			if s == "[]" {
				if node.elements == nil {
					node.elements = newPick()
				}
				node = node.elements
				continue
			}
			next, ok := node.keys[s]
			if !ok {
				next = newPick()
				node.keys[s] = next
				node.order = append(node.order, s)
			}
			node = next
		}
		if len(walk) == 0 || walk[len(walk)-1] != "[]" {
			node.whole = true
		}
	}
	return project(body, root), nil
}

func project(v any, node *pick) any {
	if node.whole || v == nil {
		return v
	}
	switch v := v.(type) {
	case []any:
		if node.elements == nil {
			return v
		}
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = project(e, node.elements)
		}
		return out
	case *object:
		out := newObject()
		for _, k := range node.order {
			if child, ok := v.get(k); ok {
				out.set(k, project(child, node.keys[k]))
			}
		}
		return out
	}
	return v
}

// --- the answer's matchers -------------------------------------------------------------------

// The matchers, as the Java kit reads them off the index, never off a value's
// shape: frozen.ids a UUID regex, frozen.instants an ISO-8601 regex, every
// other leaf a type match (an integer by "number"), frozen.listFilteredTo a
// minimum length ("contains", never "equals"), an array named in AnyLength no
// length (min 0), every other non-empty array its recorded length, its template
// the merge of every recorded element. Exact
// leaves and lists are the recorded value with no rule. An array named in
// KeepsElements has no rule either, which binds its length, and its elements
// carry theirs by index ($.names[0].path). Neither may be inside an array that
// has a rule: pact compares everything below one by type and binds no length
// there. What the Java kit expresses and this does not yet (a leaf null in some
// elements, a keyed object, an array whose elements disagree) fails naming the
// path.

const (
	isoInstant = `^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(:\d{2}(\.\d{1,9})?)?(Z|[+-]\d{2}:?\d{2})$`
	uuidRegex  = `^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`
)

type answerContext struct {
	op    Operation
	exact map[string]bool
	bound map[string]bool
	// anyLength are the AnyLength patterns, each with its merged template
	// (nil: no element recorded at any path it names).
	anyLength []*regexp.Regexp
	templates map[*regexp.Regexp]any
	// keeps are the KeepsElements patterns.
	keeps []*regexp.Regexp
}

// pathPatterns are the paths as patterns over internal paths.
func pathPatterns(paths []string) ([]*regexp.Regexp, error) {
	var out []*regexp.Regexp
	for _, p := range paths {
		re, err := anyLengthPattern(p)
		if err != nil {
			return nil, err
		}
		out = append(out, re)
	}
	return out, nil
}

func anyMatches(patterns []*regexp.Regexp, p string) bool {
	for _, re := range patterns {
		if re.MatchString(p) {
			return true
		}
	}
	return false
}

// anyLengthPattern is an AnyLength or KeepsElements path as a pattern over internal paths
// ($.pins[*].shas): [] any element, * any one object key.
func anyLengthPattern(p string) (*regexp.Regexp, error) {
	walk, err := steps(p)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString(`^\$`)
	for _, s := range walk {
		switch s {
		case "[]":
			b.WriteString(`\[\*\]`)
		case "*":
			b.WriteString(`\.[^.\[]+`)
		default:
			b.WriteString(`\.` + regexp.QuoteMeta(s))
		}
	}
	return regexp.Compile(b.String() + "$")
}

// collectElements appends every element of every array in v whose path
// matches re.
func collectElements(v any, p string, re *regexp.Regexp, out *[]any) {
	switch v := v.(type) {
	case []any:
		if re.MatchString(p) {
			*out = append(*out, v...)
		}
		for _, e := range v {
			collectElements(e, p+"[*]", re, out)
		}
	case *object:
		for _, k := range v.keys {
			collectElements(v.vals[k], p+"."+k, re, out)
		}
	}
}

// anyLengthTemplate is the merged template of the arrays at p when an
// AnyLength pattern names p (ok); an error when none was recorded.
func (c *answerContext) anyLengthTemplate(p string) (template any, ok bool, err error) {
	for _, re := range c.anyLength {
		if re.MatchString(p) {
			t := c.templates[re]
			if t == nil {
				return nil, true, c.unsupported(p, "an array with no length, and no element recorded at "+re.String()+" to take its template from")
			}
			return t, true, nil
		}
	}
	return nil, false, nil
}

func (c *answerContext) isAnyLength(p string) bool {
	return anyMatches(c.anyLength, p)
}

// refuse is an error about the recording's operation.
func (c *answerContext) refuse(format string, args ...any) error {
	return fmt.Errorf("contracts: golden master %s/%s: "+format, append([]any{c.op.State, c.op.OperationID}, args...)...)
}

// checkLists refuses what KeepsElements (paths) and Exact ask of a list in
// body that contradicts another option or the recording.
func (c *answerContext) checkLists(body any, paths []string) error {
	lists, elements := make([]int, len(paths)), make([]int, len(paths))
	var walk func(v any, p, unkept string) error
	walk = func(v any, p, unkept string) error {
		switch v := v.(type) {
		case *object:
			for _, k := range v.keys {
				if err := walk(v.vals[k], p+"."+k, unkept); err != nil {
					return err
				}
			}
		case []any:
			kept := false
			for i, re := range c.keeps {
				if re.MatchString(p) {
					kept = true
					lists[i]++
					elements[i] += len(v)
				}
			}
			switch {
			case c.exact[p] && c.isAnyLength(p):
				return c.refuse("%s is named in Exact, which binds its length, and in AnyLength, which does not; name it in one", p)
			case kept && c.isAnyLength(p):
				return c.refuse("%s is named in KeepsElements, which binds its length, and in AnyLength, which does not; name it in one", p)
			case kept && c.exact[p]:
				return c.refuse("%s is named in KeepsElements and in Exact, which keeps the elements already; name it in one", p)
			case kept && p == c.op.listFilteredTo:
				return c.refuse("KeepsElements names %s, the list the recording filtered to its state; the provider may answer more, so no element has a place", p)
			case kept && unkept != "":
				return c.refuse("KeepsElements names %s, which is inside the list %s; name that one in KeepsElements too", p, unkept)
			}
			if !kept && unkept == "" {
				unkept = p
			}
			for _, e := range v {
				if err := walk(e, p+"[*]", unkept); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(body, "$", ""); err != nil {
		return err
	}
	for i, p := range paths {
		if lists[i] == 0 {
			return c.refuse("KeepsElements names '%s', which is no list the consumed answer holds", p)
		}
		if elements[i] == 0 {
			return c.refuse("KeepsElements names '%s', of which no element is recorded, so there is none to keep", p)
		}
	}
	return nil
}

func responseBody(op Operation, recorded any, consumes, exact, anyLength, keepsElements []string) (any, error) {
	body, err := consumed(op, recorded, consumes)
	if err != nil {
		return nil, err
	}
	ctx := &answerContext{op: op, exact: map[string]bool{}, bound: map[string]bool{}, templates: map[*regexp.Regexp]any{}}
	if ctx.anyLength, err = pathPatterns(anyLength); err != nil {
		return nil, err
	}
	kept := make([]string, len(keepsElements))
	for i, k := range keepsElements {
		kept[i] = op.Example(k)
	}
	if ctx.keeps, err = pathPatterns(kept); err != nil {
		return nil, err
	}
	for _, e := range exact {
		walk, err := steps(op.Example(e))
		if err != nil {
			return nil, err
		}
		ctx.exact[internal(walk)] = true
	}
	if err := ctx.checkLists(body, kept); err != nil {
		return nil, err
	}
	for _, re := range ctx.anyLength {
		var elements []any
		collectElements(body, "$", re, &elements)
		if len(elements) > 0 {
			t, err := ctx.merge(elements, "$any")
			if err != nil {
				return nil, ctx.unsupported(re.String(), "an array with no length whose elements disagree ("+err.Error()+")")
			}
			ctx.templates[re] = t
		}
	}
	out, err := ctx.value(body, "$")
	if err != nil {
		return nil, err
	}
	for p := range ctx.exact {
		if !ctx.bound[p] {
			return nil, fmt.Errorf("contracts: golden master %s/%s: exact names %s, which the answer does not hold as a leaf or a list of leaves", op.State, op.OperationID, p)
		}
	}
	return out, nil
}

func (c *answerContext) unsupported(p, what string) error {
	return fmt.Errorf("contracts: golden master %s/%s: %s is %s, which the Go kit cannot express as a pact matcher yet", c.op.State, c.op.OperationID, p, what)
}

func (c *answerContext) value(v any, p string) (any, error) {
	switch v := v.(type) {
	case nil:
		return nil, nil
	case *object:
		if c.op.keys[p] {
			return nil, c.unsupported(p, "an object keyed by a frozen value")
		}
		out := map[string]any{}
		for _, k := range v.keys {
			child := p + "." + k
			if c.exact[child] {
				c.bound[child] = true
				if err := c.exactValue(v.vals[k], child); err != nil {
					return nil, err
				}
				out[k] = toPlain(v.vals[k])
				continue
			}
			m, err := c.value(v.vals[k], child)
			if err != nil {
				return nil, err
			}
			out[k] = m
		}
		return out, nil
	case []any:
		return c.array(v, p)
	default:
		return c.leaf(v, p)
	}
}

// exactValue refuses what Exact cannot bind at p.
func (c *answerContext) exactValue(v any, p string) error {
	if c.op.ids[p] || c.op.instants[p] || strings.Contains(p, "[*]") && c.op.strings[p] {
		return c.refuse("exact names %s, a frozen value that differs between runs", p)
	}
	list, ok := v.([]any)
	if !ok {
		if _, ok := v.(*object); ok {
			return c.refuse("exact names %s, which is no single string, number or boolean, nor a list of them", p)
		}
		return nil
	}
	if p == c.op.listFilteredTo {
		return c.refuse("exact names %s, the list the recording filtered to its state; the provider may answer more, so its elements cannot be bound exactly", p)
	}
	if elem := p + "[*]"; c.op.ids[elem] || c.op.instants[elem] || c.op.strings[elem] {
		return c.refuse("exact names %s, whose elements are frozen values that differ between runs", p)
	}
	for i, e := range list {
		switch e.(type) {
		case *object, []any:
			return c.refuse("exact names %s, whose element %d is no single string, number or boolean; name the list in KeepsElements, and in Exact the fields to bind", p, i)
		}
	}
	return nil
}

func (c *answerContext) leaf(v any, p string) (any, error) {
	if c.op.ids[p] || c.op.instants[p] {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("contracts: golden master %s/%s: frozen names %s, which holds no string", c.op.State, c.op.OperationID, p)
		}
		if c.op.ids[p] {
			return matchers.Term(s, uuidRegex), nil
		}
		return matchers.Term(s, isoInstant), nil
	}
	switch v := v.(type) {
	case json.Number:
		if strings.ContainsAny(string(v), ".eE") {
			// A fraction or an exponent: a type match, as the Java kit does.
			f, _ := v.Float64()
			return matchers.Like(f), nil
		}
		n, _ := v.Int64()
		return map[string]any{"pact:matcher:type": "number", "value": n}, nil
	case string, bool:
		return matchers.Like(v), nil
	}
	return nil, c.unsupported(p, fmt.Sprintf("a %T leaf", v))
}

func (c *answerContext) array(list []any, p string) (any, error) {
	elem := p + "[*]"
	if anyMatches(c.keeps, p) {
		// Each element by its own shape, in a list with no rule of its own.
		out := make([]any, len(list))
		for i, e := range list {
			var err error
			if out[i], err = c.value(e, elem); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	if t, ok, err := c.anyLengthTemplate(p); err != nil {
		return nil, err
	} else if ok {
		// No length: at least none, at most any, as the Java kit's anyLength.
		m, err := c.value(t, elem)
		if err != nil {
			return nil, err
		}
		return map[string]any{"pact:matcher:type": "type", "min": 0, "value": []any{m}}, nil
	}
	if len(list) == 0 {
		return []any{}, nil // nothing to build a template from: compared as exactly empty
	}
	template, err := c.merge(list, elem)
	if err != nil {
		return nil, c.unsupported(p, "an array whose elements disagree ("+err.Error()+")")
	}
	m, err := c.value(template, elem)
	if err != nil {
		return nil, err
	}
	examples := make([]any, len(list))
	for i := range examples {
		examples[i] = m
	}
	rule := map[string]any{"pact:matcher:type": "type", "min": len(list), "value": examples}
	if p != c.op.listFilteredTo {
		rule["max"] = len(list)
	}
	return rule, nil
}

// merge is the elements' common template: the same kind everywhere, objects
// with the same keys, no null. Anything else the Go kit does not express yet.
func merge(list []any) (any, error) {
	return (&answerContext{}).merge(list, "")
}

// merge as above, the elements at path p: an array beneath them that an
// AnyLength pattern names may differ in length, as its own template decides.
func (c *answerContext) merge(list []any, p string) (any, error) {
	var out any
	for i, e := range list {
		if i == 0 {
			out = e
			continue
		}
		var err error
		if out, err = c.mergeTwo(out, e, p); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (c *answerContext) mergeTwo(a, b any, p string) (any, error) {
	switch a := a.(type) {
	case nil:
		return nil, fmt.Errorf("null in some elements")
	case *object:
		o, ok := b.(*object)
		if !ok {
			return nil, fmt.Errorf("an object beside a %T", b)
		}
		if strings.Join(sortedStrings(a.keys), "\x00") != strings.Join(sortedStrings(o.keys), "\x00") {
			return nil, fmt.Errorf("elements carry different keys")
		}
		out := newObject()
		for _, k := range a.keys {
			v, err := c.mergeTwo(a.vals[k], o.vals[k], p+"."+k)
			if err != nil {
				return nil, err
			}
			out.set(k, v)
		}
		return out, nil
	case []any:
		l, ok := b.([]any)
		if ok && c.isAnyLength(p) {
			return a, nil
		}
		if !ok || len(l) != len(a) {
			return nil, fmt.Errorf("arrays of different lengths")
		}
		return a, nil
	default:
		if b == nil {
			return nil, fmt.Errorf("null in some elements")
		}
		if fmt.Sprintf("%T", a) != fmt.Sprintf("%T", b) {
			return nil, fmt.Errorf("a %T beside a %T", a, b)
		}
		return a, nil
	}
}

func sortedStrings(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}
