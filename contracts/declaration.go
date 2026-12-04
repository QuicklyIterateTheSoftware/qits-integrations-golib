package contracts

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// ReleaseConfig is where a repository declares its contracts, relative to the
// repository root. qits-ci reads the same section (CiContracts in
// qits-ci-service) and publishes what it names.
const ReleaseConfig = ".config/qits/release.yml"

// Declaration is the contracts section of .config/qits/release.yml, as far as
// the Go tooling needs it.
type Declaration struct {
	// Repository is this repository's name: the last element of the root
	// go.mod's module path. It names this repository's consumer pacts.
	Repository string
	// Application is contracts.application: the golden masters' owner.
	Application string
	// Provider is contracts.provider, or Repository when that is not set: the
	// name the consumers' pacts give this provider.
	Provider string
	// ProviderDeclared is true when contracts.provider is set, which is how a
	// repository says it is a pact provider.
	ProviderDeclared bool
	// GoldenMasters is contracts.golden-masters.from, "" when not declared.
	GoldenMasters string
	// Pacts are the providers named under contracts.pacts.
	Pacts []string
}

// ReadDeclaration reads the contracts section of the repository at root. A
// repository with no release.yml, or one without a contracts section, has an
// empty declaration with only Repository and Provider set.
func ReadDeclaration(root string) (Declaration, error) {
	repo, err := moduleRepository(root)
	if err != nil {
		return Declaration{}, err
	}
	d := Declaration{Repository: repo, Provider: repo}
	raw, err := os.ReadFile(filepath.Join(root, ReleaseConfig))
	if errors.Is(err, fs.ErrNotExist) {
		return d, nil
	}
	if err != nil {
		return Declaration{}, fmt.Errorf("contracts: reading %s: %w", ReleaseConfig, err)
	}
	var doc struct {
		Contracts struct {
			Application   string `yaml:"application"`
			Provider      string `yaml:"provider"`
			GoldenMasters struct {
				From string `yaml:"from"`
			} `yaml:"golden-masters"`
			Pacts yaml.Node `yaml:"pacts"`
		} `yaml:"contracts"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return Declaration{}, fmt.Errorf("contracts: %s is not YAML: %w", ReleaseConfig, err)
	}
	c := doc.Contracts
	d.Application = c.Application
	d.GoldenMasters = strings.TrimSuffix(c.GoldenMasters.From, "/")
	if c.Provider != "" {
		if !repositoryName.MatchString(c.Provider) {
			return Declaration{}, fmt.Errorf("contracts: %s names contracts.provider %q, which is not a repository name", ReleaseConfig, c.Provider)
		}
		d.Provider, d.ProviderDeclared = c.Provider, true
	}
	if c.Pacts.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(c.Pacts.Content); i += 2 {
			d.Pacts = append(d.Pacts, c.Pacts.Content[i].Value)
		}
	}
	return d, nil
}

var repositoryName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

var moduleLine = regexp.MustCompile(`(?m)^module\s+"?([^"\s]+)"?\s*$`)

// moduleRepository is the last element of root's go.mod module path, which is
// the repository name on the platform (qits.<domain>/<repository>).
func moduleRepository(root string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", fmt.Errorf("contracts: reading the root go.mod: %w", err)
	}
	m := moduleLine.FindSubmatch(raw)
	if m == nil {
		return "", errors.New("contracts: the root go.mod has no module line")
	}
	path := string(m[1])
	return path[strings.LastIndex(path, "/")+1:], nil
}

// moduleRoot is the nearest directory at or above dir that holds go.mod.
func moduleRoot(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	for d := abs; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d
		}
		if filepath.Dir(d) == d {
			return abs
		}
	}
}
