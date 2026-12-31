package contracts

import (
	"net/http"
	"os"
	"strings"
	"testing"
)

const actionsDoc = `paths:
  /shop/api/shelves:
    get:
      operationId: listShelves
      summary: Every shelf
      security: [{ s: [qits:agent] }]
      responses: { "200": { content: { application/json: { schema: { type: array, items: { $ref: "#/components/schemas/Shelf" } } } } } }
      x-qits-action: { command: shelves list, output: { columns: [name, books] } }
  /shop/api/shelves/{shelf}/books:
    get:
      operationId: listBooks
      security: [{ s: [qits:agent] }]
      parameters:
        - { name: shelf, in: path, required: true, description: The shelf., schema: { type: string } }
        - { name: limit, in: query, description: At most this many., schema: { type: integer } }
        - { name: author, in: query, description: Only this author's., schema: { type: string } }
        - { name: tag, in: query, description: With this tag., schema: { type: array, items: { type: string } } }
        - { name: all, in: query, description: Lent ones too., schema: { type: boolean } }
      responses: { "200": { content: { application/json: { schema: { $ref: "#/components/schemas/Books" } } } } }
      x-qits-action:
        command: books list
        summary: The books of a shelf
        args: { shelf: { completes: shelves list }, limit: {}, author: { position: 1 }, tag: , all: {} }
        output: { rows: books, columns: [title], text: hint, warn: { truncated: There are more. } }
    post:
      operationId: addBook
      summary: Add a book
      security: [{ s: [qits:agent] }]
      parameters:
        - { name: shelf, in: path, required: true, description: The shelf., schema: { type: string } }
      requestBody: { content: { application/json: { schema: { $ref: "#/components/schemas/Book" } } } }
      responses: { "204": { description: added } }
      x-qits-action:
        - { command: books add, args: { shelf: }, stdin: body }
        - { command: books name, args: { shelf: , body.lent: { fixed: false } }, stdin: body.title }
components:
  schemas:
    Shelf: { properties: { name: { type: string }, books: { type: integer } } }
    Books: { properties: { truncated: { type: boolean }, hint: { type: string }, books: { type: array, items: { $ref: "#/components/schemas/Book" } } } }
    Book: { required: [title], properties: { title: { type: string, description: Its title. }, lent: { type: boolean } } }
`

var actionsMasters = map[string]string{
	ReleaseConfig: declaredRelease,
	"golden-masters/index.json": oneOperation(`{"operationId":"listShelves","status":200},{"operationId":"listBooks","status":200},
{"operationId":"addBook","status":400},{"operationId":"addBook","status":204}`),
}

func registerActions(m Mux) {
	for _, pattern := range []string{"GET /shop/api/shelves", "GET /shop/api/shelves/{shelf}/books", "POST /shop/api/shelves/{shelf}/books"} {
		m.Handle(pattern, http.NotFoundHandler())
	}
}

// actionsRepo is a repository with doc, its golden masters and the lock file
// of locked ("" for none).
func actionsRepo(t *testing.T, doc, locked string) {
	t.Helper()
	files := map[string]string{OpenAPIFile: doc}
	for name, content := range actionsMasters {
		files[name] = content
	}
	fakeRepo(t, files)
	if locked != "" {
		if f := lockFindings(t, locked, true); len(f) > 0 {
			t.Fatal(f)
		}
	}
}

// lockFindings checks doc against the lock file of the current repository.
func lockFindings(t *testing.T, doc string, update bool) []string {
	t.Helper()
	t.Setenv(UpdateEnv, map[bool]string{true: "true", false: ""}[update])
	defer t.Setenv(UpdateEnv, "")
	tree, err := openAPITree([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	actions, err := ReadActions([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	return checkActionsLock(ActionsLockFile, actions, asMap(tree[actionBreaks]))
}

func replaced(t *testing.T, doc, old, new string) string {
	t.Helper()
	out := strings.Replace(doc, old, new, 1)
	if out == doc {
		t.Fatalf("the document does not hold %q", old)
	}
	return out
}

const lockedDoc = `{
  "version": 1,
  "commands": {
    "books add": {
      "args": [
        {
          "names": [
            "--shelf"
          ],
          "type": "string",
          "required": true
        }
      ],
      "stdin": "json"
    },
`

func TestActionsHold(t *testing.T) {
	actionsRepo(t, actionsDoc, "")
	t.Setenv(UpdateEnv, "true")
	CheckOpenAPI(t, OpenAPIOptions{Register: registerActions})
	t.Setenv(UpdateEnv, "")
	CheckOpenAPI(t, OpenAPIOptions{Register: registerActions})
	raw, err := os.ReadFile(ActionsLockFile)
	if err != nil || !strings.HasPrefix(string(raw), lockedDoc) {
		t.Errorf("the lock file is %v\n%s", err, raw)
	}
}

func TestAServiceWithoutActionsNeedsNothing(t *testing.T) {
	fakeRepo(t, map[string]string{OpenAPIFile: "paths: { /x: { get: { operationId: x, x-qits-open: a greeting } } }"})
	t.Setenv(UpdateEnv, "true")
	CheckOpenAPI(t, OpenAPIOptions{Register: func(m Mux) { m.Handle("GET /x", http.NotFoundHandler()) }})
	if _, err := os.Stat(ActionsLockFile); !os.IsNotExist(err) {
		t.Errorf("a lock file was written: %v", err)
	}
}

func TestCompletes(t *testing.T) {
	for name, c := range map[string]struct{ old, new string }{
		"another service's command": {"completes: shelves list", "completes: projects list"},
		"an option both have":       {"author: { position: 1 }", "author: { position: 1, option: --author, completes: books list }"},
		"a named column":            {"completes: shelves list", "completes: shelves list, column: BOOKS"},
	} {
		t.Run(name, func(t *testing.T) {
			raw := []byte(replaced(t, actionsDoc, c.old, c.new))
			tree, err := openAPITree(raw)
			if err != nil {
				t.Fatal(err)
			}
			actions, err := ReadActions(raw)
			if err != nil {
				t.Fatal(err)
			}
			fakeRepo(t, map[string]string{OpenAPIFile: string(raw)})
			for _, f := range actionFindings(tree, actions, readOpenAPI(t, "").operations) {
				if strings.Contains(f, "completes") {
					t.Error(f)
				}
			}
		})
	}
}

// Each case replaces a text of the document and names a finding.
func TestActionFindings(t *testing.T) {
	for name, c := range map[string]struct{ old, new, want string }{
		"one command twice":           {"command: books add", "command: books list", `the command "books list" of POST /shop/api/shelves/{shelf}/books is also claimed by GET /shop/api/shelves/{shelf}/books`},
		"an unknown field":            {"rows: books,", "row: books,", `the command "books list" of GET /shop/api/shelves/{shelf}/books: unknown field "row"`},
		"a command of no use":         {"args: { shelf: },", "", "the operation requires shelf, and no argument sends it"},
		"an unknown argument":         {"limit: {}", "limits: {}", "limits is no parameter or body field"},
		"no summary":                  {"summary: The books of a shelf", "notes: []", "neither it nor the operation has a summary"},
		"no parameter description":    {"description: At most this many., ", "", "limit has no description"},
		"no body field description":   {"title: { type: string, description: Its title. }", "title: { type: string }", "body.title has no description"},
		"no roles":                    {"summary: Add a book\n      security: [{ s: [qits:agent] }]", "summary: Add a book", "the operation names no roles"},
		"no such column":              {"columns: [title]", "columns: [title, author]", `output.columns names "author", which is no field of a row`},
		"no such column of a list":    {"columns: [name, books]", "columns: [names]", `output.columns names "names", which is no field of a row`},
		"no such rows":                {"rows: books", "rows: hint", `output.rows "hint" is no list of the answer`},
		"rows without columns":        {"columns: [title], ", "", "output.rows needs output.columns"},
		"no such text":                {"text: hint", "text: books", `output.text "books" is no text field of the answer`},
		"no such warning":             {"warn: { truncated:", "warn: { hint:", `output.warn names "hint", which is no boolean field of the answer`},
		"a warning without a text":    {"There are more.", `""`, `output.warn has no text for "truncated"`},
		"an output without an answer": {"stdin: body }", "stdin: body, output: { columns: [title] } }", "it has an output, and the operation's 2xx answer has no schema"},
		"a wrong example":             {"summary: The books of a shelf", "examples: [qits books list --shelf lab --limit few]", `the example "qits books list --shelf lab --limit few": --limit: "few" is no whole number`},
		"completes nothing":           {"completes: shelves list", "completes: shelves", `shelf completes "shelves", which is no command of this document`},
		"completes a write":           {"completes: shelves list", "completes: books add", "which is no read"},
		"completes without a column":  {"output: { columns: [name, books] }", "notes: []", "which has no first column to take the values from"},
		"completes with an argument":  {"completes: shelves list", "completes: books list", "which requires shelf"},
		"completes missing column":    {"completes: shelves list", "completes: shelves list, column: UNKNOWN", `which has no column "UNKNOWN"`},
		"completes with a choice":     {"completes: shelves list }, limit: {}, author: { position: 1 }, tag: , all: {} }", "completes: books list }, limit: {}, author: {} }\n        exactlyOne: [limit, author]", "which needs input"},
	} {
		t.Run(name, func(t *testing.T) {
			raw := []byte(replaced(t, actionsDoc, c.old, c.new))
			tree, err := openAPITree(raw)
			if err != nil {
				t.Fatal(err)
			}
			actions, err := ReadActions(raw)
			if err != nil {
				t.Fatal(err)
			}
			fakeRepo(t, map[string]string{OpenAPIFile: string(raw)})
			got := strings.Join(actionFindings(tree, actions, readOpenAPI(t, "").operations), "\n")
			if !strings.Contains(got, c.want) {
				t.Errorf("found\n%s\nwant %s", got, c.want)
			}
		})
	}
}

// Each case replaces a text of the document that is locked.
func TestBreaks(t *testing.T) {
	const required = "{ command: books add, args: { shelf: }, stdin: body }"
	for name, c := range map[string]struct {
		old, new, key, why string // no key: no break
		state              string // what to state, the key when empty
	}{
		"a renamed command":               {old: "command: books list", new: "command: books show", key: "books list", why: "the command is gone or renamed"},
		"a renamed option":                {old: "limit: {}", new: "limit: { option: --max }", key: "books list --limit", why: "it is gone or renamed"},
		"a renamed required option":       {old: required, new: "{ command: books add, args: { shelf: { option: --onto } }, stdin: body }", key: "books add --onto", why: "it is newly required", state: "books add"},
		"a lost position":                 {old: "author: { position: 1 }", new: "author: {}", key: "books list <1>", why: "it is gone or renamed"},
		"a newly required option":         {old: "limit: {}", new: "limit: { required: true }", key: "books list --limit", why: "it is newly required"},
		"a switch with a value":           {old: "too., schema: { type: boolean }", new: "too., schema: { type: string }", key: "books list --all", why: "it changed between a switch and an option with a value"},
		"a switch with words":             {old: "summary: The books of a shelf\n        args: { shelf: { completes: shelves list }, limit: {}, author: { position: 1 }, tag: , all: {} }", new: "version: 2\n        summary: The books of a shelf\n        args: { shelf: { completes: shelves list }, limit: {}, author: { position: 1 }, tag: , all: { values: { \"yes\": true } } }", key: "books list --all", why: "it changed between a switch and an option with a value"},
		"a list of one":                   {old: "schema: { type: array, items: { type: string } }", new: "schema: { type: string }", key: "books list --tag", why: "it no longer repeats"},
		"no stdin":                        {old: required, new: "{ command: books add, args: { shelf: , body.title: { default: x } } }", key: "books add", why: `its stdin was "json" and is ""`},
		"a new choice":                    {old: "all: {} }", new: "all: {} }\n        exactlyOne: [limit, author]", key: "books list", why: "it newly requires exactly one of --limit, <1>"},
		"a second name":                   {old: "author: { position: 1 }", new: "author: { position: 1, option: --author }"},
		"a choice with the once required": {old: "all: {} }", new: "all: {} }\n        exactlyOne: [shelf, limit]"},
		"a new optional option":           {old: "schema: { type: boolean } }\n      responses", new: "schema: { type: boolean } }\n        - { name: new, in: query, description: New., schema: { type: string } }\n      responses"},
	} {
		t.Run(name, func(t *testing.T) {
			actionsRepo(t, actionsDoc, actionsDoc)
			doc := replaced(t, actionsDoc, c.old, c.new)
			if c.key == "" {
				if got := lockFindings(t, doc, true); len(got) > 0 {
					t.Errorf("found %q", got)
				}
				return
			}
			for _, update := range []bool{false, true} {
				got := strings.Join(lockFindings(t, doc, update), "\n")
				if !strings.Contains(got, c.key+" breaks its callers: "+c.why) {
					t.Errorf("updating %v: found\n%s\nwant %s: %s", update, got, c.key, c.why)
				}
			}
			if c.state == "" {
				c.state = c.key
			}
			stated := doc + actionBreaks + ":\n  \"" + c.state + "\": The owner asked for it.\n"
			if got := lockFindings(t, stated, false); len(got) != 1 || !strings.Contains(got[0], "is stale: run with QITS_GOLDEN_UPDATE=true") {
				t.Errorf("stated, and the lock file not written: %q", got)
			}
			// Once written, the lock file holds the new state, and the statement may go.
			for _, again := range [][]string{lockFindings(t, stated, true), lockFindings(t, stated, false), lockFindings(t, doc, false)} {
				if len(again) > 0 {
					t.Errorf("after the update: %q", again)
				}
			}
		})
	}
}

func TestGroupFindings(t *testing.T) {
	for stated, want := range map[string]string{
		"{ books: { summary: Books. }, shelves: { notes: [A note.] } }": "",
		"[books]":                         "x-qits-action-groups is no map",
		"{ book: { summary: Books. } }":   `"book": no command of this document belongs to it`,
		"{ books list: { summary: B. } }": `"books list": no command of this document belongs to it`,
		"{ books: { title: Books. } }":    `"books": unknown field "title"`,
		"{ books: { summary: [Books] } }": `"books": it cannot be read`,
		"{ books: }":                      `"books": it has neither a summary nor notes`,
	} {
		raw := []byte(actionsDoc + "x-qits-action-groups: " + stated + "\n")
		tree, err := openAPITree(raw)
		if err != nil {
			t.Fatal(err)
		}
		actions, err := ReadActions(raw)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Join(groupFindings(tree, actions), "\n")
		if want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%s: found %q, want %q", stated, got, want)
		}
	}
}

func TestExamples(t *testing.T) {
	doc := replaced(t, actionsDoc, "schema: { type: string } }\n        - { name: limit", "schema: { type: string, enum: [LAB, HALL] } }\n        - { name: limit")
	doc = replaced(t, doc, "command: books list", "version: 2\n        command: books list")
	doc = replaced(t, doc, "shelf: { completes: shelves list }", `shelf: { completes: shelves list, values: { here: LAB } }`)
	actions, err := ReadActions([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	command := map[string]*Action{}
	for i := range actions {
		command[actions[i].Command] = &actions[i]
	}
	for _, c := range []struct{ command, line, want string }{
		{"books list", "qits books list --shelf lab 'Jane Doe' --tag a,b", ""},
		{"books list", "qits books --shelf LAB list -o json | jq '.books[] | .title' > out.json 2>&1 # all of them", ""},
		{"books list", "qits books list \\\n  --shelf lab", ""},
		{"books list", "qits books list --shelf Here", ""},
		{"books list", "qits books list --shelf attic", `--shelf: "attic" is none of its values`},
		{"books list", "qits books list --shelf lab Jane Doe", `"Doe" is one word too many`},
		{"books list", "qits books list", "--shelf is required"},
		{"books list", "qits shelves list", `"shelves" is not the command "books list"`},
		{"books list", "books list --shelf lab", "it does not call qits"},
		{"books list", "qits books list --shelf 'lab", "a quote is not closed"},
		{"books add", `echo "{\"title\": \"a|b\"}" | qits books add --shelf <shelf>`, ""},
		{"books add", "qits books add </dev/null", ""},
		{"books add", "qits books add --shelves </dev/null", "it has no option --shelves"},
		{"books add", "qits books add < book.json", "--shelf is required"},
		{"books name", "qits books name --shelf lab < title.txt", ""},
		{"books name", "qits books name --shelf lab <title.txt && qits books list --shelf lab", ""},
		{"books name", "qits books name --shelf lab", "it gives no text on stdin"},
		{"books name", "qits books name --shelf lab </dev/null", "it gives no text on stdin"},
	} {
		if got := command[c.command].exampleFinding(c.line); got != c.want {
			t.Errorf("%s: %q, want %q", c.line, got, c.want)
		}
	}
}

func TestEveryCommandGone(t *testing.T) {
	actionsRepo(t, actionsDoc, actionsDoc)
	if got := lockFindings(t, "paths: {}", true); len(got) != 4 {
		t.Errorf("found %q", got)
	}
}
