package entitydocs

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func wantErr(t *testing.T, err error, part string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), part) {
		t.Errorf("error %v, want one that says %q", err, part)
	}
}

// The exported checks pass on a repository whose files are current.
func TestChecksPassOnCurrentFiles(t *testing.T) {
	o := fixture(t)
	o.Tables["thing"] = o.Tables["thing"].Through(&fixtureDTO{}, []int{})
	t.Setenv(UpdateEnv, "true")
	if _, err := diagrams(o); err != nil {
		t.Fatal(err)
	}
	if _, err := exposure(o); err != nil {
		t.Fatal(err)
	}
	t.Setenv(UpdateEnv, "")
	CheckDiagrams(t, o)
	CheckExposure(t, o)

	m := read(t, filepath.Join(o.Root, ExposureFile))
	pkg := reflect.TypeOf(fixtureDTO{}).PkgPath()
	// A pointer names its element type; a type without a name prints as %T.
	if strings.Count(m, `"type": "`+pkg+`.fixtureDTO"`) != 2 || !strings.Contains(m, `"type": "[]int"`) {
		t.Fatalf("dtos in the map:\n%s", m)
	}
}

func TestOptionsDefaultsAndOverrides(t *testing.T) {
	o := fixture(t)
	o.Dir, o.File, o.OpenAPI = "docs/er", "docs/map.json", "api/openapi.yaml"
	o.Application = "qits-other"
	if err := os.Rename(filepath.Join(o.Root, OpenAPIFile), filepath.Join(o.Root, "api-openapi.yaml")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, o.Root, map[string]string{"api/openapi.yaml": read(t, filepath.Join(o.Root, "api-openapi.yaml")), "docs/er/keep.txt": ""})
	t.Setenv(UpdateEnv, "true")
	if p, err := diagrams(o); err != nil || len(p) != 0 {
		t.Fatalf("%v %q", err, p)
	}
	if p, err := exposure(o); err != nil || len(p) != 0 {
		t.Fatalf("%v %q", err, p)
	}
	read(t, filepath.Join(o.Root, "docs/er/things.md"))
	if m := read(t, filepath.Join(o.Root, "docs/map.json")); !strings.Contains(m, `"application": "qits-other"`) {
		t.Fatalf("map:\n%s", m)
	}
}

func TestRepositoryRoot(t *testing.T) {
	// From the test's own directory: this library's checkout.
	root := (Options{}).root()
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("root %s has no go.mod: %v", root, err)
	}
	if wd, _ := os.Getwd(); filepath.Dir(wd) != root {
		t.Fatalf("root %s is not the parent of %s", root, wd)
	}

	base := t.TempDir()
	writeFiles(t, base, map[string]string{"repo/.git/HEAD": "", "repo/svc/go.mod": "module x\n", "repo/svc/a/b/.keep": "", "loose/go.mod": "module y\n", "loose/c/.keep": ""})
	// What lies above the temporary directory decides the last two cases.
	above := func(name string) string {
		for d := filepath.Dir(base); ; d = filepath.Dir(d) {
			if _, err := os.Stat(filepath.Join(d, name)); err == nil {
				return d
			}
			if filepath.Dir(d) == d {
				return ""
			}
		}
	}
	loose, none := filepath.Join(base, "loose"), base
	if git := above(".git"); git != "" {
		loose, none = git, git
	} else if mod := above("go.mod"); mod != "" {
		none = mod
	}
	cases := map[string]string{
		"repo/svc/a/b": filepath.Join(base, "repo"),
		"loose/c":      loose,
		"":             none,
	}
	for dir, want := range cases {
		if got := repositoryRoot(filepath.Join(base, dir)); got != want {
			t.Errorf("repositoryRoot(%s) = %s, want %s", dir, got, want)
		}
	}

	// A working directory that is gone has no absolute path.
	gone := filepath.Join(base, "gone")
	if err := os.Mkdir(gone, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(gone)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWD", "")
	if got := repositoryRoot("."); got != "." {
		t.Fatalf("repositoryRoot in a removed directory = %s", got)
	}
}

func TestApplicationFailures(t *testing.T) {
	root := t.TempDir()
	cfg := filepath.Join(root, ReleaseConfig)
	if err := os.MkdirAll(cfg, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := (Options{}).application(root)
	wantErr(t, err, "entitydocs: reading .config/qits/release.yml")

	os.Remove(cfg)
	writeFiles(t, root, map[string]string{ReleaseConfig: "contracts: [\n"})
	_, err = (Options{}).application(root)
	wantErr(t, err, "is not YAML")

	writeFiles(t, root, map[string]string{ReleaseConfig: "contracts:\n  other: x\n"})
	_, err = (Options{}).application(root)
	wantErr(t, err, "names no contracts.application")
}

func TestCheckFileFailures(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a-file")
	writeFiles(t, dir, map[string]string{"a-file": "x"})

	t.Setenv(UpdateEnv, "true")
	if msg := checkFile(filepath.Join(file, "sub", "x.md"), "y", "w"); msg == "" {
		t.Error("a folder under a file was made")
	}
	if msg := checkFile(dir, "y", "w"); msg == "" {
		t.Error("a folder was written as a file")
	}
	t.Setenv(UpdateEnv, "")
	if msg := checkFile(dir, "y", "w"); msg == "" || strings.Contains(msg, "missing") {
		t.Errorf("reading a folder: %q", msg)
	}
	if msg := checkFile(file, "x", "w"); msg != "" {
		t.Errorf("a current file: %q", msg)
	}
}

func TestDiagramsFailures(t *testing.T) {
	_, err := diagrams(Options{})
	wantErr(t, err, "no units")
	_, err = exposure(Options{})
	wantErr(t, err, "no units")

	o := fixture(t)
	o.Units = append(o.Units, o.Units[0])
	_, err = diagrams(o)
	wantErr(t, err, "two units are named things")

	o = fixture(t)
	o.Units[0].Name = ""
	_, err = diagrams(o)
	wantErr(t, err, "a unit needs a name and a schema directory")

	o = fixture(t)
	o.Dir = "docs/none"
	_, err = diagrams(o)
	wantErr(t, err, "docs/none")

	// A generated-looking file that cannot be read.
	o = fixture(t)
	if err := os.Symlink(filepath.Join(o.Root, "nowhere"), filepath.Join(o.Root, DiagramDir, "broken.md")); err != nil {
		t.Fatal(err)
	}
	_, err = diagrams(o)
	wantErr(t, err, "broken.md")
}

func TestExposureFailures(t *testing.T) {
	o := fixture(t)
	o.Application = ""
	os.Remove(filepath.Join(o.Root, ReleaseConfig))
	_, err := exposure(o)
	wantErr(t, err, "no .config/qits/release.yml")

	o = fixture(t)
	o.OpenAPI = "docs/missing.yml"
	_, err = exposure(o)
	wantErr(t, err, "reading the OpenAPI document")

	o = fixture(t)
	o.DSN = ""
	_, err = exposure(o)
	wantErr(t, err, "no DSN")

	// Two units with the same table: the markings could not tell them apart.
	o = fixture(t)
	o.Units = append(o.Units, Unit{Name: "copy", Schema: "migrations"})
	_, err = exposure(o)
	wantErr(t, err, "two units have a table")
}

// Two tables of the same model sort by table name.
func TestExposureSortsTablesOfOneModel(t *testing.T) {
	o := fixture(t)
	writeFiles(t, o.Root, map[string]string{"migrations/V0003__copy.sql": "create table a_project (project_id varchar(64) primary key, slug varchar(255) not null);\n"})
	o.Tables["a_project"] = Technical("a copy")
	t.Setenv(UpdateEnv, "true")
	if p, err := exposure(o); err != nil || len(p) != 0 {
		t.Fatalf("%v %q", err, p)
	}
	m := read(t, filepath.Join(o.Root, ExposureFile))
	first, second := strings.Index(m, `"table": "a_project"`), strings.Index(m, `"table": "project"`)
	if first < 0 || second < first {
		t.Fatalf("order:\n%s", m)
	}
}

func TestExposedMarkingRules(t *testing.T) {
	_, problems := exposed(table{Name: "t"}, Marking{}, nil)
	if len(problems) != 1 || !strings.Contains(problems[0], "the marking is empty") {
		t.Fatalf("%q", problems)
	}
	ops := map[string]operationJSON{"getT": {OperationID: "getT"}}
	e, problems := exposed(table{Name: "t"}, Domain("getT", "getT"), ops)
	if len(problems) != 0 || len(e.Operations) != 1 {
		t.Fatalf("a repeated operation: %q %+v", problems, e.Operations)
	}
}

func TestReadOperations(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "openapi.yml")
	writeFiles(t, dir, map[string]string{"openapi.yml": `paths:
  /a:
    get:
      responses:
        "200":
          description: no operationId, so not read
    post:
      operationId: createA
      responses:
        "100":
          content:
            application/json:
              schema:
                $ref: "#/components/schemas/Continue"
        "201":
          description: no content
        "202":
          content:
            text/plain:
              schema:
                $ref: "#/components/schemas/Text"
            application/xml:
              schema:
                $ref: "#/components/schemas/Xml"
            application/json:
              schema:
                $ref: "#/components/schemas/A"
  /b:
    put:
      operationId: putB
      responses:
        "200":
          content:
            text/plain:
              schema:
                type: string
            application/xml:
              schema:
                $ref: "#/components/schemas/Xml"
`})
	ops, err := readOperations(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 2 {
		t.Fatalf("%+v", ops)
	}
	// The first 2xx with content answers; JSON first, else by name.
	if a := ops["createA"]; a.DTO == nil || *a.DTO != "A" || a.Method != "POST" || a.Cardinality != "single" {
		t.Errorf("createA: %+v", a)
	}
	if b := ops["putB"]; b.DTO == nil || *b.DTO != "Xml" {
		t.Errorf("putB: %+v", b)
	}

	writeFiles(t, dir, map[string]string{"openapi.yml": "paths: [\n"})
	_, err = readOperations(file)
	wantErr(t, err, "is not YAML")

	writeFiles(t, dir, map[string]string{"openapi.yml": "paths:\n  /a:\n    get:\n      operationId: {x: 1}\n"})
	_, err = readOperations(file)
	wantErr(t, err, "entitydocs: get /a")
}

func TestTypeNames(t *testing.T) {
	want := map[string]string{
		"int2": "smallint", "int4": "integer", "int8": "bigint", "float4": "real",
		"float8": "double", "bool": "boolean", "bpchar": "char", "_int4": "integer[]",
		"__text": "text[][]", "uuid": "uuid",
	}
	for in, w := range want {
		if got := typeName(in); got != w {
			t.Errorf("typeName(%s) = %s, want %s", in, got, w)
		}
	}
	if _, ok := (table{}).column("none"); ok {
		t.Error("a table without columns has one")
	}
}

// A unit of one table, with keys to sort: a diagram says "1 table".
func TestDiagramOfOneTable(t *testing.T) {
	tables := []table{{
		Name:       "edge",
		Columns:    []column{{Name: "a", Type: "integer"}, {Name: "b", Type: "integer"}, {Name: "c", Type: "integer"}},
		PrimaryKey: []string{"a"},
		Foreign: []foreignKey{
			{Columns: []string{"c"}, References: "node"},
			{Columns: []string{"b"}, References: "node"},
			{Columns: []string{"a"}, References: "box"},
		},
	}}
	got := renderDiagram(Unit{Name: "u", Schema: "m"}, "p", tables)
	if !strings.Contains(got, "· 1 table\n") {
		t.Errorf("noun:\n%s", got)
	}
	rel := got[strings.Index(got, "  edge }"):]
	want := "  edge }o--|| box : \"a\"\n  edge }o--|| node : \"b\"\n  edge }o--|| node : \"c\"\n```\n"
	if rel != want {
		t.Errorf("relations:\n%s\nwant:\n%s", rel, want)
	}
}

func TestUnitTablesFailures(t *testing.T) {
	ctx := context.Background()
	dsn := DSN(t)
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"go.mod":                 "module example.test/x\n",
		"sqlc.yaml":              "sql:\n  - schema: m\n    gen:\n      go:\n        out: store\n",
		"store/models.go":        "package store\n",
		"m/V0001__bad.sql":       "create table t (id int); select * from nowhere;\n",
		"empty/README.md":        "",
		"dangling/.keep":         "",
		"nomodels/V0001__ok.sql": "create table t (id int);\n",
	})
	if err := os.Symlink(filepath.Join(root, "nowhere"), filepath.Join(root, "dangling", "V0001__x.sql")); err != nil {
		t.Fatal(err)
	}

	_, _, err := unitTables(ctx, dsn, root, Unit{Name: "u", Schema: "missing"})
	wantErr(t, err, "reading the migrations")
	_, _, err = unitTables(ctx, dsn, root, Unit{Name: "u", Schema: "empty"})
	wantErr(t, err, "holds no V<NNNN>__<name>.sql migration")
	_, _, err = unitTables(ctx, dsn, root, Unit{Name: "u", Schema: "dangling"})
	wantErr(t, err, "V0001__x.sql")
	_, _, err = unitTables(ctx, dsn, root, Unit{Name: "u", Schema: "nomodels"})
	wantErr(t, err, "has no entry whose schema is nomodels")
	_, _, err = unitTables(ctx, dsn, root, Unit{Name: "u", Schema: "m"})
	wantErr(t, err, "entitydocs: unit u: V0001__bad.sql failed")
}

// roleDSN is dsn for a new role, made with the given options; grant lets it
// create schemas in dsn's database. Roles are cluster-wide and the server is
// shared with other test processes, so the name carries this process's.
func roleDSN(t *testing.T, dsn, role, options string, grant bool) string {
	t.Helper()
	role += "_" + pgtestProc
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "create role "+role+" login password 'pw' "+options); err != nil {
		t.Fatal(err)
	}
	database := pgx.Identifier{conn.Config().Database}.Sanitize()
	if grant {
		if _, err := conn.Exec(ctx, "grant create on database "+database+" to "+role); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		c, err := pgx.Connect(context.Background(), dsn)
		if err != nil {
			return
		}
		defer c.Close(context.Background())
		_, _ = c.Exec(context.Background(), "revoke create on database "+database+" from "+role)
		_, _ = c.Exec(context.Background(), "drop role "+role)
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, "pw")
	return u.String()
}

func TestApplyAndReadFailures(t *testing.T) {
	ctx := context.Background()
	dsn := DSN(t)
	ok := []script{{"V0001__a.sql", "create table a (id int);"}}

	_, err := applyAndRead(ctx, "postgres://u:secret@db:notaport/x", ok)
	if err == nil || !strings.HasPrefix(err.Error(), "connecting: ") || strings.Contains(err.Error(), "secret") {
		t.Errorf("a bad DSN: %v", err)
	}

	u, _ := url.Parse(dsn)
	u.User = url.UserPassword("postgres", "wrong")
	_, err = applyAndRead(ctx, u.String(), ok)
	wantErr(t, err, "connecting: ")

	// A role that may not create a schema.
	_, err = applyAndRead(ctx, roleDSN(t, dsn, "entitydocs_nocreate", "", false), ok)
	wantErr(t, err, "permission denied")

	// A role with one connection: the second, the one the scripts run on, is refused.
	_, err = applyAndRead(ctx, roleDSN(t, dsn, "entitydocs_oneconn", "connection limit 1", true), ok)
	wantErr(t, err, "connecting: ")

	// A deferred foreign key fails the commit.
	_, err = applyAndRead(ctx, dsn, []script{{"V0001__a.sql",
		"create table p (id int primary key); create table c (p int references p deferrable initially deferred); insert into c values (1);"}})
	wantErr(t, err, "violates foreign key constraint")
}

func TestSqlcConfigs(t *testing.T) {
	models := "package store\n\ntype Kind string\n\ntype (\n\tThing struct {\n\t\tID int64\n\t}\n)\n\nfunc f() {}\n"
	cases := []struct {
		name  string
		files map[string]string
		want  string // "" for success
	}{
		{"yaml list", map[string]string{"sqlc.yml": "sql:\n  - schema: [other, m/]\n    gen:\n      go:\n        out: store\n        output_models_file_name: db.go\n", "store/db.go": models}, ""},
		{"json one", map[string]string{"sqlc.json": `{"sql": [{"schema": "m", "gen": {"go": {"out": "store"}}}]}`, "store/models.go": models}, ""},
		{"json list", map[string]string{"sqlc.json": `{"sql": [{"schema": ["m"], "gen": {"go": {"out": "store"}}}]}`, "store/models.go": models}, ""},
		{"json bad schema", map[string]string{"sqlc.json": `{"sql": [{"schema": 1}]}`}, "sqlc.json does not parse"},
		{"yaml bad schema", map[string]string{"sqlc.yaml": "sql:\n  - schema: {a: 1}\n"}, "sqlc.yaml does not parse"},
		{"no config", map[string]string{}, "no sqlc config at the repository root"},
		{"no go", map[string]string{"sqlc.yaml": "sql:\n  - schema: m\n"}, "sqlc.yaml generates no Go for m"},
		{"no go.mod", map[string]string{"sqlc.yaml": "sql:\n  - schema: m\n    gen:\n      go:\n        out: store\n"}, "reading the root go.mod"},
		{"no module line", map[string]string{"go.mod": "go 1.27\n", "sqlc.yaml": "sql:\n  - schema: m\n    gen:\n      go:\n        out: store\n"}, "no module line"},
		{"no models", map[string]string{"sqlc.yaml": "sql:\n  - schema: m\n    gen:\n      go:\n        out: store\n"}, "reading the sqlc models"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			files := map[string]string{"go.mod": "module \"example.test/x\"\n"}
			if c.name == "no go.mod" {
				files = map[string]string{}
			}
			for k, v := range c.files {
				files[k] = v
			}
			writeFiles(t, root, files)
			set, pkg, err := sqlcModels(root, "m")
			if c.want != "" {
				wantErr(t, err, c.want)
				return
			}
			if err != nil || pkg != "example.test/x/store" || len(set.structs) != 1 || set.structs[0].name != "Thing" || set.structs[0].fields[0] != "id" {
				t.Fatalf("%+v %s %v", set, pkg, err)
			}
		})
	}

	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sqlc.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err := sqlcModels(root, "m")
	wantErr(t, err, "entitydocs: ")
}

// Of several structs with the table's columns, the one named after the table.
func TestMatchPrefersTheTablesName(t *testing.T) {
	set := modelSet{pkg: "p", structs: []structModel{
		{name: "ListThingsRow", fields: []string{"id"}},
		{name: "Thing", fields: []string{"id"}},
		{name: "Other", fields: []string{"x"}},
	}}
	tb := func(name string) table { return table{Name: name, Columns: []column{{Name: "id"}}} }
	for name, want := range map[string]string{"thing": "p.Thing", "things": "p.Thing", "gadget": ""} {
		if got := set.match(tb(name)); got != want {
			t.Errorf("match(%s) = %q, want %q", name, got, want)
		}
	}
}
