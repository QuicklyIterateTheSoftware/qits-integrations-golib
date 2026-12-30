package entitydocs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Marking says why a table is persisted, as the Java entities' markers do
// (qits-arch-rules: a domain entity reached through a DTO, @Technical,
// @Projection, or a known gap).
type Marking struct {
	kind                 string
	reason               string
	projectionOf         string
	knownGap             string
	operations           []string
	dtos                 []string
	notBackedUp          bool
	backupExcludedReason string
}

// Domain marks product data an API hands out, through the operations named by
// their operationId in the OpenAPI document. A domain table needs one.
func Domain(operationIDs ...string) Marking {
	return Marking{kind: "domain", operations: operationIDs}
}

// Through names the Go types the domain table's data is handed out as, for
// example Domain("getThing").Through(api.Thing{}).
func (m Marking) Through(dtos ...any) Marking {
	out := m
	out.dtos = append(append([]string(nil), m.dtos...), typeNames(dtos)...)
	return out
}

// Technical marks a table no API hands out, with the reason.
func Technical(reason string) Marking {
	return Marking{kind: "technical", reason: reason}
}

// Projection marks a local copy of another application's entity, named
// <application>:<Entity>, for example "qits-projects:Project".
func Projection(of string) Marking {
	return Marking{kind: "projection", projectionOf: of}
}

// KnownGap marks a domain table no API hands out yet, naming the work item
// that closes the gap, for example "qits-1234".
func KnownGap(item string) Marking {
	return Marking{kind: "domain", knownGap: item}
}

// NotBackedUp marks the table's row data as excluded from backups, with the
// reason. Its schema definition is kept so a restored service starts. A
// foreign key from a backed-up table to a NotBackedUp table fails CheckExposure.
func (m Marking) NotBackedUp(reason string) Marking {
	out := m
	out.notBackedUp = true
	out.backupExcludedReason = reason
	return out
}

func typeNames(values []any) []string {
	var out []string
	for _, v := range values {
		t := reflect.TypeOf(v)
		for t != nil && t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		if t == nil || t.Name() == "" {
			out = append(out, fmt.Sprintf("%T", v))
			continue
		}
		out = append(out, t.PkgPath()+"."+t.Name())
	}
	return out
}

var (
	projectionName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*:[A-Za-z][A-Za-z0-9]*$`)
	workItem       = regexp.MustCompile(`^[a-z][a-z0-9-]*-[0-9]+$`)
)

// The map's shape: EntityExposure's formatVersion 3.
type exposureMap struct {
	FormatVersion int           `json:"formatVersion"`
	Application   string        `json:"application"`
	Entities      []exposedJSON `json:"entities"`
}

type exposedJSON struct {
	Entity               string          `json:"entity"`
	Table                string          `json:"table"`
	Marking              string          `json:"marking"`
	Reason               *string         `json:"reason"`
	ProjectionOf         *string         `json:"projectionOf"`
	KnownGap             *string         `json:"knownGap"`
	BackedUp             bool            `json:"backedUp"`
	BackupExcludedReason *string         `json:"backupExcludedReason"`
	DTOs                 []dtoJSON       `json:"dtos"`
	Operations           []operationJSON `json:"operations"`
}

type dtoJSON struct {
	Type string  `json:"type"`
	Kind string  `json:"kind"`
	Via  *string `json:"via"`
	Site *string `json:"site"`
}

type operationJSON struct {
	OperationID string  `json:"operationId"`
	Method      string  `json:"method"`
	Path        string  `json:"path"`
	DTO         *string `json:"dto"`
	Kind        *string `json:"kind"`
	Cardinality string  `json:"cardinality"`
}

// CheckExposure generates docs/entities.json and compares it with the
// committed file. It fails, in update mode too, when a table has no marking,
// a marking names no table, a marking is incomplete, a domain table names an
// operation the OpenAPI document does not have, a NotBackedUp marking has no
// reason, or a backed-up table has a foreign key referencing a NotBackedUp
// table: the rules the Java EntityExposureTest holds a service to.
func CheckExposure(t *testing.T, o Options) {
	t.Helper()
	problems, err := exposure(o)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
}

// exposure is CheckExposure: the problems it finds, or an error when it
// cannot generate the map at all.
func exposure(o Options) ([]string, error) {
	if len(o.Units) == 0 {
		return nil, fmt.Errorf("entitydocs: no units: name each database and its migrations directory")
	}
	root := o.root()
	app, err := o.application(root)
	if err != nil {
		return nil, err
	}
	ops, err := readOperations(filepath.Join(root, orDefault(o.OpenAPI, OpenAPIFile)))
	if err != nil {
		return nil, err
	}
	m := exposureMap{FormatVersion: 3, Application: app, Entities: []exposedJSON{}}
	seen := map[string]bool{}
	var problems []string
	for _, u := range o.Units {
		tables, _, err := unitTables(context.Background(), o.DSN, root, u)
		if err != nil {
			return nil, err
		}
		for _, tb := range tables {
			if seen[tb.Name] {
				return nil, fmt.Errorf("entitydocs: two units have a table %s; the markings are keyed by table name", tb.Name)
			}
			seen[tb.Name] = true
			mark, ok := o.Tables[tb.Name]
			if !ok {
				problems = append(problems, fmt.Sprintf("entitydocs: table %s has no marking: mark it Domain, Technical, Projection or KnownGap in Options.Tables", tb.Name))
				continue
			}
			e, found := exposed(tb, mark, ops)
			for _, p := range found {
				problems = append(problems, fmt.Sprintf("entitydocs: table %s: %s", tb.Name, p))
			}
			if !mark.notBackedUp {
				for _, fk := range tb.Foreign {
					if target, ok := o.Tables[fk.References]; ok && target.notBackedUp {
						fkDesc := strings.Join(fk.Columns, ", ")
						if fk.Name != "" {
							fkDesc = fmt.Sprintf("%s (%s)", fk.Name, fkDesc)
						}
						problems = append(problems, fmt.Sprintf("entitydocs: table %s: backed-up table has foreign key %s referencing NotBackedUp table %s", tb.Name, fkDesc, fk.References))
					}
				}
			}
			m.Entities = append(m.Entities, e)
		}
	}
	for _, name := range sortedMarkings(o.Tables) {
		if !seen[name] {
			problems = append(problems, fmt.Sprintf("entitydocs: Options.Tables marks %s, and no unit has that table", name))
		}
	}
	if len(problems) > 0 {
		return problems, nil
	}
	sort.Slice(m.Entities, func(i, j int) bool {
		if m.Entities[i].Entity != m.Entities[j].Entity {
			return m.Entities[i].Entity < m.Entities[j].Entity
		}
		return m.Entities[i].Table < m.Entities[j].Table
	})
	var raw strings.Builder
	enc := json.NewEncoder(&raw)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	file := filepath.Join(root, orDefault(o.File, ExposureFile))
	if msg := checkFile(file, raw.String(), "the schema, a marking or the OpenAPI document changed"); msg != "" {
		problems = append(problems, "entitydocs: "+msg)
	}
	return problems, nil
}

func sortedMarkings(m map[string]Marking) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func ptr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func exposed(tb table, m Marking, ops map[string]operationJSON) (exposedJSON, []string) {
	entity := tb.Model
	if entity == "" {
		entity = tb.Name
	}
	e := exposedJSON{
		Entity: entity, Table: tb.Name, Marking: m.kind,
		Reason: ptr(m.reason), ProjectionOf: ptr(m.projectionOf), KnownGap: ptr(m.knownGap),
		BackedUp: !m.notBackedUp, BackupExcludedReason: ptr(m.backupExcludedReason),
		DTOs: []dtoJSON{}, Operations: []operationJSON{},
	}
	var problems []string
	switch {
	case m.kind == "":
		problems = append(problems, "the marking is empty; use Domain, Technical, Projection or KnownGap")
	case m.kind == "technical" && strings.TrimSpace(m.reason) == "":
		problems = append(problems, "a technical table needs a reason")
	case m.kind == "projection" && !projectionName.MatchString(m.projectionOf):
		problems = append(problems, fmt.Sprintf("a projection names <application>:<Entity>, not %q", m.projectionOf))
	case m.kind == "domain" && m.knownGap != "" && !workItem.MatchString(m.knownGap):
		problems = append(problems, fmt.Sprintf("a known gap names a work item, not %q", m.knownGap))
	case m.kind == "domain" && m.knownGap == "" && len(m.operations) == 0:
		problems = append(problems, "a domain table names the operations that hand it out; else it is Technical, a Projection or a KnownGap")
	}
	if m.notBackedUp && strings.TrimSpace(m.backupExcludedReason) == "" {
		problems = append(problems, "a NotBackedUp table needs a reason")
	}
	dtos := append([]string(nil), m.dtos...)
	sort.Strings(dtos)
	for _, d := range dtos {
		e.DTOs = append(e.DTOs, dtoJSON{Type: d, Kind: "declared"})
	}
	ids := append([]string(nil), m.operations...)
	sort.Strings(ids)
	for i, id := range ids {
		if i > 0 && ids[i-1] == id {
			continue
		}
		op, ok := ops[id]
		if !ok {
			problems = append(problems, fmt.Sprintf("the OpenAPI document has no operation %s", id))
			continue
		}
		e.Operations = append(e.Operations, op)
	}
	return e, problems
}

var httpMethods = []string{"get", "put", "post", "delete", "patch", "head", "options"}

// readOperations reads every operation of the OpenAPI document by its
// operationId, with the schema of its first 2xx JSON answer.
func readOperations(file string) (map[string]operationJSON, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("entitydocs: reading the OpenAPI document: %w", err)
	}
	var doc struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("entitydocs: %s is not YAML: %w", file, err)
	}
	type schema struct {
		Ref   string `yaml:"$ref"`
		Type  string `yaml:"type"`
		Items struct {
			Ref string `yaml:"$ref"`
		} `yaml:"items"`
	}
	type operation struct {
		OperationID string `yaml:"operationId"`
		Responses   map[string]struct {
			Content map[string]struct {
				Schema schema `yaml:"schema"`
			} `yaml:"content"`
		} `yaml:"responses"`
	}
	out := map[string]operationJSON{}
	for p, item := range doc.Paths {
		for _, method := range httpMethods {
			node, ok := item[method]
			if !ok {
				continue
			}
			var op operation
			if err := node.Decode(&op); err != nil {
				return nil, fmt.Errorf("entitydocs: %s %s: %w", method, p, err)
			}
			if op.OperationID == "" {
				continue
			}
			oj := operationJSON{OperationID: op.OperationID, Method: strings.ToUpper(method), Path: p, Cardinality: "single"}
			codes := make([]string, 0, len(op.Responses))
			for code := range op.Responses {
				codes = append(codes, code)
			}
			sort.Strings(codes)
			for _, code := range codes {
				if !strings.HasPrefix(code, "2") {
					continue
				}
				content := op.Responses[code].Content
				if len(content) == 0 {
					continue
				}
				types := make([]string, 0, len(content))
				for ct := range content {
					types = append(types, ct)
				}
				sort.Slice(types, func(i, j int) bool {
					return (types[i] == "application/json") || (types[j] != "application/json" && types[i] < types[j])
				})
				for _, ct := range types {
					s := content[ct].Schema
					ref := s.Ref
					if s.Type == "array" {
						ref, oj.Cardinality = s.Items.Ref, "list"
					}
					if ref != "" {
						name := ref[strings.LastIndex(ref, "/")+1:]
						kind := "schema"
						oj.DTO, oj.Kind = &name, &kind
					}
					break
				}
				break
			}
			out[op.OperationID] = oj
		}
	}
	return out, nil
}
