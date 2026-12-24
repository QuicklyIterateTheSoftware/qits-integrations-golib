// Command localmasters lets a consumer's tests build its pacts from golden
// masters that are not released yet (qits-5150). A release packs a provider's
// golden masters into a Go module; a checkout holds only the recordings, so no
// go.work and no replace can name it. This command makes that module from the
// checkout, beside a go.work that uses it, in the directory for temporary
// files: nothing is written into a repository.
//
// Run it in the consumer's checkout, with the providers' checkouts. It prints
// the path of the go.work, for GOWORK:
//
//	export GOWORK=$(go run qits.$QITS_DOMAIN/qits-integrations-golib/contracts/localmasters@latest ../qits-foo-goservice)
//
// The module is a copy: run the command again after the provider recorded
// again. The path stays the same for a consumer's checkout.
package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

func main() {
	cwd, err := os.Getwd()
	if err == nil {
		var work string
		if work, err = run(cwd, os.TempDir(), os.Getenv("QITS_CI_SHA") != "", os.Args[1:], os.Stderr); err == nil {
			fmt.Println(work)
			return
		}
	}
	fmt.Fprintln(os.Stderr, "localmasters:", err)
	os.Exit(1)
}

// run writes the workspace of the consumer cwd is in below tmp, with the
// golden masters of the checkouts, and returns the path of its go.work.
func run(cwd, tmp string, ci bool, checkouts []string, notes io.Writer) (string, error) {
	if ci {
		return "", errors.New("this is a CI step (QITS_CI_SHA is set), and CI uses released golden masters only")
	}
	if len(checkouts) == 0 {
		return "", errors.New("name the checkouts of the providers whose golden masters to use")
	}
	consumer, err := moduleRoot(cwd)
	if err != nil {
		return "", err
	}
	mod, err := os.ReadFile(filepath.Join(consumer, "go.mod"))
	if err != nil {
		return "", err
	}
	module, goVersion := moduleLine.FindSubmatch(mod), goLine.FindSubmatch(mod)
	if module == nil || goVersion == nil {
		return "", fmt.Errorf("%s/go.mod has no module or no go line", consumer)
	}
	domain, _, _ := strings.Cut(string(module[1]), "/")

	// All checkouts are read before anything is written.
	masters := map[string]string{} // the module's name to the recordings
	var names []string
	for _, checkout := range checkouts {
		if !filepath.IsAbs(checkout) {
			checkout = filepath.Join(cwd, checkout)
		}
		application, dir, err := recordings(checkout)
		if err != nil {
			return "", err
		}
		name := application + "-golden-masters"
		if masters[name] != "" {
			return "", fmt.Errorf("two checkouts hold the golden masters of %s: %s and %s", application, masters[name], dir)
		}
		masters[name] = dir
		names = append(names, name)
	}

	out := filepath.Join(tmp, "qits-local-masters", fmt.Sprintf("%x", sha256.Sum256([]byte(consumer)))[:12])
	if err := outsideGit(tmp); err != nil {
		return "", err
	}
	if err := os.RemoveAll(out); err != nil {
		return "", err
	}
	work := fmt.Sprintf("go %s\n\nuse %q\n", goVersion[1], consumer)
	for _, name := range names {
		path := domain + "/" + name
		dir := filepath.Join(out, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
		// What a release publishes (qits-release-service, internal/publish/contracts.go).
		for file, content := range map[string]string{
			"go.mod":           "module " + path + "\n\ngo 1.18\n",
			"goldenmasters.go": "package goldenmasters\n\nimport \"embed\"\n\n//go:embed all:golden-masters\nvar FS embed.FS\n",
		} {
			if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
				return "", err
			}
		}
		if err := os.CopyFS(filepath.Join(dir, "golden-masters"), os.DirFS(masters[name])); err != nil {
			return "", fmt.Errorf("copying %s: %w", masters[name], err)
		}
		work += fmt.Sprintf("use ./%s\n", name)
		fmt.Fprintf(notes, "localmasters: %s is %s\n", path, masters[name])
		if !regexp.MustCompile(`(?m)^\s*(require\s+)?` + regexp.QuoteMeta(path) + `\s`).Match(mod) {
			fmt.Fprintf(notes, "localmasters: %s/go.mod does not require %s: a release needs that, once the provider is released\n", consumer, path)
		}
	}
	file := filepath.Join(out, "go.work")
	return file, os.WriteFile(file, []byte(work), 0o644)
}

var (
	moduleLine  = regexp.MustCompile(`(?m)^module\s+"?([^"\s]+)"?`)
	goLine      = regexp.MustCompile(`(?m)^go\s+(\S+)`)
	application = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
)

// moduleRoot is the nearest directory from dir upwards that holds a go.mod.
func moduleRoot(dir string) (string, error) {
	for at := dir; ; at = filepath.Dir(at) {
		if _, err := os.Stat(filepath.Join(at, "go.mod")); err == nil {
			return at, nil
		}
		if at == filepath.Dir(at) {
			return "", fmt.Errorf("%s is in no Go module; run this in the consumer's checkout", dir)
		}
	}
}

// outsideGit refuses a directory in a checkout, where the go.work could be
// committed.
func outsideGit(dir string) error {
	for at := dir; ; at = filepath.Dir(at) {
		if _, err := os.Stat(filepath.Join(at, ".git")); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("the directory for temporary files, %s, is in the checkout %s; set TMPDIR to one outside", dir, at)
		}
		if at == filepath.Dir(at) {
			return nil
		}
	}
}

// recordings are the application a provider's checkout names its golden
// masters after, and the directory that holds them.
func recordings(checkout string) (name, dir string, err error) {
	config := filepath.Join(checkout, ".config", "qits", "release.yml")
	raw, err := os.ReadFile(config)
	if err != nil {
		return "", "", fmt.Errorf("%s is no checkout of a provider: %w", checkout, err)
	}
	var doc struct {
		Contracts struct {
			Application   string `yaml:"application"`
			GoldenMasters struct {
				From string `yaml:"from"`
			} `yaml:"golden-masters"`
		} `yaml:"contracts"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return "", "", fmt.Errorf("%s: %w", config, err)
	}
	c := doc.Contracts
	if !application.MatchString(c.Application) || !filepath.IsLocal(c.GoldenMasters.From) {
		return "", "", fmt.Errorf("%s declares no contracts.application with contracts.golden-masters.from", config)
	}
	dir = filepath.Join(checkout, c.GoldenMasters.From)
	if _, err := os.Stat(filepath.Join(dir, "index.json")); err != nil {
		return "", "", fmt.Errorf("%s holds no golden masters: %w", checkout, err)
	}
	return c.Application, dir, nil
}
