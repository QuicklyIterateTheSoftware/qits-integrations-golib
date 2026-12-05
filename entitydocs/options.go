package entitydocs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Default paths, relative to the repository root. They are the Java services'
// conventions, so release.yml declares the same entities: and database: keys.
const (
	DiagramDir   = "docs/database"
	ExposureFile = "docs/entities.json"
	OpenAPIFile  = "docs/openapi.yml"
	// ReleaseConfig is where contracts.application is read from.
	ReleaseConfig = ".config/qits/release.yml"
	// UpdateEnv set to true rewrites the files instead of comparing them, as
	// in the contracts package and the Java tooling.
	UpdateEnv = "QITS_GOLDEN_UPDATE"
)

// Options say what the checks generate and where.
type Options struct {
	// DSN is a Postgres the checks may create a schema in: pgtest.DSN(t).
	// Each check applies the migrations to an empty schema of its own and
	// drops it afterwards.
	DSN string
	// Units are the service's databases. Each is one diagram.
	Units []Unit
	// Tables marks every table of every unit for the exposure map, by table
	// name. CheckDiagrams does not read it.
	Tables map[string]Marking
	// Application names the map; contracts.application in release.yml when
	// empty.
	Application string
	// Dir is where the diagrams are, DiagramDir when empty.
	Dir string
	// File is the exposure map, ExposureFile when empty.
	File string
	// OpenAPI is the document the operations are read from, OpenAPIFile when
	// empty.
	OpenAPI string
	// Root is the repository root; the nearest directory above the test that
	// holds .git, else go.mod, when empty.
	Root string
}

// Unit is one database of the service.
type Unit struct {
	// Name is the database's name: the diagram's heading and file name.
	Name string
	// Schema is the directory of its V<NNNN>__<name>.sql migrations, relative
	// to the repository root. The sqlc config whose schema names the same
	// directory gives the models.
	Schema string
}

func (o Options) root() string {
	if o.Root != "" {
		return o.Root
	}
	return repositoryRoot(".")
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// updating reports whether UpdateEnv asks for a rewrite.
func updating() bool { return strings.EqualFold(os.Getenv(UpdateEnv), "true") }

// repositoryRoot is the nearest directory at or above dir that holds .git,
// else the nearest that holds go.mod, as contracts.RepositoryRoot finds it.
func repositoryRoot(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	modRoot := ""
	for d := abs; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		if modRoot == "" {
			if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
				modRoot = d
			}
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	if modRoot != "" {
		return modRoot
	}
	return abs
}

// application is o.Application, else contracts.application in release.yml.
func (o Options) application(root string) (string, error) {
	if o.Application != "" {
		return o.Application, nil
	}
	raw, err := os.ReadFile(filepath.Join(root, ReleaseConfig))
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("entitydocs: no %s, so no contracts.application names the map; set Options.Application", ReleaseConfig)
	}
	if err != nil {
		return "", fmt.Errorf("entitydocs: reading %s: %w", ReleaseConfig, err)
	}
	var doc struct {
		Contracts struct {
			Application string `yaml:"application"`
		} `yaml:"contracts"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("entitydocs: %s is not YAML: %w", ReleaseConfig, err)
	}
	if doc.Contracts.Application == "" {
		return "", fmt.Errorf("entitydocs: %s names no contracts.application; set Options.Application", ReleaseConfig)
	}
	return doc.Contracts.Application, nil
}

// checkFile compares actual with the committed file at path, or writes it when
// updating. It returns a failure text, or "" when the file is current.
func checkFile(path, actual, what string) string {
	if updating() {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err.Error()
		}
		if err := os.WriteFile(path, []byte(actual), 0o644); err != nil {
			return err.Error()
		}
		return ""
	}
	committed, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Sprintf("%s is missing: rerun with %s=true and commit it", path, UpdateEnv)
	}
	if err != nil {
		return err.Error()
	}
	if string(committed) != actual {
		return fmt.Sprintf("%s is stale (%s): rerun with %s=true and commit it", path, what, UpdateEnv)
	}
	return ""
}
