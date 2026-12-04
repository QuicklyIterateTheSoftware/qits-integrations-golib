package contracts

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// freezer replaces what differs between two runs of the same provider state
// with stable stand-ins, as the Java recorders' Freezer does, so a golden
// master compares equal across runs and across implementations: UUIDs become
// 00000000-0000-4000-8000-<n>, commit shas <n> in 40 hex digits, instants
// 2026-01-01T00:00:00Z. Numbers go in order of first sight; the state's params
// are seen first, in key order, and an id the committed index already froze
// keeps its number.
type freezer struct {
	ids     map[string]string
	highest int
	shas    map[string]string
}

var (
	uuidPattern    = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	instantPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]\d{2}:\d{2})$`)
	shaPattern     = regexp.MustCompile(`[0-9a-fA-F]{40,}`)
	frozenIDForm   = regexp.MustCompile(`^00000000-0000-4000-8000-([0-9a-f]{12})$`)
)

// FrozenInstant is what every instant freezes to.
const FrozenInstant = "2026-01-01T00:00:00Z"

func frozenID(n int) string   { return fmt.Sprintf("00000000-0000-4000-8000-%012x", n) }
func frozenSHA(n int) string  { return fmt.Sprintf("%040x", n) }
func newFreezer() *freezer    { return &freezer{ids: map[string]string{}, shas: map[string]string{}} }
func isInstant(s string) bool { return instantPattern.MatchString(s) }

// seed sees the state's params first: a UUID the committed index froze to a
// number keeps that number; then every param, in key order.
func (f *freezer) seed(params, committed map[string]string) {
	keys := sortedKeys(params)
	for _, k := range keys {
		raw := uuidPattern.FindAllString(params[k], -1)
		numbers := frozenNumbers(committed[k])
		if len(raw) == 0 || len(raw) != len(numbers) {
			continue
		}
		for i, id := range raw {
			id = strings.ToLower(id)
			want := frozenID(numbers[i])
			if _, ok := f.ids[id]; ok || f.taken(want) {
				continue
			}
			f.ids[id] = want
			f.highest = max(f.highest, numbers[i])
		}
	}
	for _, k := range keys {
		f.text(params[k])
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

func frozenNumbers(committed string) []int {
	var out []int
	for _, id := range uuidPattern.FindAllString(committed, -1) {
		m := frozenIDForm.FindStringSubmatch(id)
		if m == nil {
			return nil
		}
		n, err := strconv.ParseInt(m[1], 16, 64)
		if err != nil || n <= 0 {
			return nil
		}
		out = append(out, int(n))
	}
	return out
}

// text freezes the ids and shas inside a string.
func (f *freezer) text(s string) string {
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

// value freezes a JSON value.
func (f *freezer) value(v any) any {
	switch t := v.(type) {
	case string:
		if isInstant(t) {
			return FrozenInstant
		}
		return f.text(t)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = f.value(e)
		}
		return out
	case *object:
		out := newObject()
		for _, k := range t.keys {
			out.set(k, f.value(t.vals[k]))
		}
		return out
	}
	return v
}

// stringParams is params as strings, for freezing and for expanding templates.
func stringParams(params map[string]any) map[string]string {
	out := make(map[string]string, len(params))
	for k, v := range params {
		out[k] = fmt.Sprint(v)
	}
	return out
}
