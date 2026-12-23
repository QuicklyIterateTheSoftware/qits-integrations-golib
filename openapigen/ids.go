package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// technicalIDsFail makes a technical id in an answer fail the check. While it
// is false a finding is only reported (qits-4869); qits-4969 turns it on.
const technicalIDsFail = false

// idException is a field that keeps its technical id, and why.
type idException struct {
	Field  string `yaml:"field"` // as a finding names it: Lease.targetId
	Reason string `yaml:"reason"`
}

// technicalID is a field of an answer that names a thing by its technical id.
type technicalID struct {
	field      string // <schema>.<property>, or <operationId>.<property> where the schema has no name
	thing      string
	readable   []string // the fields beside it that seem to name the same thing
	line       int      // of the field in the document
	operations []string // whose answers have it
}

func (f technicalID) String() string {
	beside := "no readable id seems to be beside it"
	if len(f.readable) > 0 {
		beside = "beside it: " + strings.Join(f.readable, ", ")
	}
	where := f.operations[0]
	if more := len(f.operations) - 1; more > 0 {
		where += fmt.Sprintf(" and %d more", more)
	}
	return fmt.Sprintf("%s:%d: %s names %s by a technical id; %s (%s)", document, f.line, f.field, f.thing, beside, where)
}

// ids reports the technical ids in the answers of root's document to out, or
// fails with them when strict. What is wrong with the list of exceptions
// always fails.
func ids(root string, strict bool, out io.Writer) error {
	exceptions, err := readExceptions(root)
	if err != nil {
		return err
	}
	var found []technicalID
	doc, err := os.ReadFile(filepath.Join(root, document))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return fmt.Errorf("openapigen: %w", err)
	default:
		tree, err := parse(doc)
		if err != nil {
			return fmt.Errorf("openapigen: %s: %w", document, err)
		}
		found = technicalIDs(tree)
	}
	var wrong []error
	kept := 0
	for _, e := range exceptions.TechnicalIDs {
		i := slices.IndexFunc(found, func(f technicalID) bool { return f.field == e.Field })
		if i < 0 {
			wrong = append(wrong, fmt.Errorf("openapigen: %s excepts the technical id %s, which is no finding (any more); remove it", exceptionsFile, e.Field))
			continue
		}
		found = slices.Delete(found, i, i+1)
		kept++
	}
	for _, f := range found {
		if strict {
			wrong = append(wrong, fmt.Errorf("openapigen: %s; answer the readable id only, or name the field in %s with a reason", f, exceptionsFile))
		} else {
			fmt.Fprintf(out, "openapigen: %s\n", f)
		}
	}
	if len(found)+kept > 0 {
		fmt.Fprintf(out, "openapigen: technical ids in answers: %d, and %d more excepted in %s\n", len(found), kept, exceptionsFile)
	}
	return errors.Join(wrong...)
}

// namedThings are what has a readable id, by the words fields and schemas use.
var namedThings = map[string]string{
	"project":    "a project",
	"repository": "a repository", "repo": "a repository", "catalog": "a repository",
	"work": "a work item", "item": "a work item", "entity": "a work item", "epic": "a work item",
	"feature": "a work item", "ticket": "a work item",
	"idea":        "an idea",
	"target":      "a target",
	"application": "an application",
	"environment": "an environment",
}

// forms are the words of a schema's name that say how it shows a thing, not
// what it shows: TargetCapacityEntry is a target, TargetAuditRow is not.
var forms = []string{"pd", "dto", "view", "row", "record", "summary", "detail", "details", "entry", "response", "ref",
	"brief", "usage", "capacity", "priority"}

var (
	wordOf = regexp.MustCompile(`[A-Z]+[a-z]*|[a-z]+`)
	clause = regexp.MustCompile(`^[^.;,:(]*`)
	uuid   = regexp.MustCompile(`(?i)\buuids?\b`)
	// readableID is what a description says of a value that is one, in its
	// first clause.
	readableID = regexp.MustCompile(`(?i)\b(qualified id|logical id|slug)s?\b`)
)

// words are the words of a camel case name, in lower case: pin, target, id.
func words(name string) []string {
	found := wordOf.FindAllString(name, -1)
	for i := range found {
		found[i] = strings.ToLower(found[i])
	}
	return found
}

// thingOf is what the property name of schema names by a technical id, "" for
// nothing. beside are all properties of the schema. doc.go says the rules.
func thingOf(schema, name, format, description string, beside []string) string {
	if readableID.MatchString(clause.FindString(description)) && !uuid.MatchString(description) {
		return ""
	}
	has := func(name string) bool { return slices.Contains(beside, name) }
	w := words(name)
	if len(w) == 0 {
		return ""
	}
	last := w[len(w)-1]
	isID := last == "id" || last == "ids"
	stem := name
	if isID {
		stem = name[:len(name)-len(last)]
		w = w[:len(w)-1]
	}
	switch {
	case strings.HasSuffix(name, "ualifiedId") || strings.HasSuffix(name, "ualifiedIds"):
		return ""
	case isID && len(w) == 0: // id
		if has("qualifiedId") {
			return "a work item, idea or release request"
		}
		of := slices.DeleteFunc(words(schema), func(word string) bool { return slices.Contains(forms, word) })
		if len(of) == 1 {
			return namedThings[of[0]]
		}
		return ""
	case isID && w[len(w)-1] == "request":
		// Other requests than release requests have ids too.
		if len(w) > 1 && w[len(w)-2] == "release" || has(stem+"QualifiedId") || has("qualifiedId") || has(stem) {
			return "a release request"
		}
		return ""
	case has(stem + "QualifiedId"): // subjectId, supersededBy
		return "a work item, idea or release request"
	case isID:
		return namedThings[w[len(w)-1]]
	case name == "relatedTo":
		return "a work item"
	case format == "uuid" || uuid.MatchString(clause.FindString(description)):
		return namedThings[w[len(w)-1]] // project, described as a UUID
	}
	return ""
}

// readable are the fields beside name that seem to name the same thing: with
// repoId, repository, repoName and repositoryName.
func readable(name string, beside []string) []string {
	about, _ := subject(name)
	var out []string
	for _, b := range beside {
		of, shown := subject(b)
		n := len(about)
		if shown && b != name && (slices.Equal(about, of) ||
			n > 0 && n == len(of) && slices.Equal(about[:n-1], of[:n-1]) && namedThings[of[n-1]] != "" && namedThings[about[n-1]] == namedThings[of[n-1]] ||
			// The answer is about the one item that both name.
			b == "qualifiedId" && (n == 1 && namedThings[about[0]] == "a work item" || n > 0 && about[n-1] == "request")) {
			out = append(out, b)
		}
	}
	return out
}

// subject are the words of a field's name without those that say how it names
// the thing, and whether that is one a reader knows.
func subject(name string) (about []string, shown bool) {
	w := words(name)
	n := len(w)
	switch {
	case n > 1 && w[n-1] == "id" && w[n-2] == "qualified":
		return w[:n-2], true
	case n > 0 && (w[n-1] == "slug" || w[n-1] == "name"):
		return w[:n-1], true
	case n > 0 && (w[n-1] == "id" || w[n-1] == "ids"):
		return w[:n-1], false
	}
	return w, n > 0 && (namedThings[w[n-1]] != "" || w[n-1] == "request")
}

// technicalIDs are the findings in the JSON bodies of the 2xx answers of the
// document root, in its order.
func technicalIDs(root *yaml.Node) []technicalID {
	schemas := get(get(root, "components"), "schemas")
	var found []*technicalID
	for _, item := range pairs(get(root, "paths")) {
		for method, op := range pairs(item) {
			if !slices.Contains(methods, method) {
				continue
			}
			id := str(get(op, "operationId"))
			if id == "" {
				id = strings.ToUpper(method)
			}
			seen := map[string]bool{}
			var walk func(schema *yaml.Node, owner, path string)
			walk = func(schema *yaml.Node, owner, path string) {
				if target, ok := strings.CutPrefix(str(get(schema, "$ref")), schemaRef); ok {
					if !seen[target] {
						seen[target] = true
						walk(get(schemas, target), target, target)
					}
					return
				}
				for _, key := range []string{"allOf", "oneOf", "anyOf"} {
					for _, part := range items(get(schema, key)) {
						walk(part, owner, path)
					}
				}
				walkIn := func(key string) {
					if of := get(schema, key); of != nil && of.Kind == yaml.MappingNode {
						walk(of, owner, path)
					}
				}
				walkIn("items")
				walkIn("additionalProperties")
				var beside []string
				for name := range pairs(get(schema, "properties")) {
					beside = append(beside, name)
				}
				for i, name := range beside {
					key, property := get(schema, "properties").Content[2*i], get(schema, "properties").Content[2*i+1]
					field := path + "." + name
					if kind, format, description := valueOf(schemas, property); kind == "string" {
						if thing := thingOf(owner, name, format, description, beside); thing != "" {
							i := slices.IndexFunc(found, func(f *technicalID) bool { return f.field == field })
							if i < 0 {
								i = len(found)
								found = append(found, &technicalID{field: field, thing: thing, readable: readable(name, beside), line: key.Line})
							}
							if !slices.Contains(found[i].operations, id) {
								found[i].operations = append(found[i].operations, id)
							}
						}
					}
					walk(property, name, field)
				}
			}
			for status, answer := range pairs(get(op, "responses")) {
				if !strings.HasPrefix(status, "2") {
					continue
				}
				if name, ok := strings.CutPrefix(str(get(answer, "$ref")), "#/components/responses/"); ok {
					answer = get(get(get(root, "components"), "responses"), name)
				}
				for media, content := range pairs(get(answer, "content")) {
					if strings.Contains(media, "json") {
						walk(get(content, "schema"), id, id)
					}
				}
			}
		}
	}
	out := make([]technicalID, len(found))
	for i, f := range found {
		out[i] = *f
	}
	return out
}

// valueOf is what the JSON type of schema is, and of a list its elements', with
// the nearest description. An enum is none of a string's: it is a closed set.
func valueOf(schemas, schema *yaml.Node) (kind, format, description string) {
	for range 50 {
		if description == "" {
			description = strings.Join(strings.Fields(str(get(schema, "description"))), " ")
		}
		if format == "" {
			format = str(get(schema, "format"))
		}
		if get(schema, "enum") != nil || get(schema, "const") != nil {
			return "", "", ""
		}
		next := get(schema, "items")
		if name, ok := strings.CutPrefix(str(get(schema, "$ref")), schemaRef); ok {
			next = get(schemas, name)
		}
		for _, key := range []string{"allOf", "oneOf", "anyOf"} {
			for _, part := range items(get(schema, key)) {
				if !isNull(part) {
					next = part
				}
			}
		}
		if next == nil {
			kind, _, _ = kindOf(schema)
			return kind, format, description
		}
		schema = next
	}
	return "", "", ""
}
