package contracts

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// freezer replaces what differs between two runs of the same provider state
// with stable stand-ins, by the Java recorders' Freezer rules, so a golden
// master compares equal across runs and across implementations:
//
//   - UUIDs become 00000000-0000-4000-8000-<n>, inside text too. Numbers go in
//     order of first sight: the state's params first, in key order, and a param
//     whose value is a UUID keeps the number the committed index froze it to.
//   - Commit shas (40 lower-case hex digits) become <n> in 40 hex digits. Java
//     has no such rule; the Go providers' masters rely on it.
//   - The unique tokens a state put into names become an 8-digit hex counter,
//     numbered by first appearance in one left-to-right pass: in string values,
//     in member names and in params.
//   - Instants become 2026-01-01T00:00:00Z: a string that is one, and an
//     instant inside longer text, frozen in place.
//
// A UUID in a member name cannot be frozen, as in Java: value refuses it.
type freezer struct {
	ids     map[string]string
	highest int
	shas    map[string]string
	// tokens are the state's unique tokens in the order handed over; frozen
	// holds those met so far.
	tokens []string
	frozen map[string]string
}

var (
	uuidPattern    = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	wholeUUID      = regexp.MustCompile(`^` + uuidPattern.String() + `$`)
	instantInText  = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]\d{2}:\d{2})`)
	instantPattern = regexp.MustCompile(`^` + instantInText.String() + `$`)
	shaPattern     = regexp.MustCompile(`[0-9a-fA-F]{40,}`)
	frozenIDForm   = regexp.MustCompile(`^00000000-0000-4000-8000-([0-9a-f]{12})$`)
	plainKey       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// FrozenInstant is what every instant freezes to.
const FrozenInstant = "2026-01-01T00:00:00Z"

func frozenID(n int) string   { return fmt.Sprintf("00000000-0000-4000-8000-%012x", n) }
func frozenSHA(n int) string  { return fmt.Sprintf("%040x", n) }
func isInstant(s string) bool { return instantPattern.MatchString(s) }

// newFreezer freezes with the state's unique tokens; none is the rule set of a
// state that has none.
func newFreezer(tokens ...string) *freezer {
	f := &freezer{ids: map[string]string{}, shas: map[string]string{}, frozen: map[string]string{}}
	seen := map[string]bool{}
	for _, tok := range tokens {
		if !seen[tok] {
			seen[tok] = true
			f.tokens = append(f.tokens, tok)
		}
	}
	return f
}

// seed sees the state's params first: a param whose value is a UUID, and
// whose committed value is exactly a frozen id, keeps that number unless its
// UUID is numbered already or another one holds it; then the ids and shas of
// every param, in key order.
func (f *freezer) seed(params, committed map[string]string) {
	keys := sortedKeys(params)
	for _, k := range keys {
		if !wholeUUID.MatchString(params[k]) {
			continue
		}
		n := frozenNumber(committed[k])
		id := strings.ToLower(params[k])
		if n <= 0 || f.ids[id] != "" || f.taken(frozenID(n)) {
			continue
		}
		f.ids[id] = frozenID(n)
		f.highest = max(f.highest, n)
	}
	for _, k := range keys {
		f.freezeIDs(params[k])
	}
}

func (f *freezer) taken(frozen string) bool {
	for _, v := range f.ids {
		if v == frozen {
			return true
		}
	}
	return false
}

// frozenNumber is the n of a value that is exactly frozenID(n), or 0.
func frozenNumber(committed string) int {
	m := frozenIDForm.FindStringSubmatch(committed)
	if m == nil {
		return 0
	}
	n, err := strconv.ParseInt(m[1], 16, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return int(n)
}

// freezeIDs freezes the ids and shas inside a string.
func (f *freezer) freezeIDs(s string) string {
	s = uuidPattern.ReplaceAllStringFunc(s, func(id string) string {
		id = strings.ToLower(id)
		if v, ok := f.ids[id]; ok {
			return v
		}
		f.highest++
		f.ids[id] = frozenID(f.highest)
		return f.ids[id]
	})
	return shaPattern.ReplaceAllStringFunc(s, func(m string) string {
		if len(m) != 40 || strings.ToLower(m) != m {
			return m
		}
		if v, ok := f.shas[m]; ok {
			return v
		}
		f.shas[m] = frozenSHA(len(f.shas) + 1)
		return f.shas[m]
	})
}

// freezeTokens replaces each unique token in one left-to-right pass over s,
// so two tokens in one string number in reading order and a replacement is
// never scanned again. Of two tokens starting at the same place, the one
// handed over first wins.
func (f *freezer) freezeTokens(s string) string {
	if len(f.tokens) == 0 {
		return s
	}
	var out strings.Builder
	from := 0
	for {
		at, earliest := -1, ""
		for _, tok := range f.tokens {
			if i := strings.Index(s[from:], tok); i >= 0 && (at < 0 || from+i < at) {
				at, earliest = from+i, tok
			}
		}
		if at < 0 {
			out.WriteString(s[from:])
			return out.String()
		}
		if _, ok := f.frozen[earliest]; !ok {
			f.frozen[earliest] = fmt.Sprintf("%08x", len(f.frozen)+1)
		}
		out.WriteString(s[from:at])
		out.WriteString(f.frozen[earliest])
		from = at + len(earliest)
	}
}

// param is a param's frozen form: its ids, shas and tokens.
func (f *freezer) param(s string) string { return f.freezeTokens(f.freezeIDs(s)) }

// text is a string value's frozen form: an instant, or its ids, shas and
// tokens with every instant inside it frozen in place.
func (f *freezer) text(s string) string {
	if isInstant(s) {
		return FrozenInstant
	}
	return instantInText.ReplaceAllString(f.param(s), FrozenInstant)
}

// value freezes a JSON value. A member name has its tokens frozen; one that
// holds a UUID is an error, since no consumer could match what it froze to.
func (f *freezer) value(v any) (any, error) { return f.walk(v, "$") }

func (f *freezer) walk(v any, path string) (any, error) {
	switch t := v.(type) {
	case string:
		return f.text(t), nil
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			fv, err := f.walk(e, path+"[*]")
			if err != nil {
				return nil, err
			}
			out[i] = fv
		}
		return out, nil
	case *object:
		out := newObject()
		for _, k := range t.keys {
			if uuidPattern.MatchString(k) {
				return nil, fmt.Errorf("contracts: a UUID in a member name cannot be frozen: %s / %s", path, k)
			}
			fk, child := f.freezeTokens(k), path+".*"
			if fk == k {
				child = path + segment(k)
			}
			fv, err := f.walk(t.vals[k], child)
			if err != nil {
				return nil, err
			}
			out.set(fk, fv)
		}
		return out, nil
	}
	return v, nil
}

// segment is a member name as a JSONPath step.
func segment(key string) string {
	if plainKey.MatchString(key) {
		return "." + key
	}
	return "['" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(key) + "']"
}

// stringParams is params as strings, for freezing and for expanding templates.
func stringParams(params map[string]any) map[string]string {
	out := make(map[string]string, len(params))
	for k, v := range params {
		out[k] = fmt.Sprint(v)
	}
	return out
}
