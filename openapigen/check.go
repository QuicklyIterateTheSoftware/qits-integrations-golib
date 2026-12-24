package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Where things are, in every repository.
const (
	document       = "docs/openapi.yml"
	generatedDir   = "internal/apigen"
	generatedFile  = generatedDir + "/openapi.gen.go"
	exceptionsFile = "openapigen.yaml"
)

func howToGenerate() string {
	return "run go run " + golib + "/openapigen generate and commit the result"
}

// exception is a route registered by hand, and why.
type exception struct {
	// Route is the pattern as the code registers it. File names a file whose
	// patterns the check cannot read, as they are no constants.
	Route  string `yaml:"route"`
	File   string `yaml:"file"`
	Reason string `yaml:"reason"`
	used   bool
}

func fresh(root string) ([]byte, *generator, error) {
	doc, err := os.ReadFile(filepath.Join(root, document))
	if err != nil {
		return nil, nil, fmt.Errorf("openapigen: %w", err)
	}
	code, g, err := generate(doc, filepath.Base(generatedDir))
	if err != nil {
		return nil, nil, fmt.Errorf("openapigen: %s: %w", document, err)
	}
	return code, g, nil
}

// write generates the code of root's document.
func write(root string) error {
	code, _, err := fresh(root)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(root, generatedDir), 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, generatedFile), code, 0o644)
}

// diff fails when the committed code is not what the document generates.
func diff(root string) error {
	_, err := compare(root)
	return err
}

func compare(root string) (*generator, error) {
	code, g, err := fresh(root)
	if err != nil {
		return nil, err
	}
	committed, err := os.ReadFile(filepath.Join(root, generatedFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return g, fmt.Errorf("openapigen: %s has no generated code (%s); %s", document, generatedFile, howToGenerate())
	case err != nil:
		return g, fmt.Errorf("openapigen: %w", err)
	case !bytes.Equal(committed, code):
		return g, fmt.Errorf("openapigen: %s is stale: it is not what %s generates; %s", generatedFile, document, howToGenerate())
	}
	return g, nil
}

// check is diff, and refuses an HTTP API beside the generated code. It needs
// no setup: a repository without a go.mod has nothing to check. leftOut is a
// file that names the repositories not to check, "" for none. Technical ids in
// answers it reports, see ids.go.
func check(root, leftOut string) error {
	exists := func(name string) bool { _, err := os.Stat(filepath.Join(root, name)); return err == nil }
	if !exists("go.mod") {
		return nil
	}
	if leftOut != "" {
		out, err := isLeftOut(root, leftOut)
		if err != nil || out {
			return err
		}
	}
	listed, err := readExceptions(root)
	if err != nil {
		return err
	}
	exceptions := listed.Routes
	g := &generator{}
	if exists(document) {
		// The rest says nothing about code that is not the document's.
		if g, err = compare(root); err != nil {
			return err
		}
	}
	// The generated types are closed to every package but their own.
	files, err := filepath.Glob(filepath.Join(root, generatedDir, "*"))
	if err != nil {
		return err
	}
	var found []error
	found = append(found, ids(root, technicalIDsFail, os.Stderr))
	refuse := func(msg string, args ...any) { found = append(found, fmt.Errorf("openapigen: "+msg, args...)) }
	for _, f := range files {
		if filepath.Base(f) != filepath.Base(generatedFile) || !exists(document) {
			refuse("%s/%s does not belong there: the package is generated only", generatedDir, filepath.Base(f))
		}
	}
	code, err := load(root, "./...")
	if err != nil {
		return err
	}
	seen, err := code.look(g.registers, g.required)
	if err != nil {
		return err
	}
	for _, l := range seen.literals {
		if l.whole {
			refuse("%s makes an empty %s.%s, of which %s requires fields; name %s, or say var where it is no answer", l.at, filepath.Base(generatedDir), l.name, document, strings.Join(l.missing, ", "))
			continue
		}
		refuse("%s makes %s.%s without %s, which %s requires; name each, a zero value too", l.at, filepath.Base(generatedDir), l.name, strings.Join(l.missing, ", "), document)
	}
	for _, r := range seen.routes {
		if r.pattern != "" && slices.Contains(g.patterns, r.pattern) {
			refuse("%s registers %s by hand, an operation of %s; the generated Register function does", r.at, r.pattern, document)
			continue
		}
		i := slices.IndexFunc(exceptions, func(e exception) bool {
			return r.pattern != "" && e.Route == r.pattern || r.pattern == "" && e.File == r.file
		})
		switch {
		case i >= 0:
			exceptions[i].used = true
		case r.pattern == "":
			refuse("%s registers routes by hand, their patterns no constants; make them operations of %s, or name the file in %s with a reason", r.at, document, exceptionsFile)
		default:
			refuse("%s registers %s by hand; make it an operation of %s, or name the route in %s with a reason", r.at, r.pattern, document, exceptionsFile)
		}
	}
	for _, name := range g.registers {
		if !seen.used[name] {
			refuse("nothing calls %s.%s, so the service does not serve these operations", filepath.Base(generatedDir), name)
		}
	}
	for _, e := range exceptions {
		if !e.used {
			refuse("%s excepts %s, which no code registers; remove it", exceptionsFile, e.Route+e.File)
		}
	}
	found = append(found, checkWords(code, listed.Words, os.Stderr))
	return errors.Join(found...)
}

// isLeftOut reports whether the file list, a map from repository to reason,
// names root's repository: the last part of its module path.
func isLeftOut(root, list string) (bool, error) {
	raw, err := os.ReadFile(list)
	if err != nil {
		return false, fmt.Errorf("openapigen: %w", err)
	}
	reasons := map[string]string{}
	if err := yaml.Unmarshal(raw, &reasons); err != nil {
		return false, fmt.Errorf("openapigen: %s: %w", list, err)
	}
	mod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return false, fmt.Errorf("openapigen: %w", err)
	}
	declared := regexp.MustCompile(`(?m)^module\s+"?([^\s"]+)`).FindSubmatch(mod)
	if declared == nil {
		return false, errors.New("openapigen: go.mod names no module")
	}
	repository := path.Base(string(declared[1]))
	reason, out := reasons[repository]
	if !out {
		return false, nil
	}
	if strings.TrimSpace(reason) == "" {
		return false, fmt.Errorf("openapigen: %s: %s is left out without a reason", list, repository)
	}
	fmt.Fprintf(os.Stderr, "openapigen: %s is not checked: %s\n", repository, reason)
	return true, nil
}

// exceptions is the file openapigen.yaml.
type exceptions struct {
	Routes       []exception     `yaml:"exceptions"`
	TechnicalIDs []idException   `yaml:"technicalIds"`
	Words        []wordException `yaml:"words"`
}

// wordException is a word that is written where an enum without it is read, and
// why it never gets there.
type wordException struct {
	Enum   string `yaml:"enum"`
	Word   string `yaml:"word"`
	Reason string `yaml:"reason"`
	used   bool
}

func readExceptions(root string) (c exceptions, err error) {
	raw, err := os.ReadFile(filepath.Join(root, exceptionsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, fmt.Errorf("openapigen: %w", err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("openapigen: %s: %w", exceptionsFile, err)
	}
	for _, e := range c.Routes {
		if (e.Route == "") == (e.File == "") || strings.TrimSpace(e.Reason) == "" {
			return c, fmt.Errorf("openapigen: %s: an exception needs a route or a file, and a reason: %q", exceptionsFile, e.Route+e.File)
		}
	}
	for _, e := range c.Words {
		if e.Enum == "" || e.Word == "" || strings.TrimSpace(e.Reason) == "" {
			return c, fmt.Errorf("openapigen: %s: a word needs its enum and a reason: %q", exceptionsFile, e.Word)
		}
	}
	for _, e := range c.TechnicalIDs {
		if e.Field == "" || strings.TrimSpace(e.Reason) == "" {
			return c, fmt.Errorf("openapigen: %s: a technical id needs its field and a reason: %q", exceptionsFile, e.Field)
		}
	}
	return c, nil
}
