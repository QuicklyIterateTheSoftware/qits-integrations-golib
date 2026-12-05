package entitydocs

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// sqlcConfigs are the file names sqlc reads, in its own order.
var sqlcConfigs = []string{"sqlc.yaml", "sqlc.yml", "sqlc.json"}

type sqlcConfig struct {
	SQL []struct {
		Schema stringList `yaml:"schema" json:"schema"`
		Gen    struct {
			Go struct {
				Out                  string `yaml:"out" json:"out"`
				OutputModelsFileName string `yaml:"output_models_file_name" json:"output_models_file_name"`
			} `yaml:"go" json:"go"`
		} `yaml:"gen" json:"gen"`
	} `yaml:"sql" json:"sql"`
}

// stringList is sqlc's schema: one path or a list of them.
type stringList []string

func (l *stringList) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*l = []string{n.Value}
		return nil
	}
	var many []string
	if err := n.Decode(&many); err != nil {
		return err
	}
	*l = many
	return nil
}

func (l *stringList) UnmarshalJSON(raw []byte) error {
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		*l = []string{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err != nil {
		return err
	}
	*l = many
	return nil
}

// structModel is one struct of sqlc's models file.
type structModel struct {
	name   string
	fields []string // normalised, in declaration order
}

type modelSet struct {
	pkg     string // import path of the models' package
	structs []structModel
}

var moduleLine = regexp.MustCompile(`(?m)^module\s+"?([^"\s]+)"?\s*$`)

// sqlcModels reads the models sqlc generates for the schema directory: the
// root's sqlc config names the schema, and its gen.go.out holds models.go.
func sqlcModels(root, schema string) (modelSet, string, error) {
	var cfg sqlcConfig
	found := ""
	for _, name := range sqlcConfigs {
		raw, err := os.ReadFile(filepath.Join(root, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return modelSet{}, "", fmt.Errorf("entitydocs: %w", err)
		}
		if strings.HasSuffix(name, ".json") {
			err = json.Unmarshal(raw, &cfg)
		} else {
			err = yaml.Unmarshal(raw, &cfg)
		}
		if err != nil {
			return modelSet{}, "", fmt.Errorf("entitydocs: %s does not parse: %w", name, err)
		}
		found = name
		break
	}
	if found == "" {
		return modelSet{}, "", fmt.Errorf("entitydocs: no sqlc config at the repository root; a Go service on Postgres generates its models with sqlc")
	}
	want := path.Clean(filepath.ToSlash(schema))
	for _, sql := range cfg.SQL {
		names := false
		for _, s := range sql.Schema {
			if path.Clean(filepath.ToSlash(s)) == want {
				names = true
			}
		}
		if !names {
			continue
		}
		out := sql.Gen.Go.Out
		if out == "" {
			return modelSet{}, "", fmt.Errorf("entitydocs: %s generates no Go for %s (gen.go.out)", found, schema)
		}
		file := orDefault(sql.Gen.Go.OutputModelsFileName, "models.go")
		set, err := readModels(root, out, file)
		if err != nil {
			return modelSet{}, "", err
		}
		return set, set.pkg, nil
	}
	return modelSet{}, "", fmt.Errorf("entitydocs: %s has no entry whose schema is %s", found, schema)
}

func readModels(root, out, file string) (modelSet, error) {
	raw, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return modelSet{}, fmt.Errorf("entitydocs: reading the root go.mod: %w", err)
	}
	m := moduleLine.FindSubmatch(raw)
	if m == nil {
		return modelSet{}, errors.New("entitydocs: the root go.mod has no module line")
	}
	set := modelSet{pkg: string(m[1]) + "/" + path.Clean(filepath.ToSlash(out))}
	src := filepath.Join(root, out, file)
	f, err := parser.ParseFile(token.NewFileSet(), src, nil, parser.SkipObjectResolution)
	if err != nil {
		return modelSet{}, fmt.Errorf("entitydocs: reading the sqlc models: %w", err)
	}
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			ts := spec.(*ast.TypeSpec)
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				continue
			}
			sm := structModel{name: ts.Name.Name}
			for _, field := range st.Fields.List {
				for _, n := range field.Names {
					sm.fields = append(sm.fields, normalise(n.Name))
				}
			}
			set.structs = append(set.structs, sm)
		}
	}
	return set, nil
}

// normalise drops case and underscores, so a column (repository_id) and the
// field sqlc makes of it (RepositoryID) compare equal.
func normalise(s string) string { return strings.ToLower(strings.ReplaceAll(s, "_", "")) }

// match is the model sqlc generated for the table: the struct whose fields
// are the table's columns, in order. Of several, the one named after the
// table. "" when none.
func (m modelSet) match(t table) string {
	var cols []string
	for _, c := range t.Columns {
		cols = append(cols, normalise(c.Name))
	}
	var candidates []string
	for _, s := range m.structs {
		if strings.Join(s.fields, ",") == strings.Join(cols, ",") {
			candidates = append(candidates, s.name)
		}
	}
	if len(candidates) == 1 {
		return m.pkg + "." + candidates[0]
	}
	name := normalise(t.Name)
	for _, c := range candidates {
		if n := normalise(c); n == name || strings.HasPrefix(name, n) {
			return m.pkg + "." + c
		}
	}
	return ""
}
