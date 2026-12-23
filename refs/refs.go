// Package refs is the platform's one parser for mentions and logical ids
// (qits-3639): the text of a comment, a description or a commit message goes
// in, the references it makes come out, each with its kind, its place in the
// text and a normalised value.
//
// A kind of reference is a [Kind]: a name, a regular expression, a priority and
// a function that turns a match into a value. Kinds live in a [Registry], and
// the package-level [Register], [Scan] and [Mentions] work on the default one,
// which starts with the four built-ins:
//
//	release-request  <prefix>-rr-<n>   qits-ci-service-rr-12, qrels-rr-1
//	idea             <slug>-i-<n>      qits-i-12
//	                 idea:<uuid>       idea:0192f3a4-...
//	work-item        <slug>-<n>        qits-3639
//	mention          @name             @desk, @tok-workspace-agent-01a25c7f
//
// A new id kind is one [Register] call; no other code changes.
//
// [Scan] returns non-overlapping references in text order. Where two kinds
// match overlapping text the higher [Kind.Priority] wins (so
// "qits-ci-service-rr-12" is a release request and "qits-i-12" an idea, never a
// work item, and an "@name-12" is a mention), and at equal priority the earlier
// start wins. Inline code spans (`...`) and fenced code blocks (``` or ~~~) are
// skipped entirely.
//
// Go's regexp has no look-behind, so the built-in kinds check the characters
// around a match by hand: ids are word-bounded, and a mention is not preceded
// by a word character, '@' or '.', which keeps "a@b.c" from being a mention.
package refs

import (
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// The names of the built-in kinds.
const (
	KindReleaseRequest = "release-request"
	KindIdea           = "idea"
	KindWorkItem       = "work-item"
	KindMention        = "mention"
)

// Ref is one reference found in a text. Start and End are byte offsets into
// the scanned text; Text is text[Start:End] as written.
type Ref struct {
	Kind  string
	Text  string
	Start int
	End   int
	Value string
}

// Kind describes one kind of reference.
type Kind struct {
	// Name is the kind's name, as it appears in [Ref.Kind].
	Name string
	// Pattern finds the reference. Its submatches are handed to Value.
	Pattern *regexp.Regexp
	// Priority decides overlaps: the higher one wins.
	Priority int
	// Value derives [Ref.Value] from the submatches (m[0] is the whole match).
	// Nil means the match as written.
	Value func(m []string) string

	// accept, when set, is the by-hand check for what regexp cannot say: it
	// gets the whole text and the match's byte range.
	accept func(text string, start, end int) bool
	// priority, when set, is Priority for one match, from its submatches: for
	// a kind whose forms do not all rank the same.
	priority func(m []string) int
}

// Registry is a set of kinds. The zero value is empty; [NewRegistry] returns
// one holding the built-ins.
type Registry struct {
	mu    sync.RWMutex
	kinds []Kind
}

// NewRegistry returns a Registry holding the four built-in kinds.
func NewRegistry() *Registry {
	r := &Registry{}
	for _, k := range builtins() {
		r.Register(k)
	}
	return r
}

var defaultRegistry = NewRegistry()

// Register adds a kind to the default registry. A kind with the name of an
// existing one replaces it.
func Register(k Kind) { defaultRegistry.Register(k) }

// Scan scans text with the default registry.
func Scan(text string) []Ref { return defaultRegistry.Scan(text) }

// Mentions returns the values of the mention references in text with the
// default registry: lower-cased, deduplicated, in first-seen order.
func Mentions(text string) []string { return defaultRegistry.Mentions(text) }

// Register adds a kind. A kind with the name of an existing one replaces it.
// It panics on an empty name or a nil pattern: both are programming errors.
func (r *Registry) Register(k Kind) {
	if k.Name == "" || k.Pattern == nil {
		panic("refs: a kind needs a name and a pattern")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.kinds {
		if r.kinds[i].Name == k.Name {
			r.kinds[i] = k
			return
		}
	}
	r.kinds = append(r.kinds, k)
}

// Scan returns the references in text: non-overlapping, in text order, never
// inside inline code or a fenced block.
func (r *Registry) Scan(text string) []Ref {
	r.mu.RLock()
	kinds := append([]Kind(nil), r.kinds...)
	r.mu.RUnlock()

	masked := maskCode(text)
	var cands []candidate
	for ki, k := range kinds {
		pos := 0
		for pos <= len(masked) {
			loc := k.Pattern.FindStringSubmatchIndex(masked[pos:])
			if loc == nil {
				break
			}
			for i := range loc {
				if loc[i] >= 0 {
					loc[i] += pos
				}
			}
			s, e := loc[0], loc[1]
			if e == s {
				pos = s + 1
				continue
			}
			if k.accept == nil || k.accept(masked, s, e) {
				m := make([]string, len(loc)/2)
				for i := range m {
					if loc[2*i] >= 0 {
						m[i] = text[loc[2*i]:loc[2*i+1]]
					}
				}
				v := text[s:e]
				if k.Value != nil {
					v = k.Value(m)
				}
				prio := k.Priority
				if k.priority != nil {
					prio = k.priority(m)
				}
				cands = append(cands, candidate{Ref{Kind: k.Name, Text: text[s:e], Start: s, End: e, Value: v}, prio, ki})
			}
			// Step one rune on, so a rejected or overlapped start still lets
			// a later start inside this match be found.
			_, w := utf8.DecodeRuneInString(masked[s:])
			pos = s + w
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.prio != b.prio {
			return a.prio > b.prio
		}
		if a.Start != b.Start {
			return a.Start < b.Start
		}
		if a.End != b.End {
			return a.End > b.End
		}
		return a.order < b.order
	})
	var out []Ref
	for _, c := range cands {
		overlaps := false
		for _, o := range out {
			if c.Start < o.End && o.Start < c.End {
				overlaps = true
				break
			}
		}
		if !overlaps {
			out = append(out, c.Ref)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start < out[j].Start })
	return out
}

// Mentions returns the values of the mention references in text: lower-cased,
// deduplicated, in first-seen order.
func (r *Registry) Mentions(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, ref := range r.Scan(text) {
		if ref.Kind == KindMention && !seen[ref.Value] {
			seen[ref.Value] = true
			out = append(out, ref.Value)
		}
	}
	return out
}

type candidate struct {
	Ref
	prio  int
	order int
}

const (
	slugPattern = `[A-Za-z0-9][A-Za-z0-9-]*`
	uuidPattern = `[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}`
)

func builtins() []Kind {
	return []Kind{
		{
			// Two forms: the uuid (m[1]) and the logical id, whose value is
			// the id as written.
			Name:     KindIdea,
			Pattern:  regexp.MustCompile(`idea:(` + uuidPattern + `)|` + slugPattern + `-i-[0-9]{1,18}`),
			Priority: 40,
			Value: func(m []string) string {
				if m[1] == "" {
					return m[0]
				}
				return strings.ToLower(m[1])
			},
			accept: wordBounded,
			// The logical id beats a work item, but "@qits-i-12" stays a
			// mention, like "@name-12".
			priority: func(m []string) int {
				if m[1] == "" {
					return 15
				}
				return 40
			},
		},
		{
			Name:     KindReleaseRequest,
			Pattern:  regexp.MustCompile(slugPattern + `-rr-[0-9]{1,18}`),
			Priority: 30,
			accept:   wordBounded,
		},
		{
			Name:     KindMention,
			Pattern:  regexp.MustCompile(`@([A-Za-z0-9_]+(?:[-.][A-Za-z0-9_]+)*)`),
			Priority: 20,
			Value:    func(m []string) string { return strings.ToLower(m[1]) },
			accept: func(text string, start, _ int) bool {
				r, _ := utf8.DecodeLastRuneInString(text[:start])
				return start == 0 || !(isWord(r) || r == '@' || r == '.')
			},
		},
		{
			Name:     KindWorkItem,
			Pattern:  regexp.MustCompile(slugPattern + `-[0-9]{1,18}`),
			Priority: 10,
			accept:   wordBounded,
		},
	}
}

func isWord(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func isIDChar(r rune) bool { return isWord(r) || r == '-' }

// wordBounded: the match is neither preceded nor followed by an id character.
func wordBounded(text string, start, end int) bool {
	if start > 0 {
		if r, _ := utf8.DecodeLastRuneInString(text[:start]); isIDChar(r) {
			return false
		}
	}
	if end < len(text) {
		if r, _ := utf8.DecodeRuneInString(text[end:]); isIDChar(r) {
			return false
		}
	}
	return true
}

// maskCode returns text with every code byte (inline spans and fenced blocks,
// fences included) replaced by a space, newlines kept, so offsets stay valid.
func maskCode(text string) string {
	if !strings.ContainsAny(text, "`~") {
		return text
	}
	b := []byte(text)
	blank := func(s, e int) {
		for i := s; i < e; i++ {
			if b[i] != '\n' {
				b[i] = ' '
			}
		}
	}
	// Pass 1: fenced blocks, line by line. Segments outside them are kept.
	type seg struct{ s, e int }
	var plain []seg
	segStart := 0
	var fenceCh byte
	fenceLen, fenceBegin := 0, 0
	for ls := 0; ls < len(text); {
		le := strings.IndexByte(text[ls:], '\n')
		next := len(text)
		if le < 0 {
			le = len(text)
		} else {
			le += ls
			next = le + 1
		}
		ch, n, rest := fenceOf(text[ls:le])
		switch {
		case fenceCh == 0 && n >= 3 && (ch != '`' || !strings.Contains(rest, "`")):
			plain = append(plain, seg{segStart, ls})
			fenceCh, fenceLen, fenceBegin = ch, n, ls
		case fenceCh != 0 && ch == fenceCh && n >= fenceLen && strings.TrimSpace(rest) == "":
			blank(fenceBegin, le)
			fenceCh = 0
			segStart = next
		}
		ls = next
	}
	if fenceCh != 0 {
		blank(fenceBegin, len(text))
	} else {
		plain = append(plain, seg{segStart, len(text)})
	}
	// Pass 2: inline code spans in what is left.
	for _, sg := range plain {
		for i := sg.s; i < sg.e; {
			if text[i] != '`' {
				i++
				continue
			}
			j := i
			for j < sg.e && text[j] == '`' {
				j++
			}
			n := j - i
			closeAt := -1
			for k := j; k < sg.e; {
				if text[k] != '`' {
					k++
					continue
				}
				m := k
				for m < sg.e && text[m] == '`' {
					m++
				}
				if m-k == n {
					closeAt = m
					break
				}
				k = m
			}
			if closeAt < 0 {
				i = j
				continue
			}
			blank(i, closeAt)
			i = closeAt
		}
	}
	return string(b)
}

// fenceOf reports the fence a line opens or closes: its character, its length
// (0 if the line is no fence) and the rest of the line. Up to three spaces of
// indent are allowed.
func fenceOf(line string) (ch byte, n int, rest string) {
	i := 0
	for i < len(line) && i < 4 && line[i] == ' ' {
		i++
	}
	if i > 3 || i >= len(line) || (line[i] != '`' && line[i] != '~') {
		return 0, 0, ""
	}
	ch = line[i]
	j := i
	for j < len(line) && line[j] == ch {
		j++
	}
	return ch, j - i, line[j:]
}
