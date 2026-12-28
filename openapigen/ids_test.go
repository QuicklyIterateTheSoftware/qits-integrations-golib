package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// answering is a document with one operation, whose 200 has the schema A.
func answering(schemas string) string {
	return `openapi: 3.1.0
info: { title: x, version: "1" }
paths:
  /a:
    get:
      operationId: getA
      responses:
        "200": { description: ok, content: { application/json: { schema: { $ref: "#/components/schemas/A" } } } }
components:
  schemas:
    UUID: { type: string, format: uuid }
` + schemas
}

func findings(t *testing.T, doc string) []technicalID {
	t.Helper()
	root, err := parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	return technicalIDs(root)
}

func TestWhatIsATechnicalID(t *testing.T) {
	const s = ": { type: string }"
	for _, c := range []struct {
		name, schema string
		properties   []string
		want         string // <field>: <thing>; <beside>, "" for no finding
	}{
		{"a project", "A", []string{"projectId" + s, "projectSlug" + s}, "projectId: a project; projectSlug"},
		{"a UUID by reference, with a prefix", "A", []string{"pinTargetId: { $ref: '#/components/schemas/UUID' }", "pinTargetName" + s, "targetName" + s}, "pinTargetId: a target; pinTargetName"},
		{"one that may be null", "A", []string{"environmentId: { type: [string, 'null'] }", "environmentName" + s}, "environmentId: an environment; environmentName"},
		{"one of a union with null", "A", []string{"ideaId: { oneOf: [{ $ref: '#/components/schemas/UUID' }, { type: 'null' }] }"}, "ideaId: an idea; "},
		{"a list", "A", []string{"applicationIds: { type: array, items: { type: string } }"}, "applicationIds: an application; "},
		{"a repository by its short names", "A", []string{"repoId" + s, "catalogId" + s, "repository" + s}, "repoId: a repository; repository | catalogId: a repository; repository"},
		{"a work item beside its qualified id", "A", []string{"workId" + s, "qualifiedId" + s}, "workId: a work item; qualifiedId"},
		{"another item than the answer's", "A", []string{"gateTicketId" + s, "qualifiedId" + s}, "gateTicketId: a work item; "},
		{"a link without Id", "A", []string{"supersededBy" + s, "supersededByQualifiedId" + s}, "supersededBy: a work item, idea or release request; supersededByQualifiedId"},
		{"a link the item has no readable id for", "A", []string{"relatedTo" + s}, "relatedTo: a work item; "},
		{"a parent that is a commit", "A", []string{"parent" + s}, ""},
		{"any subject with a qualified id", "A", []string{"subjectId" + s, "subjectQualifiedId" + s}, "subjectId: a work item, idea or release request; subjectQualifiedId"},
		{"a release request", "A", []string{"requestId" + s, "requestQualifiedId" + s}, "requestId: a release request; requestQualifiedId"},
		{"a release request by its name", "A", []string{"releaseRequestId" + s}, "releaseRequestId: a release request; "},
		{"another request", "A", []string{"requestId" + s}, ""},
		{"an id beside a qualified id", "A", []string{"id" + s, "qualifiedId" + s}, "id: a work item, idea or release request; qualifiedId"},
		{"the id of a target", "TargetCapacityEntry", []string{"id" + s, "name" + s}, "id: a target; name"},
		{"the id of an application", "PdApplicationDto1", []string{"id" + s, "name" + s}, "id: an application; name"},
		{"the id of a target's audit row", "TargetAuditRow", []string{"id" + s, "name" + s}, ""},
		{"things without a readable id", "A", []string{"id" + s, "leaseId" + s, "runId" + s, "agentId" + s, "deploymentId" + s, "commentId" + s, "ownerUserId" + s, "peerId" + s, "clientId" + s}, ""},
		{"a number", "A", []string{"targetId: { type: integer }"}, ""},
		{"an enum", "A", []string{"targetId: { type: string, enum: [A] }"}, ""},
		{"a field described as readable", "A", []string{"entityId: { type: string, description: \"The work item's qualified id (qits-123).\" }"}, ""},
		{"a field described as a UUID", "A", []string{"projectId: { type: string, description: \"The project's id, a UUID; its slug is projectSlug\" }"}, "projectId: a project; "},
		{"a slug mentioned later", "A", []string{"projectId: { type: string, description: The project; see also its slug }"}, "projectId: a project; "},
		{"a bare name", "A", []string{"project" + s}, ""},
		{"a bare name of format uuid", "A", []string{"project: { $ref: '#/components/schemas/UUID' }"}, "project: a project; "},
		{"a bare name described as a UUID", "A", []string{"project: { type: string, description: The UUID of the project }"}, "project: a project; "},
	} {
		t.Run(c.name, func(t *testing.T) {
			schema := "    A: { $ref: '#/components/schemas/" + c.schema + "' }\n    " + c.schema + ":\n      type: object\n      properties:\n"
			if c.schema == "A" {
				_, schema, _ = strings.Cut(schema, "\n")
			}
			for _, p := range c.properties {
				schema += "        " + p + "\n"
			}
			var got []string
			for _, f := range findings(t, answering(schema)) {
				name, ok := strings.CutPrefix(f.field, c.schema+".")
				if !ok {
					t.Errorf("%s is no field of %s", f.field, c.schema)
				}
				got = append(got, name+": "+f.thing+"; "+strings.Join(f.readable, ", "))
			}
			if s := strings.Join(got, " | "); s != c.want {
				t.Errorf("got  %q\nwant %q", s, c.want)
			}
		})
	}
}

func TestWhichFieldsAreAnswered(t *testing.T) {
	const doc = `openapi: 3.1.0
info: { title: x, version: "1" }
paths:
  /projects/{projectId}:
    parameters: [{ name: projectId, in: path, required: true, schema: { type: string } }]
    get:
      operationId: getOne
      responses:
        "200": { $ref: "#/components/responses/One" }
        "404": { description: no, content: { application/json: { schema: { $ref: "#/components/schemas/Refused" } } } }
    post:
      operationId: change
      requestBody: { content: { application/json: { schema: { $ref: "#/components/schemas/Asked" } } } }
      responses:
        "201":
          description: ok
          content:
            application/json:
              schema:
                type: object
                properties:
                  work: { type: object, properties: { id: { type: string }, qualifiedId: { type: string } } }
                  all: { type: array, items: { $ref: "#/components/schemas/Node" } }
                  by: { type: object, additionalProperties: { $ref: "#/components/schemas/Part" } }
        "204": { description: nothing }
  /stream:
    get:
      operationId: follow
      responses:
        "200": { description: ok, content: { text/event-stream: { schema: { $ref: "#/components/schemas/Event" } } } }
components:
  responses:
    One: { description: ok, content: { application/json: { schema: { $ref: "#/components/schemas/Node" } } } }
  schemas:
    Refused: { type: object, properties: { projectId: { type: string } } }
    Asked: { type: object, properties: { projectId: { type: string } } }
    Event: { type: object, properties: { projectId: { type: string } } }
    Part: { type: object, properties: { repoId: { type: string } } }
    Node:
      allOf:
        - type: object
          properties:
            targetId: { type: string }
            next: { $ref: "#/components/schemas/Node" }
            volume: { type: object, properties: { targetId: { type: string } } }
`
	var got []string
	for _, f := range findings(t, doc) {
		got = append(got, f.field+" "+strings.Join(f.operations, ","))
	}
	want := []string{"Node.targetId getOne,change", "Node.volume.targetId getOne,change", "change.work.id change", "Part.repoId change"}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestATechnicalIDFailsUnlessExcepted(t *testing.T) {
	const thing = "    A:\n      type: object\n      properties:\n        projectId: { type: string }\n        targetId: { type: string }\n        targetName: { type: string }\n"
	const (
		todo    = "; answer the readable id only, or name the field in openapigen.yaml with a reason"
		target  = "openapigen: " + document + ":16: A.targetId names a target by a technical id; beside it: targetName (getA)" + todo
		project = "openapigen: " + document + ":15: A.projectId names a project by a technical id; no readable id seems to be beside it (getA)" + todo
	)
	for _, c := range []struct {
		name, exceptions string
		report, wrong    string
	}{
		{"no exceptions", "", "technical ids in answers: 2, and 0 more excepted", project + "\n" + target},
		{"an exception", "technicalIds:\n  - { field: A.projectId, reason: others store it }\n", "technical ids in answers: 1, and 1 more excepted", target},
		{"an exception for each", "technicalIds:\n  - { field: A.targetId, reason: x }\n  - { field: A.projectId, reason: x }\n", "technical ids in answers: 0, and 2 more", ""},
		{"an exception without a reason", "technicalIds:\n  - { field: A.targetId, reason: ' ' }\n  - { field: A.projectId, reason: x }\n", "",
			"openapigen: openapigen.yaml: a technical id needs its field and a reason: \"A.targetId\""},
		{"an exception nothing needs", "technicalIds:\n  - { field: A.targetId, reason: x }\n  - { field: A.projectId, reason: x }\n  - { field: A.targetName, reason: x }\n", "technical ids in answers: 0, and 2 more",
			"openapigen: openapigen.yaml excepts the technical id A.targetName, which is no finding (any more); remove it"},
		{"an exception given twice", "technicalIds:\n  - { field: A.targetId, reason: x }\n  - { field: A.projectId, reason: x }\n  - { field: A.targetId, reason: x }\n", "technical ids in answers: 0, and 2 more",
			"openapigen: openapigen.yaml excepts the technical id A.targetId, which is no finding (any more); remove it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			put(t, root, document, answering(thing))
			if c.exceptions != "" {
				put(t, root, exceptionsFile, c.exceptions)
			}
			var out strings.Builder
			wrong := ""
			if err := ids(root, &out); err != nil {
				wrong = err.Error()
			}
			if wrong != c.wrong {
				t.Errorf("got  %q\nwant %q", wrong, c.wrong)
			}
			if !strings.Contains(out.String(), c.report) {
				t.Errorf("reported %q, want %q", out.String(), c.report)
			}
		})
	}
}

// check fails for a finding, and for the list of exceptions.
func TestCheckFailsForTechnicalIDs(t *testing.T) {
	root := repository(t, nil)
	put(t, root, document, strings.Replace(things, "\n          state: {", "\n          targetId: { type: string }\n          state: {", 1))
	if err := write(root); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, document))
	if err != nil {
		t.Fatal(err)
	}
	if found := findings(t, string(raw)); len(found) != 1 || found[0].field != "Thing.targetId" {
		t.Fatalf("found %v, want Thing.targetId", found)
	}
	for exceptions, want := range map[string]string{
		"": "Thing.targetId names a target by a technical id",
		"technicalIds:\n  - { field: Thing.targetId, reason: x }\n": "",
		"technicalIds:\n  - { field: Thing.goneId, reason: x }\n":   "excepts the technical id Thing.goneId",
	} {
		if exceptions != "" {
			put(t, root, exceptionsFile, exceptions)
		}
		if err := check(root, ""); (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", exceptions, err, want)
		}
		if err := os.RemoveAll(filepath.Join(root, exceptionsFile)); err != nil {
			t.Fatal(err)
		}
	}
}
