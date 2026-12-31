package contracts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"testing"
)

// ActionsLockFile records the commands of the document, their arguments and
// what each requires, relative to the repository root. QITS_GOLDEN_UPDATE=true
// writes it.
const ActionsLockFile = "docs/actions.lock.json"

// actionBreaks is where a document states a command it breaks on purpose, at
// its top level: "<command>" or "<command> <option>" and the reason.
const actionBreaks = "x-qits-action-breaks"

// checkActions holds the commands of the document (x-qits-action) to the rest
// of it, to the golden masters and to ActionsLockFile. A document without
// commands and without a lock file has nothing to check.
func checkActions(t *testing.T, doc openAPIDocument) {
	t.Helper()
	tree, err := openAPITree(doc.raw)
	if err != nil {
		t.Fatalf("contracts: %s is not YAML: %v", doc.file, err)
	}
	actions, err := ReadActions(doc.raw)
	if err != nil {
		t.Fatalf("contracts: %s is not YAML: %v", doc.file, err)
	}
	findings := append(actionFindings(tree, actions, doc.operations), groupFindings(tree, actions)...)
	for _, f := range findings {
		t.Errorf("contracts: %s: %s", doc.file, f)
	}
	if len(findings) == 0 { // the lock file never records a broken command
		for _, f := range checkActionsLock(filepath.Join(RepositoryRoot("."), ActionsLockFile), actions, asMap(tree[actionBreaks])) {
			t.Errorf("contracts: %s", f)
		}
	}
	if len(actions) == 0 {
		return
	}
	recorded := map[string]bool{}
	index, _, _ := readGoldenIndex(t, GoldenOptions{})
	for _, state := range index.States {
		for _, op := range state.Operations {
			if op.Status < 400 {
				recorded[op.OperationID] = true
			}
		}
	}
	for _, a := range actions {
		if !recorded[a.OperationID] {
			t.Errorf("contracts: %s: %s: no golden master records a success of %s", doc.file, a.name(), a.OperationID)
		}
	}
}

func (a *Action) name() string {
	return fmt.Sprintf("the command %q of %s %s", a.Command, a.Method, a.Path)
}

// actionFindings is what is wrong with the commands, apart from the lock file
// and the golden masters.
func actionFindings(tree map[string]any, actions []Action, operations []operation) []string {
	var out []string
	unknown := unknownActionFields(tree)
	claimed := map[string]*Action{}
	for i := range actions {
		a := &actions[i]
		if other, ok := claimed[a.Command]; ok {
			out = append(out, fmt.Sprintf("%s is also claimed by %s %s", a.name(), other.Method, other.Path))
		} else {
			claimed[a.Command] = a
		}
	}
	for i := range actions {
		a := &actions[i]
		find := func(format string, args ...any) {
			out = append(out, a.name()+": "+fmt.Sprintf(format, args...))
		}
		if unknown[i] != "" {
			find("%s", unknown[i])
		}
		for _, p := range a.Problems {
			find("%s", p)
		}
		if strings.TrimSpace(a.Summary) == "" {
			find("neither it nor the operation has a summary")
		}
		for _, key := range mapKeys(a.Args) {
			arg := a.Args[key]
			if arg.In != "" && arg.Fixed == nil && strings.TrimSpace(arg.Description) == "" {
				find("%s has no description", key)
			}
			if arg.Completes != "" {
				if why := cannotComplete(claimed, a, arg); why != "" {
					find("%s completes %q, %s", key, arg.Completes, why)
				}
			}
		}
		if name, ok := strings.CutPrefix(a.Stdin, "body."); ok {
			if s, ok := a.Body.Field(name); ok && strings.TrimSpace(s.Description()) == "" {
				find("%s has no description", a.Stdin)
			}
		}
		for _, f := range a.outputFindings() {
			find("%s", f)
		}
		if len(a.Problems) == 0 {
			for _, example := range a.Examples {
				if why := a.exampleFinding(example); why != "" {
					find("the example %q: %s", example, why)
				}
			}
		}
		for _, op := range operations {
			if op.method == a.Method && op.path == a.Path {
				if gap := op.gap(); gap != "" {
					find("the operation %s", gap)
				}
			}
		}
	}
	return out
}

// unknownActionFields says, per action in ReadActions' order, which field the
// format does not have. A client skips it; in a service's own document it is a
// typing error.
func unknownActionFields(tree map[string]any) []string {
	var out []string
	paths := asMap(tree["paths"])
	for _, path := range mapKeys(paths) {
		item := deref(tree, paths[path])
		for _, verb := range actionVerbs {
			for _, stated := range statedActions(asMap(item[verb])) {
				out = append(out, unknownField(stated, &Action{}))
			}
		}
	}
	return out
}

// unknownField names a field of stated that into does not have, or "".
func unknownField(stated, into any) string {
	raw, err := json.Marshal(stated)
	if err != nil {
		return ""
	}
	strict := json.NewDecoder(bytes.NewReader(raw))
	strict.DisallowUnknownFields()
	if err := strict.Decode(into); err != nil && strings.Contains(err.Error(), "unknown field") {
		return strings.TrimPrefix(err.Error(), "json: ")
	}
	return ""
}

// groupFindings is what is wrong with the document's x-qits-action-groups. A
// group without an entry is none: another service may state it.
func groupFindings(tree map[string]any, actions []Action) []string {
	const field = "x-qits-action-groups"
	stated := asMap(tree[field])
	if tree[field] != nil && stated == nil {
		return []string{field + " is no map"}
	}
	var out []string
	for _, words := range mapKeys(stated) {
		find := func(why string) { out = append(out, fmt.Sprintf("%s: %q: %s", field, words, why)) }
		if !slices.ContainsFunc(actions, func(a Action) bool { return strings.HasPrefix(a.Command, words+" ") }) {
			find("no command of this document belongs to it")
		}
		var g ActionGroup
		if why := unknownField(stated[words], &ActionGroup{}); why != "" {
			find(why)
		} else if err := remarshal(stated[words], &g); err != nil {
			find("it cannot be read: " + err.Error())
		} else if strings.TrimSpace(g.Summary) == "" && len(g.Notes) == 0 {
			find("it has neither a summary nor notes")
		}
	}
	return out
}

// exampleFinding is why line does not show a call of the command that works,
// or "". In a line with several calls of qits, one must be this command's.
func (a *Action) exampleFinding(line string) string {
	calls, err := shellCalls(line)
	if err != nil {
		return err.Error()
	}
	first := ""
	for _, call := range calls {
		if call.words[0] != "qits" {
			continue
		}
		why := a.callFinding(call)
		if why == "" {
			return ""
		}
		if first == "" {
			first = why
		}
	}
	if first == "" {
		return "it does not call qits"
	}
	return first
}

func (a *Action) callFinding(call shellCall) string {
	values, err := a.Parse(call.words[1:])
	if err != nil {
		return err.Error()
	}
	for _, key := range mapKeys(a.Args) {
		enum := a.Args[key].Value().Enum()
		for _, v := range values[key] {
			if enum != nil && !a.Args[key].isWord(v) && !slices.ContainsFunc(enum, func(e any) bool { return strings.EqualFold(fmt.Sprint(e), v) }) {
				return fmt.Sprintf("%s: %q is none of its values", a.Args[key].shownAs(), v)
			}
		}
	}
	empty := call.stdin == "" || call.stdin == "/dev/null"
	switch {
	case a.Stdin == "body" && call.stdin == "/dev/null": // it prints the schema
		return ""
	case a.Stdin != "" && a.Stdin != "body" && empty:
		return "it gives no text on stdin"
	}
	return a.Missing(values)
}

// shellCall is one command of a shell line. stdin is the file it reads, "|"
// for a pipe, or "".
type shellCall struct {
	words []string
	stdin string
}

// placeholder is a value to fill in, <repo>, and not a redirection.
var placeholder = regexp.MustCompile(`^<[A-Za-z][^\s<>]*>`)

// shellCalls splits a line as a shell does, as far as examples need it: quotes,
// backslashes, comments, redirections, and the commands between | ; & and line
// breaks. It expands nothing.
func shellCalls(line string) ([]shellCall, error) {
	var out []shellCall
	var call shellCall
	var word strings.Builder
	inWord, redirect := false, byte(0)
	endWord := func() {
		switch {
		case !inWord:
			return
		case redirect == 0:
			call.words = append(call.words, word.String())
		case redirect == '<':
			call.stdin = word.String()
		}
		word.Reset()
		inWord, redirect = false, 0
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == '\\' && i+1 < len(line):
			i++
			if line[i] != '\n' {
				word.WriteByte(line[i])
				inWord = true
			}
		case c == '\'' || c == '"':
			inWord = true
			for i++; i < len(line) && line[i] != c; i++ {
				if c == '"' && line[i] == '\\' && i+1 < len(line) && strings.IndexByte("\"\\$`", line[i+1]) >= 0 {
					i++
				}
				word.WriteByte(line[i])
			}
			if i == len(line) {
				return nil, fmt.Errorf("a quote is not closed")
			}
		case c == '#' && !inWord:
			for i+1 < len(line) && line[i+1] != '\n' {
				i++
			}
		case c == '<' && placeholder.MatchString(line[i:]):
			text := placeholder.FindString(line[i:])
			word.WriteString(text)
			inWord = true
			i += len(text) - 1
		case c == '<' || c == '>':
			if strings.Trim(word.String(), "0123456789") == "" { // the 2 of 2>
				word.Reset()
				inWord = false
			}
			endWord()
			redirect = c
			for i+1 < len(line) && strings.IndexByte("<>& ", line[i+1]) >= 0 {
				i++
			}
		case strings.IndexByte("|;&\n", c) >= 0:
			endWord()
			if len(call.words) > 0 {
				out = append(out, call)
			}
			call = shellCall{}
			if c == '|' {
				call.stdin = "|"
			}
		case c == ' ' || c == '\t':
			endWord()
		default:
			word.WriteByte(c)
			inWord = true
		}
	}
	endWord()
	if len(call.words) > 0 {
		out = append(out, call)
	}
	return out, nil
}

// cannotComplete is why the command arg.Completes offers no values for arg, or
// "". A command of another service cannot be checked here: it is one whose
// first word no command of this document has.
func cannotComplete(claimed map[string]*Action, by *Action, arg *Arg) string {
	a := claimed[arg.Completes]
	if a == nil {
		group := firstWord(arg.Completes)
		if commandName.MatchString(arg.Completes) && !slices.ContainsFunc(mapKeys(claimed), func(c string) bool { return firstWord(c) == group }) {
			return ""
		}
		return "which is no command of this document"
	}
	switch {
	case a.Method != "GET":
		return "which is no read"
	case len(a.Output.Columns) == 0:
		return "which has no first column to take the values from"
	case arg.Column != "" && !slices.ContainsFunc(a.Output.Columns, func(c string) bool { return columnHeading(c) == arg.Column }):
		return fmt.Sprintf("which has no column %q", arg.Column)
	case a.Stdin != "" || len(a.ExactlyOne) > 0:
		return "which needs input"
	}
	for _, key := range mapKeys(a.Args) {
		if needs := a.Args[key]; needs.Required && !by.sharesOption(needs, arg) {
			return "which requires " + key
		}
	}
	return ""
}

// sharesOption is whether the command has the option of needs besides arg, so
// that its value can be passed on.
func (a *Action) sharesOption(needs, arg *Arg) bool {
	for _, own := range a.Args {
		if own != arg && own.Option != "" && own.Option == needs.Option {
			return true
		}
	}
	return false
}

func firstWord(command string) string {
	word, _, _ := strings.Cut(command, " ")
	return word
}

// columnHeading is the table heading a client makes from an output column path
// (matching qits-platform-access-monorepo/internal/cli.heading).
func columnHeading(path string) string {
	var out strings.Builder
	before := ' '
	for _, r := range path {
		if r == '.' {
			r = ' '
		} else if unicode.IsUpper(r) && !unicode.IsUpper(before) && before != ' ' {
			out.WriteByte(' ')
		}
		out.WriteRune(unicode.ToUpper(r))
		before = r
	}
	return out.String()
}

// outputFindings holds the output's fields to the answer's schema.
func (a *Action) outputFindings() []string {
	o := a.Output
	if o.Rows == "" && len(o.Columns) == 0 && o.Text == "" && len(o.Warn) == 0 {
		return nil
	}
	if a.Answer.IsZero() {
		return []string{"it has an output, and the operation's 2xx answer has no schema"}
	}
	var out []string
	row, ok := a.Row()
	if !ok {
		out = append(out, fmt.Sprintf("output.rows %q is no list of the answer", o.Rows))
	}
	if o.Rows != "" && len(o.Columns) == 0 {
		out = append(out, "output.rows needs output.columns")
	}
	for _, column := range o.Columns {
		if _, found := row.Field(column); ok && !found {
			out = append(out, fmt.Sprintf("output.columns names %q, which is no field of a row", column))
		}
	}
	if o.Text != "" {
		if s, ok := a.Answer.Field(o.Text); !ok || s.Type() != "string" {
			out = append(out, fmt.Sprintf("output.text %q is no text field of the answer", o.Text))
		}
	}
	for _, field := range mapKeys(o.Warn) {
		if s, ok := a.Answer.Field(field); !ok || s.Type() != "boolean" {
			out = append(out, fmt.Sprintf("output.warn names %q, which is no boolean field of the answer", field))
		}
		if strings.TrimSpace(o.Warn[field]) == "" {
			out = append(out, fmt.Sprintf("output.warn has no text for %q", field))
		}
	}
	return out
}

type actionsLock struct {
	Version  int                      `json:"version"`
	Commands map[string]lockedCommand `json:"commands"`
}

type lockedCommand struct {
	Args       []lockedArg `json:"args,omitempty"`
	Stdin      string      `json:"stdin,omitempty"`
	ExactlyOne []string    `json:"exactlyOne,omitempty"`
}

// lockedArg is one argument under every name a caller may use: its options,
// and "<n>" for position n.
type lockedArg struct {
	Names    []string `json:"names"`
	Type     string   `json:"type"`
	Required bool     `json:"required,omitempty"`
}

func lockOf(actions []Action) actionsLock {
	lock := actionsLock{Version: 1, Commands: map[string]lockedCommand{}}
	for i := range actions {
		a := &actions[i]
		command := lockedCommand{}
		switch {
		case a.Stdin == "body":
			command.Stdin = "json"
		case a.Stdin != "":
			command.Stdin = "text"
		}
		for _, key := range mapKeys(a.Args) {
			arg := a.Args[key]
			names := arg.Options()
			if arg.Position > 0 {
				names = append(names, fmt.Sprintf("<%d>", arg.Position))
			}
			if len(names) == 0 { // a fixed value
				continue
			}
			slices.Sort(names)
			kind := arg.Type
			if kind == "boolean" && !arg.Switch() { // the file says boolean for a switch
				kind = "string"
			}
			command.Args = append(command.Args, lockedArg{Names: names, Type: kind, Required: arg.Required})
			if slices.Contains(a.ExactlyOne, key) {
				command.ExactlyOne = append(command.ExactlyOne, names[0])
			}
		}
		slices.SortFunc(command.Args, func(x, y lockedArg) int { return strings.Compare(x.Names[0], y.Names[0]) })
		slices.Sort(command.ExactlyOne)
		lock.Commands[a.Command] = command
	}
	return lock
}

// checkActionsLock compares the commands with the committed lock file, which
// is the earlier state: a break is refused also under QITS_GOLDEN_UPDATE=true,
// so the file never loses a command, an option or an optional argument without
// a reason in the document. No git history is needed.
func checkActionsLock(path string, actions []Action, stated map[string]any) []string {
	var out []string
	for _, key := range mapKeys(stated) {
		if reason, _ := stated[key].(string); strings.TrimSpace(reason) == "" {
			out = append(out, fmt.Sprintf("%s: %q has no reason", actionBreaks, key))
		}
	}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		if len(actions) == 0 {
			return out
		}
		raw, err = []byte("{}"), nil
	}
	if err != nil {
		return append(out, err.Error())
	}
	var before actionsLock
	if err := json.Unmarshal(raw, &before); err != nil {
		return append(out, fmt.Sprintf("%s cannot be read; restore the last commit's: %v", ActionsLockFile, err))
	}
	now := lockOf(actions)
	for _, b := range breaksBetween(before, now) {
		_, command := stated[b.command]
		_, option := stated[b.command+" "+b.name]
		if !command && !option {
			out = append(out, fmt.Sprintf("%s breaks its callers: %s. Undo it, or state %q with a reason under %s in the document",
				strings.TrimSpace(b.command+" "+b.name), b.why, strings.TrimSpace(b.command+" "+b.name), actionBreaks))
		}
	}
	if len(out) > 0 {
		return out
	}
	text, err := json.MarshalIndent(now, "", "  ")
	if err != nil {
		return []string{err.Error()}
	}
	if failure := checkFile(path, string(text)+"\n"); failure != "" {
		out = append(out, failure)
	}
	return out
}

// actionBreak is a change that fails a call which worked before. name is the
// option or position, or "" for the command as a whole.
type actionBreak struct{ command, name, why string }

func breaksBetween(before, now actionsLock) []actionBreak {
	var out []actionBreak
	for _, command := range mapKeys(before.Commands) {
		old := before.Commands[command]
		current, ok := now.Commands[command]
		if !ok {
			out = append(out, actionBreak{command, "", "the command is gone or renamed"})
			continue
		}
		find := func(name, why string) { out = append(out, actionBreak{command, name, why}) }
		named := map[string]lockedArg{}
		for _, arg := range current.Args {
			for _, name := range arg.Names {
				named[name] = arg
			}
		}
		wasRequired := map[string]bool{}
		for _, arg := range old.Args {
			for _, name := range arg.Names {
				wasRequired[name] = arg.Required
				found, ok := named[name]
				switch {
				case !ok:
					find(name, "it is gone or renamed")
				case (arg.Type == "boolean") != (found.Type == "boolean"):
					find(name, "it changed between a switch and an option with a value")
				case arg.Type == "array" && found.Type != "array":
					find(name, "it no longer repeats")
				}
			}
		}
		for _, arg := range current.Args {
			if arg.Required && !slices.ContainsFunc(arg.Names, func(name string) bool { return wasRequired[name] }) {
				find(arg.Names[0], "it is newly required")
			}
		}
		if old.Stdin != current.Stdin {
			find("", fmt.Sprintf("its stdin was %q and is %q", old.Stdin, current.Stdin))
		}
		if fits := func(name string) bool { return slices.Contains(old.ExactlyOne, name) || wasRequired[name] }; len(current.ExactlyOne) > 0 && !slices.ContainsFunc(current.ExactlyOne, fits) {
			find("", "it newly requires exactly one of "+strings.Join(current.ExactlyOne, ", "))
		}
	}
	return out
}
