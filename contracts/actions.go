package contracts

// This file is the same in actions and contracts (only the package line
// differs): the packages of this module never import each other, so the
// domain stays in go.mod alone. actionscopy_test.go in the root holds the
// copies equal.

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

// ActionVersion is the newest version of x-qits-action this code knows; it
// reads the earlier ones too. A new field that an older client may skip does
// not raise it. One that it must not skip does, and a command states that
// version only when it uses the field: an older client then leaves out this
// command alone.
const ActionVersion = 2

const mergePatch = "application/merge-patch+json"

// Action is one CLI command, as x-qits-action states it on an operation of an
// OpenAPI document. The README describes each field. The fields without a JSON
// name are what the document says of the operation.
type Action struct {
	Version    int             `json:"version"`
	Command    string          `json:"command"`
	Summary    string          `json:"summary"`
	Notes      []string        `json:"notes"`
	Examples   []string        `json:"examples"`
	Args       map[string]*Arg `json:"args"`
	Stdin      string          `json:"stdin"`
	ExactlyOne []string        `json:"exactlyOne"`
	Confirm    string          `json:"confirm"`
	Timeout    ActionTimeout   `json:"timeout"`
	Output     ActionOutput    `json:"output"`

	OperationID string `json:"-"`
	Method      string `json:"-"`
	Path        string `json:"-"`
	// Body is the request body and BodyType its media type; "" without one.
	Body         Schema `json:"-"`
	BodyType     string `json:"-"`
	BodyRequired bool   `json:"-"`
	// Answer is the body of the first 2xx answer and AnswerType its media type.
	Answer     Schema `json:"-"`
	AnswerType string `json:"-"`
	// Problems say why the command cannot be built. A client leaves out a
	// command that has any.
	Problems []string `json:"-"`
}

// Arg is one parameter or body field of the operation. Its key in Action.Args
// is the parameter's name, or "body." and the path of the field.
type Arg struct {
	Option    string `json:"option"`
	Position  int    `json:"position"`
	Required  bool   `json:"required"` // also set when the document requires it
	Default   any    `json:"default"`
	Fixed     any    `json:"fixed"`
	Negate    bool   `json:"negate"`
	Words     bool   `json:"words"`
	Label     string `json:"label"`
	Completes string `json:"completes"`
	Column    string `json:"column"`
	// Values are words the caller may give, in any case, and what each sends.
	// Blank sends a blank text, which else counts as not given. Both since
	// version 2.
	Values map[string]any `json:"values"`
	Blank  bool           `json:"blank"`

	Key string `json:"-"`
	// In is path, query, header, cookie or body; Name is the parameter's name
	// or the path of the body field.
	In   string `json:"-"`
	Name string `json:"-"`
	// Type is string, integer, number, boolean (see Switch) or array (repeats).
	Type        string `json:"-"`
	Description string `json:"-"`
	Schema      Schema `json:"-"`
}

// ActionOutput says what the table shows. Paths use dots.
type ActionOutput struct {
	Rows    string            `json:"rows"`
	Columns []string          `json:"columns"`
	Text    string            `json:"text"`
	Warn    map[string]string `json:"warn"`
}

// ActionTimeout is a Go duration such as "620s".
type ActionTimeout time.Duration

func (d *ActionTimeout) UnmarshalJSON(raw []byte) error {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return err
	}
	parsed, err := time.ParseDuration(text)
	if err == nil && parsed <= 0 {
		err = fmt.Errorf("the timeout %q is not positive", text)
	}
	*d = ActionTimeout(parsed)
	return err
}

var (
	commandName = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*( [a-z][a-z0-9]*(-[a-z0-9]+)*)*$`)
	labelName   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*([ -][A-Za-z0-9]+)*$`)
	optionName  = regexp.MustCompile(`^--[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	actionVerbs = []string{"get", "put", "post", "delete", "patch", "head", "options"}
)

// ReadActions reads the commands of an OpenAPI document, YAML or JSON, sorted
// by path and method. It skips fields it does not know, so an older client can
// read a newer document.
func ReadActions(raw []byte) ([]Action, error) {
	doc, err := openAPITree(raw)
	if err != nil {
		return nil, err
	}
	var out []Action
	paths := asMap(doc["paths"])
	for _, path := range mapKeys(paths) {
		item := deref(doc, paths[path])
		for _, verb := range actionVerbs {
			operation := asMap(item[verb])
			for _, stated := range statedActions(operation) {
				a := Action{Version: 1}
				if err := remarshal(stated, &a); err != nil {
					a.Problems = append(a.Problems, "it cannot be read: "+err.Error())
				}
				a.Method, a.Path = strings.ToUpper(verb), path
				a.OperationID, _ = operation["operationId"].(string)
				a.resolve(doc, item, operation)
				out = append(out, a)
			}
		}
	}
	return out, nil
}

// ActionGroup is the help of a group of commands, as x-qits-action-groups
// states it at the top level of the document. Several documents may state the
// same group; the README says how a client joins them.
type ActionGroup struct {
	Summary string   `json:"summary"`
	Notes   []string `json:"notes"`

	// Problems say why the entry cannot be read. A client leaves it out.
	Problems []string `json:"-"`
}

// ReadActionGroups reads the groups of an OpenAPI document by their words,
// "targets docker".
func ReadActionGroups(raw []byte) (map[string]ActionGroup, error) {
	doc, err := openAPITree(raw)
	if err != nil {
		return nil, err
	}
	out := map[string]ActionGroup{}
	for words, stated := range asMap(doc["x-qits-action-groups"]) {
		var g ActionGroup
		if err := remarshal(stated, &g); err != nil {
			g.Problems = []string{"it cannot be read: " + err.Error()}
		}
		out[words] = g
	}
	return out, nil
}

// openAPITree is the document as maps with string keys, whatever YAML made of
// them (a response code may be a number).
func openAPITree(raw []byte) (map[string]any, error) {
	var tree any
	if err := yaml.Unmarshal(raw, &tree); err != nil {
		return nil, err
	}
	return asMap(stringKeys(tree)), nil
}

func stringKeys(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k := range v {
			v[k] = stringKeys(v[k])
		}
	case map[any]any:
		out := make(map[string]any, len(v))
		for k := range v {
			out[fmt.Sprint(k)] = stringKeys(v[k])
		}
		return out
	case []any:
		for i := range v {
			v[i] = stringKeys(v[i])
		}
	}
	return v
}

// statedActions are the operation's x-qits-action: one, or a list when the
// operation is several commands.
func statedActions(operation map[string]any) []any {
	switch stated := operation["x-qits-action"].(type) {
	case nil:
		return nil
	case []any:
		return stated
	default:
		return []any{stated}
	}
}

func remarshal(from, to any) error {
	raw, err := json.Marshal(from)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, to)
}

// resolve adds what the document says of the operation, and the problems.
func (a *Action) resolve(doc, item, operation map[string]any) {
	problem := func(format string, args ...any) { a.Problems = append(a.Problems, fmt.Sprintf(format, args...)) }
	if a.Version < 1 || a.Version > ActionVersion {
		problem("version %d is not known; this code knows 1 to %d", a.Version, ActionVersion)
		return
	}
	if !commandName.MatchString(a.Command) {
		problem("command %q is not lower-case words", a.Command)
	}
	if a.Summary == "" {
		a.Summary, _ = operation["summary"].(string)
	}
	body := deref(doc, operation["requestBody"])
	a.BodyRequired, _ = body["required"].(bool)
	a.BodyType, a.Body = content(doc, body)
	// A PATCH that takes both is a merge patch: null clears a field.
	if patch, ok := asMap(body["content"])[mergePatch]; ok && a.Method == "PATCH" {
		a.BodyType, a.Body = mergePatch, Schema{asMap(asMap(patch)["schema"]), doc}
	}
	responses := asMap(operation["responses"])
	for _, code := range mapKeys(responses) {
		if strings.HasPrefix(code, "2") {
			a.AnswerType, a.Answer = content(doc, deref(doc, responses[code]))
			break
		}
	}

	parameters := map[string]map[string]any{}
	for _, of := range []map[string]any{item, operation} {
		list, _ := of["parameters"].([]any)
		for _, p := range list {
			p := deref(doc, p)
			name, _ := p["name"].(string)
			parameters[name] = p
		}
	}

	if a.Args == nil {
		a.Args = map[string]*Arg{}
	}
	options, positions := map[string]string{}, map[int]string{}
	last := 0
	for _, key := range mapKeys(a.Args) {
		arg := a.Args[key]
		if arg == nil { // "kind:" with nothing after it
			arg = &Arg{}
			a.Args[key] = arg
		}
		arg.Key = key
		if !arg.find(parameters, a.Body, doc) {
			problem("%s is no parameter or body field of the operation", key)
			continue
		}
		if why := arg.wrong(); why != "" {
			problem("%s: %s", key, why)
		}
		if a.Version < 2 && (arg.Values != nil || arg.Blank) {
			problem("%s: values and blank need version: 2, so that an older client leaves the command out", key)
		}
		if slices.Contains(a.ExactlyOne, key) {
			arg.Required = false
		}
		for _, option := range arg.Options() {
			if _, ok := clientOptions[option]; ok && option != "--version" { // -V is left for the client's
				problem("%s: every command has its own %s", key, option)
			}
			if other, ok := options[option]; ok {
				problem("%s and %s are both %s", other, key, option)
			}
			options[option] = key
		}
		if arg.Position > 0 {
			if other, ok := positions[arg.Position]; ok {
				problem("%s and %s are both at position %d", other, key, arg.Position)
			}
			positions[arg.Position] = key
			last = max(last, arg.Position)
		}
	}
	optional := ""
	for i := 1; i <= last; i++ {
		key, ok := positions[i]
		if !ok {
			problem("position %d is missing", i)
			continue
		}
		if a.Args[key].Words && i != last {
			problem("%s: words must be the last position", key)
		}
		if !a.Args[key].Required {
			optional = key
		} else if optional != "" {
			problem("%s is required and stands after %s, which is not", key, optional)
		}
	}

	field, isField := strings.CutPrefix(a.Stdin, "body.")
	switch {
	case a.Stdin == "":
	case a.Body.IsZero():
		problem("stdin is %s, and the operation has no body", a.Stdin)
	case isField:
		if s, ok := a.Body.Field(field); !ok || s.Type() != "string" {
			problem("stdin is %s, which is no text field of the body", a.Stdin)
		}
		if _, ok := a.Args[a.Stdin]; ok {
			problem("%s is both stdin and an argument", a.Stdin)
		}
	case a.Stdin != "body":
		problem("stdin %q is neither body nor body.<field>", a.Stdin)
	default:
		for _, key := range mapKeys(a.Args) {
			if a.Args[key].In == "body" {
				problem("stdin is the whole body, so %s cannot be an argument", key)
			}
		}
	}

	if len(a.ExactlyOne) == 1 {
		problem("exactlyOne names one argument; it needs two or more")
	}
	for _, key := range a.ExactlyOne {
		if arg, ok := a.Args[key]; !ok || arg.Fixed != nil || arg.Default != nil {
			problem("exactlyOne names %s, which is no option without a default", key)
		}
	}

	// What the operation requires, the command must send.
	var missing []string
	for _, name := range mapKeys(parameters) {
		if _, ok := a.Args[name]; !ok && parameterRequired(parameters[name]) {
			missing = append(missing, name)
		}
	}
	if a.Stdin != "body" {
		for _, name := range a.Body.RequiredFields() {
			sent := func(key string) bool { return key == "body."+name || strings.HasPrefix(key, "body."+name+".") }
			if !sent(a.Stdin) && !slices.ContainsFunc(mapKeys(a.Args), sent) {
				missing = append(missing, "body."+name)
			}
		}
	}
	for _, key := range missing {
		problem("the operation requires %s, and no argument sends it", key)
	}
}

func parameterRequired(p map[string]any) bool {
	required, _ := p["required"].(bool)
	return required || p["in"] == "path"
}

// find fills in what the document says of the argument.
func (arg *Arg) find(parameters map[string]map[string]any, body Schema, doc map[string]any) bool {
	required := false
	if name, ok := strings.CutPrefix(arg.Key, "body."); ok {
		if arg.Schema, ok = body.Field(name); !ok {
			return false
		}
		arg.In, arg.Name, arg.Description = "body", name, arg.Schema.Description()
		parent, leaf := body, name
		if i := strings.LastIndex(name, "."); i >= 0 {
			parent, _ = body.Field(name[:i])
			leaf = name[i+1:]
		}
		required = slices.Contains(parent.RequiredFields(), leaf)
	} else {
		p, ok := parameters[arg.Key]
		if !ok {
			return false
		}
		arg.In, _ = p["in"].(string)
		arg.Name, arg.Schema = arg.Key, Schema{asMap(p["schema"]), doc}
		if arg.Description, _ = p["description"].(string); arg.Description == "" {
			arg.Description = arg.Schema.Description()
		}
		required = parameterRequired(p)
	}
	arg.Type = arg.Schema.Type()
	arg.Required = arg.Required || (required && arg.Default == nil && arg.Fixed == nil)
	if arg.Fixed == nil && arg.Position == 0 && arg.Option == "" {
		arg.Option = "--" + optionOf(arg.Name)
		if arg.Negate {
			arg.Option = "--no-" + optionOf(arg.Name)
		}
	}
	return true
}

// wrong is why the argument's fields do not fit each other or its type, or "".
func (arg *Arg) wrong() string {
	isSwitch := arg.Switch()
	switch {
	case arg.Fixed != nil && (arg.Option != "" || arg.Position != 0 || arg.Default != nil || arg.Required || arg.Negate || arg.Words || arg.Label != "" || arg.Completes != "" || arg.Column != "" || arg.Values != nil || arg.Blank):
		return "a fixed value is always sent, so it has no other field"
	case arg.Fixed != nil && !arg.Schema.accepts(arg.Fixed):
		return fmt.Sprintf("the document does not allow the fixed value %v", arg.Fixed)
	case arg.Default != nil && !arg.Schema.accepts(arg.Default):
		return fmt.Sprintf("the document does not allow the default %v", arg.Default)
	case arg.Fixed != nil:
		return ""
	case !slices.Contains([]string{"string", "integer", "number", "boolean", "array"}, arg.Type):
		return fmt.Sprintf("its type %q cannot be an option", arg.Type)
	case arg.Option != "" && !optionName.MatchString(arg.Option):
		return fmt.Sprintf("option %q is not --lower-case-words", arg.Option)
	case arg.Position < 0:
		return "positions count from 1"
	case arg.Required && arg.Default != nil:
		return "it is required, so its default is never sent"
	case isSwitch && arg.Position != 0:
		return "a switch has no position"
	case isSwitch && arg.Required:
		return "a switch may be left out, so it needs a default"
	case arg.Negate && !isSwitch:
		return "only a boolean can be negated"
	case arg.Label != "" && (arg.Position == 0 || !labelName.MatchString(arg.Label)):
		return "label is the name of a position, words of letters and digits"
	case arg.Column != "" && arg.Completes == "":
		return "column needs completes"
	case arg.Column != "" && arg.Column != strings.TrimSpace(arg.Column):
		return fmt.Sprintf("column %q has leading or trailing space", arg.Column)
	case arg.Words && (arg.Type != "string" || arg.Position == 0):
		return "words needs a text field and a position"
	case arg.Blank && (arg.Type != "string" || arg.Required || arg.Default != nil):
		return "blank needs a text that may be left out, without a default"
	case len(arg.Values) > 0 && arg.Type == "array":
		return "values needs an argument of one value"
	}
	seen := map[string]bool{}
	for _, word := range mapKeys(arg.Values) {
		sends, folded := arg.Values[word], strings.ToLower(word)
		switch {
		case word == "" || word != strings.TrimSpace(word):
			return fmt.Sprintf("values: %q is no word", word)
		case seen[folded]:
			return fmt.Sprintf("values: %q is there twice, and case does not count", word)
		case sends == nil && (arg.In != "body" || !arg.Schema.Nullable()):
			return fmt.Sprintf("values: the document does not allow null, which %q sends", word)
		case sends != nil && !arg.Schema.accepts(sends):
			return fmt.Sprintf("values: the document does not allow %v, which %q sends", sends, word)
		}
		seen[folded] = true
	}
	return ""
}

// Switch says whether the option takes no value: a boolean without Values.
// With them it takes one of the words, true or false.
func (arg *Arg) Switch() bool { return arg.Type == "boolean" && len(arg.Values) == 0 }

// isWord says whether text is one of Values.
func (arg *Arg) isWord(text string) bool {
	return slices.ContainsFunc(mapKeys(arg.Values), func(word string) bool { return strings.EqualFold(word, strings.TrimSpace(text)) })
}

// Options are the option names of the argument. A switch named --no-x is also
// --x, which sends true.
func (arg *Arg) Options() []string {
	if arg.Option == "" {
		return nil
	}
	out := []string{arg.Option}
	if positive, ok := strings.CutPrefix(arg.Option, "--no-"); ok && arg.Negate {
		out = append(out, "--"+positive)
	}
	return out
}

// Value is the schema of one value: of an item when the argument repeats.
func (arg *Arg) Value() Schema {
	if arg.Type == "array" {
		return arg.Schema.Items()
	}
	return arg.Schema
}

// clientOptions are what every command has besides its own, and whether the
// option takes a value.
var clientOptions = map[string]bool{"--output": true, "-o": true, "--yes": false, "--help": false, "-h": false, "--version": false, "-V": false}

// Parse reads the words after "qits": the command, its positions, and its
// options anywhere between them. The values are by the key of the argument, a
// switch as true or false, and a client option under the name it was given.
// Defaults and fixed values are not among them. Missing says what is not given.
// Both are for a command without Problems.
func (a *Action) Parse(words []string) (map[string][]string, error) {
	options, positions := map[string]*Arg{}, map[int]*Arg{}
	for _, arg := range a.Args {
		for _, option := range arg.Options() {
			options[option] = arg
		}
		if arg.Position > 0 {
			positions[arg.Position] = arg
		}
	}
	values := map[string][]string{}
	set := func(arg *Arg, name, value string) error {
		given := []string{value}
		if arg.Type == "array" {
			given = strings.Split(value, ",")
		} else if values[arg.Key] != nil {
			return fmt.Errorf("%s is given twice", name)
		}
		for _, v := range given {
			if why := arg.Value().refuses(v); why != "" && !arg.isWord(v) {
				return fmt.Errorf("%s: %q %s", name, v, why)
			}
		}
		values[arg.Key] = append(values[arg.Key], given...)
		return nil
	}

	command := strings.Split(a.Command, " ")
	seen, onlyWords := 0, false
	var last *Arg // the position that takes all remaining words, rest
	var rest []string
	for i := 0; i < len(words); i++ {
		word := words[i]
		if word == "--" && !onlyWords {
			onlyWords = true
			continue
		}
		if onlyWords || len(word) < 2 || word[0] != '-' {
			seen++
			at := seen - len(command)
			if at <= 0 {
				if word != command[seen-1] {
					return nil, fmt.Errorf("%q is not the command %q", word, a.Command)
				}
				continue
			}
			arg := positions[at]
			if arg != nil && arg.Words {
				last = arg
			}
			if last != nil {
				rest = append(rest, word)
			} else if arg == nil {
				return nil, fmt.Errorf("%q is one word too many", word)
			} else if err := set(arg, fmt.Sprintf("position %d", at), word); err != nil {
				return nil, err
			}
			continue
		}

		name, value, hasValue := strings.Cut(word, "=")
		arg := options[name]
		takesValue, ofClient := clientOptions[name]
		if arg != nil {
			takesValue = !arg.Switch()
		} else if !ofClient {
			return nil, fmt.Errorf("it has no option %s", name)
		}
		switch {
		case hasValue && !takesValue:
			return nil, fmt.Errorf("%s is a switch and takes no value", name)
		case takesValue && !hasValue:
			i++
			if i == len(words) || strings.HasPrefix(words[i], "--") {
				return nil, fmt.Errorf("%s needs a value", name)
			}
			value = words[i]
		case !takesValue:
			value = strconv.FormatBool(arg == nil || !arg.Negate || name != arg.Option)
		}
		if arg == nil {
			values[name] = []string{value}
		} else if err := set(arg, name, value); err != nil {
			return nil, err
		}
	}
	if seen < len(command) {
		return nil, fmt.Errorf("it is not the command %q", a.Command)
	}
	if last != nil {
		if err := set(last, fmt.Sprintf("position %d", last.Position), strings.Join(rest, " ")); err != nil {
			return nil, err
		}
	}
	return values, nil
}

// Missing says what the command requires and the values of Parse do not hold,
// or "". Whether a text came on stdin is for the caller to know.
func (a *Action) Missing(values map[string][]string) string {
	for _, key := range mapKeys(a.Args) {
		if arg := a.Args[key]; arg.Required && values[key] == nil {
			return arg.shownAs() + " is required"
		}
	}
	var given, names []string
	for _, key := range a.ExactlyOne {
		names = append(names, a.Args[key].shownAs())
		if values[key] != nil {
			given = append(given, key)
		}
	}
	if len(a.ExactlyOne) > 0 && len(given) != 1 {
		return "exactly one of " + strings.Join(names, ", ") + " is required"
	}
	if a.Stdin == "body" {
		return ""
	}
	fields := map[string]bool{}
	names = nil
	if field, ok := strings.CutPrefix(a.Stdin, "body."); ok {
		field, _, _ = strings.Cut(field, ".")
		fields[field] = true
	}
	for _, key := range mapKeys(a.Args) {
		arg := a.Args[key]
		if arg.In != "body" {
			continue
		}
		if values[key] != nil || arg.Fixed != nil || arg.Default != nil {
			field, _, _ := strings.Cut(arg.Name, ".")
			fields[field] = true
		}
		if arg.Fixed == nil {
			names = append(names, arg.shownAs())
		}
	}
	if least := a.Body.MinProperties(); len(fields) < least {
		return fmt.Sprintf("at least %d of %s is required", least, strings.Join(names, ", "))
	}
	return ""
}

func (arg *Arg) shownAs() string {
	if arg.Option != "" {
		return arg.Option
	}
	return fmt.Sprintf("position %d (%s)", arg.Position, arg.Key)
}

// Row is what one row of the table shows: an item of the answer, or of its
// list at Output.Rows, or the answer itself when it is one object.
func (a *Action) Row() (Schema, bool) {
	rows := a.Answer
	if a.Output.Rows != "" {
		var ok bool
		if rows, ok = a.Answer.Field(a.Output.Rows); !ok || rows.Type() != "array" {
			return Schema{}, false
		}
	}
	if rows.Type() == "array" {
		rows = rows.Items()
	}
	return rows, !rows.IsZero()
}

// optionOf turns a name into the words of an option: dryRun is dry-run.
func optionOf(name string) string {
	name = name[strings.LastIndex(name, ".")+1:]
	var out strings.Builder
	before := ' '
	for _, r := range name {
		if unicode.IsUpper(r) && (unicode.IsLower(before) || unicode.IsDigit(before)) {
			out.WriteByte('-')
		}
		if r == '_' {
			r = '-'
		}
		out.WriteRune(unicode.ToLower(r))
		before = r
	}
	return out.String()
}

// Schema is a JSON schema of the document. Its methods look through $ref,
// allOf, oneOf and anyOf, and past null.
type Schema struct {
	node, doc map[string]any
}

func (s Schema) IsZero() bool { return s.node == nil }

// Node is the schema as the document states it, its $ref followed.
func (s Schema) Node() map[string]any { return deref(s.doc, s.node) }

// parts are the schema and what it is composed of. The alternatives of oneOf
// and anyOf are left out on request, as none of them always holds.
func (s Schema) parts(alternatives bool) []map[string]any {
	var out []map[string]any
	// Each $ref is followed once: a schema may be made of itself.
	followed := map[string]bool{}
	var add func(v any)
	add = func(v any) {
		node := asMap(v)
		if node == nil {
			return
		}
		out = append(out, node)
		if ref, ok := node["$ref"].(string); ok && !followed[ref] {
			followed[ref] = true
			add(pointer(s.doc, ref))
		}
		for _, of := range []string{"allOf", "oneOf", "anyOf"} {
			if of != "allOf" && !alternatives {
				continue
			}
			list, _ := node[of].([]any)
			for _, part := range list {
				add(part)
			}
		}
	}
	add(s.node)
	return out
}

// Field is the schema of the field at path, "commit.author".
func (s Schema) Field(path string) (Schema, bool) {
	for _, name := range strings.Split(path, ".") {
		var found map[string]any
		for _, part := range s.parts(true) {
			if found = asMap(asMap(part["properties"])[name]); found != nil {
				break
			}
		}
		if found == nil {
			return Schema{}, false
		}
		s = Schema{found, s.doc}
	}
	return s, true
}

// Type is the schema's type, without null; "" when it states none.
func (s Schema) Type() string {
	for _, part := range s.parts(true) {
		types, ok := part["type"].([]any)
		if !ok {
			types = []any{part["type"]}
		}
		for _, t := range types {
			if t, ok := t.(string); ok && t != "null" {
				return t
			}
		}
		if part["properties"] != nil {
			return "object"
		}
	}
	return ""
}

// Items is the schema of a list's items.
func (s Schema) Items() Schema {
	for _, part := range s.parts(true) {
		if items := asMap(part["items"]); items != nil {
			return Schema{items, s.doc}
		}
	}
	return Schema{}
}

// Description is the schema's own description, else that of what it refers to.
func (s Schema) Description() string {
	for _, part := range s.parts(true) {
		if text, _ := part["description"].(string); text != "" {
			return text
		}
	}
	return ""
}

// Enum are the values the schema names, without null.
func (s Schema) Enum() []any {
	for _, part := range s.parts(true) {
		if list, ok := part["enum"].([]any); ok {
			return slices.DeleteFunc(slices.Clone(list), func(v any) bool { return v == nil })
		}
	}
	return nil
}

// Nullable says whether the schema allows null.
func (s Schema) Nullable() bool {
	for _, part := range s.parts(true) {
		types, ok := part["type"].([]any)
		if !ok {
			types = []any{part["type"]}
		}
		if slices.Contains(types, any("null")) {
			return true
		}
	}
	return false
}

// MinProperties is how many fields an object must have at least. A client
// refuses a call that gives fewer: with 1, one that would change nothing.
func (s Schema) MinProperties() int {
	for _, part := range s.parts(false) {
		if n := number(part["minProperties"]); n != nil {
			return int(*n)
		}
	}
	return 0
}

// Range is the smallest and the largest value the schema allows, nil without
// one. An int32 has both.
func (s Schema) Range() (smallest, largest *float64) {
	for _, part := range s.parts(true) {
		smallest, largest = cmp.Or(smallest, number(part["minimum"])), cmp.Or(largest, number(part["maximum"]))
	}
	for _, part := range s.parts(true) {
		if part["format"] == "int32" {
			return cmp.Or(smallest, number(math.MinInt32)), cmp.Or(largest, number(math.MaxInt32))
		}
	}
	return smallest, largest
}

func number(v any) *float64 {
	n, err := strconv.ParseFloat(fmt.Sprint(v), 64)
	if err != nil {
		return nil
	}
	return &n
}

// refuses is why a client does not send text as a value of the schema, or "".
// The enum is not judged here: the client takes its values in any case.
func (s Schema) refuses(text string) string {
	n, err := strconv.ParseFloat(text, 64)
	switch s.Type() {
	case "integer":
		if _, err := strconv.ParseInt(text, 10, 64); err != nil {
			return "is no whole number"
		}
	case "number":
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return "is no number"
		}
	case "boolean":
		if !strings.EqualFold(text, "true") && !strings.EqualFold(text, "false") {
			return "is neither true nor false"
		}
		return ""
	default:
		return ""
	}
	return s.outside(n)
}

// outside is why n is not in the schema's range, or "".
func (s Schema) outside(n float64) string {
	smallest, largest := s.Range()
	if smallest != nil && n < *smallest {
		return "is below the smallest value, " + strconv.FormatFloat(*smallest, 'f', -1, 64)
	}
	if largest != nil && n > *largest {
		return "is above the largest value, " + strconv.FormatFloat(*largest, 'f', -1, 64)
	}
	return ""
}

// RequiredFields are the fields an object must have.
func (s Schema) RequiredFields() []string {
	var out []string
	for _, part := range s.parts(false) {
		list, _ := part["required"].([]any)
		for _, name := range list {
			out = append(out, fmt.Sprint(name))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// accepts says whether v has the schema's type and is one of its values.
func (s Schema) accepts(v any) bool {
	if values := s.Enum(); values != nil && !slices.ContainsFunc(values, func(e any) bool { return fmt.Sprint(e) == fmt.Sprint(v) }) {
		return false
	}
	switch v := v.(type) {
	case string:
		return s.Type() == "string"
	case bool:
		return s.Type() == "boolean"
	case float64:
		return (s.Type() == "number" || s.Type() == "integer" && v == float64(int64(v))) && s.outside(v) == ""
	}
	return false
}

// content is the media type and schema of a request body or an answer: JSON
// when it has JSON, else the first by name.
func content(doc, of map[string]any) (string, Schema) {
	types := asMap(of["content"])
	names := mapKeys(types)
	if len(names) == 0 {
		return "", Schema{}
	}
	name := names[0]
	if i := slices.IndexFunc(names, func(n string) bool { return strings.HasSuffix(n, "json") }); i >= 0 {
		name = names[i]
	}
	return name, Schema{asMap(asMap(types[name])["schema"]), doc}
}

// deref follows a node's $ref.
func deref(doc map[string]any, v any) map[string]any {
	node := asMap(v)
	for range 20 {
		ref, ok := node["$ref"].(string)
		if !ok {
			break
		}
		node = asMap(pointer(doc, ref))
	}
	return node
}

// pointer is the node a local reference names, "#/components/schemas/X".
func pointer(doc map[string]any, ref string) any {
	path, ok := strings.CutPrefix(ref, "#/")
	if !ok {
		return nil
	}
	var node any = doc
	for _, step := range strings.Split(path, "/") {
		node = asMap(node)[strings.NewReplacer("~1", "/", "~0", "~").Replace(step)]
	}
	return node
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func mapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
