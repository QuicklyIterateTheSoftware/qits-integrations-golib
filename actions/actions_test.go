package actions

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

const things = `openapi: 3.1.0
paths:
  /shop/api/things/{thingId}:
    parameters:
      - { name: thingId, in: path, required: true, description: "The thing's id.", schema: { type: string } }
    get:
      operationId: listParts
      summary: The parts of a thing
      parameters:
        - $ref: "#/components/parameters/Limit"
        - { name: bodies, in: query, schema: { type: boolean, default: true, description: With the bodies. } }
        - { name: kind, in: query, schema: { $ref: "#/components/schemas/Kind" } }
      responses:
        404: { description: none }
        200:
          content:
            text/plain: {}
            application/json: { schema: { $ref: "#/components/schemas/Parts" } }
      x-qits-action:
        command: things parts
        aFieldOfLater: { skipped: true }
        args:
          thingId: { position: 1, option: --thing }
          limit:
          bodies: { default: false }
          kind: { fixed: BIG }
        timeout: 150s
        output: { rows: items, columns: [id, owner.name], warn: { truncated: There is more. } }
    post:
      operationId: hold
      requestBody:
        required: true
        content:
          application/merge-patch+json: { schema: { $ref: "#/components/schemas/Hold" } }
      responses: { 204: { description: done } }
      x-qits-action:
        - command: things hold
          summary: Hold a thing
          args:
            thingId: { position: 1 }
            body.hold: { fixed: true }
            body.note.text: { position: 2, words: true }
        - command: things release
          args:
            thingId: {}
            body.hold: { negate: true, default: false }
            body.note.text: {}
            body.days: { completes: things parts }
components:
  parameters:
    Limit: { name: limit, in: query, description: At most this many., schema: { type: [integer, "null"] } }
  schemas:
    Kind: { type: string, description: What kind., enum: [BIG, SMALL, null] }
    Parts:
      allOf:
        - { type: object, properties: { truncated: { type: boolean } } }
        - properties:
            items: { type: array, items: { $ref: "#/components/schemas/Part" } }
    Part:
      type: object
      properties:
        id: { type: string }
        owner: { oneOf: [{ $ref: "#/components/schemas/Owner" }, { type: "null" }] }
    Owner: { properties: { name: { type: string }, owner: { $ref: "#/components/schemas/Owner" } } }
    Hold:
      type: object
      required: [hold, note]
      anyOf: [{ required: [days] }, { required: [reason] }]
      properties:
        hold: { type: boolean, description: Whether to hold it. }
        note: { type: object, required: [text], properties: { text: { type: string, description: Why. } } }
        days: { type: array, items: { type: string }, description: The days. }
`

func read(t *testing.T, raw string) []Action {
	t.Helper()
	out, err := ReadActions([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestReadActions(t *testing.T) {
	var tree map[string]any
	if err := yaml.Unmarshal([]byte(strings.NewReplacer("404:", `"404":`, "200:", `"200":`, "204:", `"204":`).Replace(things)), &tree); err != nil {
		t.Fatal(err)
	}
	asJSON, err := json.Marshal(tree)
	if err != nil {
		t.Fatal(err)
	}
	for form, raw := range map[string]string{"YAML": things, "JSON": string(asJSON)} {
		t.Run(form, func(t *testing.T) {
			all := read(t, raw)
			if len(all) != 3 {
				t.Fatalf("%d commands, want 3", len(all))
			}
			for _, a := range all {
				if len(a.Problems) > 0 {
					t.Errorf("%s: %v", a.Command, a.Problems)
				}
			}
			parts, hold, release := all[0], all[1], all[2]
			if parts.Command != "things parts" || parts.Method != "GET" || parts.Path != "/shop/api/things/{thingId}" || parts.OperationID != "listParts" ||
				parts.Summary != "The parts of a thing" || time.Duration(parts.Timeout) != 150*time.Second || parts.AnswerType != "application/json" {
				t.Errorf("parts is %+v", parts)
			}
			if a := parts.Args["thingId"]; a.In != "path" || !a.Required || a.Description != "The thing's id." || !slices.Equal(a.Options(), []string{"--thing"}) {
				t.Errorf("thingId is %+v", a)
			}
			if a := parts.Args["limit"]; a.In != "query" || a.Required || a.Type != "integer" || a.Option != "--limit" {
				t.Errorf("limit is %+v", a)
			}
			if a := parts.Args["bodies"]; a.Default != false || a.Description != "With the bodies." {
				t.Errorf("bodies is %+v", a)
			}
			if a := parts.Args["kind"]; a.Options() != nil || len(a.Schema.Enum()) != 2 || a.Schema.Node()["type"] != "string" {
				t.Errorf("kind is %+v", a)
			}
			row, ok := parts.Row()
			if name, found := row.Field("owner.name"); !ok || !found || name.Type() != "string" {
				t.Errorf("a row has no owner.name")
			}
			if hold.BodyType != "application/merge-patch+json" || !hold.BodyRequired || hold.Summary != "Hold a thing" || !hold.Answer.IsZero() {
				t.Errorf("hold is %+v", hold)
			}
			if a := hold.Args["body.note.text"]; a.In != "body" || a.Name != "note.text" || !a.Required || a.Option != "" {
				t.Errorf("text is %+v", a)
			}
			if a := release.Args["body.hold"]; a.Required || !slices.Equal(a.Options(), []string{"--no-hold", "--hold"}) {
				t.Errorf("hold is %+v", a)
			}
			if a := release.Args["body.days"]; a.Type != "array" || a.Required || a.Schema.Items().Type() != "string" {
				t.Errorf("days is %+v", a)
			}
		})
	}
}

func TestNoActions(t *testing.T) {
	if got := read(t, "paths: { /x: { get: { operationId: x } } }"); got != nil {
		t.Errorf("read %+v", got)
	}
	if _, err := ReadActions([]byte("paths: [")); err == nil {
		t.Error("read a document that is no YAML")
	}
}

// A command that cannot be built says why. Each case replaces a text of the
// document.
func TestProblems(t *testing.T) {
	const thing, limit = "thingId: { position: 1, option: --thing }", "          limit:\n"
	for name, c := range map[string]struct{ old, new, want string }{
		"a newer version":         {"command: things parts", "command: things parts\n        version: 3", "version 3 is not known; this code knows 1 to 2"},
		"a field of another type": {"command: things parts", "command: [things]", "it cannot be read: json: cannot unmarshal array"},
		"no duration":             {"150s", "150", "it cannot be read: "},
		"a word for a duration":   {"150s", "long", `invalid duration`},
		"no time":                 {"150s", "0s", `the timeout "0s" is not positive`},
		"a command name":          {"command: things parts", "command: Things", `command "Things" is not lower-case words`},
		"an unknown argument":     {limit, "          limits:\n", "limits is no parameter or body field of the operation"},
		"an unknown body field":   {"body.days: { completes: things parts }", "body.dayz: {}", "body.dayz is no parameter or body field"},
		"an option name":          {limit, "          limit: { option: limit }\n", `limit: option "limit" is not --lower-case-words`},
		"an option of the client": {limit, "          limit: { option: --output }\n", "limit: every command has its own --output"},
		"one option twice":        {limit, "          limit: { option: --thing }\n", "limit and thingId are both --thing"},
		"one position twice":      {limit, "          limit: { position: 1 }\n", "limit and thingId are both at position 1"},
		"a missing position":      {thing, "thingId: { position: 2 }", "position 1 is missing"},
		"a negative position":     {thing, "thingId: { position: -1 }", "thingId: positions count from 1"},
		"an optional one first":   {thing + "\n" + limit, "thingId: { position: 2 }\n          limit: { position: 1 }\n", "thingId is required and stands after limit, which is not"},
		"a required parameter":    {"          " + thing + "\n", "", "the operation requires thingId, and no argument sends it"},
		"a required body field":   {"            body.hold: { fixed: true }\n", "", "the operation requires body.hold, and no argument sends it"},
		"a fixed option":          {"kind: { fixed: BIG }", "kind: { fixed: BIG, option: --kind }", "kind: a fixed value is always sent"},
		"a fixed value":           {"kind: { fixed: BIG }", "kind: { fixed: big }", "kind: the document does not allow the fixed value big"},
		"a default":               {"bodies: { default: false }", "bodies: { default: 1 }", "bodies: the document does not allow the default 1"},
		"a default of a list":     {"body.days: { completes: things parts }", "body.days: { default: [MON] }", "body.days: the document does not allow the default [MON]"},
		"a default never sent":    {"limit:\n", "limit: { required: true, default: 5 }\n", "limit: it is required, so its default is never sent"},
		"an object":               {"            body.note.text: {}\n", "            body.note: {}\n", `body.note: its type "object" cannot be an option`},
		"a switch at a position":  {"bodies: { default: false }", "bodies: { position: 2 }", "bodies: a switch has no position"},
		"a required switch":       {"body.hold: { negate: true, default: false }", "body.hold: {}", "body.hold: a switch may be left out, so it needs a default"},
		"a negated text":          {limit, "          limit: { negate: true }\n", "limit: only a boolean can be negated"},
		"words without place":     {"body.note.text: {}", "body.note.text: { words: true }", "body.note.text: words needs a text field and a position"},
		"column without completes": {"body.note.text: {}", "body.note.text: { column: ID }", "body.note.text: column needs completes"},
		"column with spaces":      {"body.days: { completes: things parts }", `body.days: { completes: things parts, column: " ID " }`, `body.days: column " ID " has leading or trailing space`},
		"words before the last":   {"thingId: { position: 1 }", "thingId: { position: 1, words: true }", "thingId: words must be the last position"},
		"stdin without a body":    {"timeout: 150s", "stdin: body", "stdin is body, and the operation has no body"},
		"stdin elsewhere":         {"summary: Hold a thing", "stdin: json", `stdin "json" is neither body nor body.<field>`},
		"stdin to a list":         {"summary: Hold a thing", "stdin: body.days", "stdin is body.days, which is no text field of the body"},
		"stdin twice":             {"summary: Hold a thing", "stdin: body.note.text", "body.note.text is both stdin and an argument"},
		"stdin and a field":       {"summary: Hold a thing", "stdin: body", "stdin is the whole body, so body.hold cannot be an argument"},
		"one of one":              {"summary: Hold a thing", "exactlyOne: [thingId]", "exactlyOne names one argument"},
		"one of a fixed value":    {"summary: Hold a thing", "exactlyOne: [thingId, body.hold]", "exactlyOne names body.hold, which is no option without a default"},
		"an outside reference":    {`$ref: "#/components/parameters/Limit"`, `$ref: "other.yml#/Limit"`, "limit is no parameter"},
	} {
		t.Run(name, func(t *testing.T) {
			doc := strings.Replace(things, c.old, c.new, 1)
			if doc == things {
				t.Fatalf("the document does not hold %q", c.old)
			}
			var all []string
			for _, a := range read(t, doc) {
				all = append(all, a.Problems...)
			}
			if !strings.Contains(strings.Join(all, "\n"), c.want) {
				t.Errorf("the problems are\n%s\nwant %s", strings.Join(all, "\n"), c.want)
			}
		})
	}
}

func TestExactlyOneAndStdin(t *testing.T) {
	doc := strings.NewReplacer(
		"summary: Hold a thing", "stdin: body.note.text",
		"            body.note.text: { position: 2, words: true }\n", "",
		"limit:\n", "limit: {}\n          kind: {}\n",
		"          kind: { fixed: BIG }\n", "",
		"timeout: 150s", "exactlyOne: [limit, kind]").Replace(things)
	for _, a := range read(t, doc) {
		if len(a.Problems) > 0 {
			t.Errorf("%s: %v", a.Command, a.Problems)
		}
	}
	// The whole body on stdin needs no argument for its fields.
	doc = strings.Replace(things, "            thingId: { position: 1 }\n            body.hold: { fixed: true }\n            body.note.text: { position: 2, words: true }\n",
		"            thingId: { position: 1 }\n          stdin: body\n", 1)
	if a := read(t, doc)[1]; a.Stdin != "body" || len(a.Problems) > 0 {
		t.Errorf("%+v", a)
	}
}

func TestReadActionGroups(t *testing.T) {
	got, err := ReadActionGroups([]byte(`x-qits-action-groups:
  things: { summary: What the shop sells., notes: [A note.], aFieldOfLater: 1 }
  things parts:
  shelves: [no map]
`))
	if err != nil || len(got) != 3 {
		t.Fatalf("read %+v, %v", got, err)
	}
	if g := got["things"]; g.Summary != "What the shop sells." || !slices.Equal(g.Notes, []string{"A note."}) || g.Problems != nil {
		t.Errorf("things is %+v", g)
	}
	if got["things parts"].Problems != nil || len(got["shelves"].Problems) != 1 {
		t.Errorf("read %+v", got)
	}
	if got, err := ReadActionGroups([]byte("paths: {}")); err != nil || len(got) != 0 {
		t.Errorf("read %+v, %v", got, err)
	}
	if _, err := ReadActionGroups([]byte("paths: [")); err == nil {
		t.Error("read a document that is no YAML")
	}
}

func TestRange(t *testing.T) {
	for _, raw := range []string{
		`x: { type: integer, minimum: 1, maximum: 9.5 }`,
		`{"x": {"anyOf": [{"type": "integer", "minimum": 1, "maximum": 9.5}, {"type": "null"}]}}`,
	} {
		doc, err := openAPITree([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		x := Schema{asMap(doc["x"]), doc}
		if low, high := x.Range(); low == nil || *low != 1 || high == nil || *high != 9.5 {
			t.Errorf("%s: the range is %v to %v", raw, low, high)
		}
		if x.accepts(0.0) || !x.accepts(9.0) || x.accepts(10.0) {
			t.Errorf("%s: a default outside the range is accepted", raw)
		}
	}
	if low, high := (Schema{}).Range(); low != nil || high != nil {
		t.Error("nothing has a range")
	}
}

const parsed = `paths:
  /shop/api/things/{thing}:
    post:
      parameters:
        - { name: thing, in: path, required: true, schema: { type: string } }
        - { name: limit, in: query, schema: { type: integer, minimum: 1, maximum: 100 } }
        - { name: share, in: query, schema: { type: number } }
        - { name: day, in: query, schema: { type: array, items: { type: integer, maximum: 31 } } }
        - { name: above, in: query, schema: { type: string } }
        - { name: below, in: query, schema: { type: string } }
        - { name: all, in: query, schema: { type: boolean } }
        - { name: dryRun, in: query, schema: { type: boolean } }
        - { name: note, in: query, schema: { type: string } }
        - { name: kind, in: query, schema: { type: string, enum: [BIG] } }
        - { name: repo, in: query, schema: { type: string } }
      x-qits-action:
        command: things hold
        args:
          thing: { position: 1, option: --thing }
          note: { position: 2, words: true }
          dryRun: { negate: true, default: true }
          repo: { fixed: parts }
          limit:
          share:
          day:
          above:
          below:
          all:
          kind:
        exactlyOne: [above, below]
`

func TestParse(t *testing.T) {
	a := read(t, parsed)[0]
	if len(a.Problems) > 0 {
		t.Fatal(a.Problems)
	}
	for line, want := range map[string]string{
		"things hold lab --above x":                                   `{"above":["x"],"thing":["lab"]}`,
		"things --thing lab --below=x=y hold":                         `{"below":["x=y"],"thing":["lab"]}`,
		"--all things hold --above x lab two more --day 1,2 words":    `{"above":["x"],"all":["true"],"day":["1","2"],"note":["two more words"],"thing":["lab"]}`,
		"things hold --day 1 --day 31 lab --above x":                  `{"above":["x"],"day":["1","31"],"thing":["lab"]}`,
		"things hold lab --above x --no-dry-run":                      `{"above":["x"],"dryRun":["false"],"thing":["lab"]}`,
		"things hold lab --above x --dry-run -o json --yes":           `{"--yes":["true"],"-o":["json"],"above":["x"],"dryRun":["true"],"thing":["lab"]}`,
		"things hold --above x -- lab --all -- -x":                    `{"above":["x"],"note":["--all -- -x"],"thing":["lab"]}`,
		"things hold lab --above x --limit 100 --share -0.5 --kind b": `{"above":["x"],"kind":["b"],"limit":["100"],"share":["-0.5"],"thing":["lab"]}`,
		"things hold --above x":                                       "--thing is required",
		"things hold lab":                                             "exactly one of --above, --below is required",
		"things hold lab --above x --below y":                         "exactly one of --above, --below is required",
		"":                                                            `it is not the command "things hold"`,
		"things --thing lab":                                          `it is not the command "things hold"`,
		"things release --id 1":                                       `"release" is not the command "things hold"`,
		"things hold --repo x":                                        "it has no option --repo",
		"things hold -x":                                              "it has no option -x",
		"things hold --all=true":                                      "--all is a switch and takes no value",
		"things hold --yes=true":                                      "--yes is a switch and takes no value",
		"things hold --above":                                         "--above needs a value",
		"things hold --above --all":                                   "--above needs a value",
		"things hold --above x --above y":                             "--above is given twice",
		"things hold lab --thing lab":                                 "--thing is given twice",
		"things hold --limit 0":                                       `--limit: "0" is below the smallest value, 1`,
		"things hold --limit 101":                                     `--limit: "101" is above the largest value, 100`,
		"things hold --limit 1.5":                                     `--limit: "1.5" is no whole number`,
		"things hold --share NaN":                                     `--share: "NaN" is no number`,
		"things hold --day 1,32":                                      `--day: "32" is above the largest value, 31`,
	} {
		t.Run(line, func(t *testing.T) {
			values, err := a.Parse(strings.Fields(line))
			got := ""
			if err != nil {
				got = err.Error()
			} else if got = a.Missing(values); got == "" {
				raw, _ := json.Marshal(values)
				got = string(raw)
			}
			if got != want {
				t.Errorf("got  %s\nwant %s", got, want)
			}
		})
	}
	a = read(t, things)[0]
	if _, err := a.Parse(strings.Fields("things parts lab more")); err == nil || err.Error() != `"more" is one word too many` {
		t.Error(err)
	}
}

const changed = `paths:
  /shop/api/things/{id}:
    patch:
      parameters: [{ name: id, in: path, required: true, schema: { type: string } }]
      requestBody:
        content:
          application/json:
            schema:
              type: object
              minProperties: 1
              properties:
                slots: { type: [integer, "null"], minimum: 0, maximum: 9 }
                size: { type: [string, "null"] }
                most: { type: object, properties: { desk: { type: [integer, "null"] }, room: { type: integer } } }
                mirror: { type: boolean }
                about: { type: string }
                tags: { type: array, items: { type: string } }
      x-qits-action:
        version: 2
        command: things change
        args:
          id: { position: 1 }
          body.slots: { values: { none: null } }
          body.size: { values: { none: null } }
          body.most.desk: { option: --most-desk, values: { none: null } }
          body.most.room: { option: --most-room }
          body.mirror: { values: { "on": true, "off": false } }
          body.about: { blank: true }
          body.tags: {}
`

// Words that send another value, a blank text, and a call that changes nothing.
func TestValues(t *testing.T) {
	a := read(t, changed)[0]
	if len(a.Problems) > 0 {
		t.Fatal(a.Problems)
	}
	if none, stated := a.Args["body.slots"].Values["none"]; none != nil || !stated || a.Args["body.mirror"].Values["on"] != true || a.Args["body.mirror"].Switch() {
		t.Errorf("%+v %+v", a.Args["body.slots"], a.Args["body.mirror"])
	}
	for line, want := range map[string]string{
		"x --slots NONE --mirror Off": "",
		"x --slots 9 --mirror=true":   "",
		"x --about=":                  "",
		"x --most-desk none":          "",
		"x --slots 10":                `--slots: "10" is above the largest value, 9`,
		"x --slots no":                `--slots: "no" is no whole number`,
		"x --mirror maybe":            `--mirror: "maybe" is neither true nor false`,
		"x --mirror":                  "--mirror needs a value",
		"x":                           "at least 1 of --about, --mirror, --most-desk, --most-room, --size, --slots, --tags is required",
	} {
		values, err := a.Parse(append([]string{"things", "change"}, strings.Fields(line)...))
		got := ""
		if err != nil {
			got = err.Error()
		} else {
			got = a.Missing(values)
		}
		if got != want {
			t.Errorf("%s: %q, want %q", line, got, want)
		}
	}
	// Fields inside one object are one field of the body.
	two := read(t, strings.Replace(changed, "minProperties: 1", "minProperties: 2", 1))[0]
	if two.Missing(map[string][]string{"id": {"x"}, "body.most.desk": {"1"}, "body.most.room": {"1"}}) == "" ||
		two.Missing(map[string][]string{"id": {"x"}, "body.most.desk": {"1"}, "body.slots": {"1"}}) != "" {
		t.Error("the fields are counted wrongly")
	}
	for _, c := range []struct{ old, new, want string }{
		{"version: 2", "version: 1", "body.about: values and blank need version: 2"},
		{"        version: 2\n", "", "body.slots: values and blank need version: 2"},
		{"slots: { type: [integer, \"null\"]", "slots: { type: integer", `body.slots: values: the document does not allow null, which "none" sends`},
		{"id: { position: 1 }", "id: { position: 1, values: { none: null } }", "id: values: the document does not allow null"},
		{`"on": true`, `"on": 1`, `body.mirror: values: the document does not allow 1, which "on" sends`},
		{`"on": true`, `"on": true, "ON": true`, `body.mirror: values: "on" is there twice, and case does not count`},
		{`"on": true`, `" on": true`, `body.mirror: values: " on" is no word`},
		{"body.tags: {}", "body.tags: { values: { none: x } }", "body.tags: values needs an argument of one value"},
		{"body.tags: {}", "body.tags: { blank: true }", "body.tags: blank needs a text that may be left out"},
		{"{ blank: true }", "{ blank: true, required: true }", "body.about: blank needs a text that may be left out"},
		{"{ blank: true }", "{ blank: true, fixed: x }", "body.about: a fixed value is always sent"},
	} {
		doc := strings.Replace(changed, c.old, c.new, 1)
		if got := strings.Join(read(t, doc)[0].Problems, "\n"); doc == changed || !strings.Contains(got, c.want) {
			t.Errorf("%s: the problems are\n%s\nwant %s", c.new, got, c.want)
		}
	}
}

func TestOptionNames(t *testing.T) {
	for name, want := range map[string]string{"dryRun": "dry-run", "repository_id": "repository-id", "a.minAge": "min-age", "sha256Sum": "sha256-sum", "targetID": "target-id"} {
		if got := optionOf(name); got != want {
			t.Errorf("%s is %s, want %s", name, got, want)
		}
	}
}

func TestASchemaMadeOfItselfEnds(t *testing.T) {
	doc, err := openAPITree([]byte(`{a: {$ref: "#/a"}, b: {allOf: [{$ref: "#/b"}]}, n: {properties: {x: {type: integer}}, items: 1}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		s := Schema{asMap(doc[name]), doc}
		if s.Type() != "" || s.Description() != "" || !s.Items().IsZero() || s.Enum() != nil {
			t.Errorf("%s is something", name)
		}
	}
	n := Schema{asMap(doc["n"]), doc}
	if x, _ := n.Field("x"); n.Type() != "object" || !x.accepts(float64(3)) || x.accepts(3.5) || x.accepts("3") {
		t.Error("an integer accepts integers only")
	}
}

// Schemas that name each other several times would double the work at each step.
func TestSchemasThatFanOutEnd(t *testing.T) {
	doc := map[string]any{"a": map[string]any{"allOf": []any{}}}
	for range 20 {
		doc["a"].(map[string]any)["allOf"] = append(doc["a"].(map[string]any)["allOf"].([]any), map[string]any{"$ref": "#/a"})
	}
	if got := len((Schema{node: map[string]any{"$ref": "#/a"}, doc: doc}).parts(true)); got != 22 {
		t.Errorf("%d parts, want 22", got)
	}
}

// A command may take --version for itself, and then it is no client option.
func TestAVersionOfItsOwn(t *testing.T) {
	doc := []byte(`openapi: 3.1.0
paths:
  /shop/api/rollbacks:
    post:
      operationId: rollback
      summary: Go back
      parameters: [{ name: version, in: query, required: true, description: To this one., schema: { type: string } }]
      responses: { 204: { description: done } }
      x-qits-action: { command: rollback, args: { version: {} } }
`)
	all, err := ReadActions(doc)
	if err != nil || len(all) != 1 || len(all[0].Problems) != 0 {
		t.Fatalf("%v %+v", err, all)
	}
	values, err := all[0].Parse([]string{"rollback", "--version", "2026.1204.1", "-V"})
	if err != nil || !slices.Equal(values["version"], []string{"2026.1204.1"}) || values["-V"] == nil {
		t.Errorf("%v %v", values, err)
	}
}

func TestLabels(t *testing.T) {
	for label, fine := range map[string]bool{"lease id": true, "workKey": true, "<id>": false, "a  b": false} {
		arg := "{ position: 1, label: '" + label + "' }"
		all, err := ReadActions([]byte(strings.Replace(labelled, "ARG", arg, 1)))
		if err != nil || len(all) != 1 || (len(all[0].Problems) == 0) != fine || all[0].Args["id"].Label != label {
			t.Errorf("%q: %v %+v", label, err, all)
		}
	}
	if all, _ := ReadActions([]byte(strings.Replace(labelled, "ARG", "{ label: id }", 1))); len(all[0].Problems) == 0 {
		t.Error("a label without a position has no problem")
	}
}

const labelled = `openapi: 3.1.0
paths:
  /x/{id}:
    get:
      summary: One
      parameters: [{ name: id, in: path, required: true, description: It., schema: { type: string } }]
      responses: { 200: { description: ok } }
      x-qits-action: { command: x show, args: { id: ARG } }
`

func TestAPatchIsAMergePatch(t *testing.T) {
	doc := `openapi: 3.1.0
paths:
  /x:
    METHOD:
      summary: Change it
      requestBody:
        content:
          application/json: { schema: { properties: { n: { type: integer, format: int32, description: N. } } } }
          application/merge-patch+json: { schema: { properties: { n: { type: integer, format: int32, minimum: 0, description: N. } } } }
      responses: { 204: { description: done } }
      x-qits-action: { command: x change, args: { body.n: {} } }
`
	for method, want := range map[string]string{"patch": "application/merge-patch+json", "put": "application/json"} {
		all, err := ReadActions([]byte(strings.Replace(doc, "METHOD", method, 1)))
		if err != nil || len(all) != 1 || len(all[0].Problems) != 0 || all[0].BodyType != want {
			t.Fatalf("%s: %v %+v", method, err, all)
		}
		if _, err := all[0].Parse([]string{"x", "change", "--n", "99999999999"}); err == nil || !strings.Contains(err.Error(), "2147483647") {
			t.Errorf("%s: %v", method, err)
		}
	}
}
