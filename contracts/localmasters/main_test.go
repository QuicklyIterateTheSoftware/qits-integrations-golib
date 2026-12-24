package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

const declared = "contracts:\n  application: qits-foo\n  golden-masters: { from: golden-masters/, packages: [go] }\n"

// checkouts are a consumer that prints a provider's index, and the provider.
func checkouts(t *testing.T) (consumer, provider, tmp string) {
	t.Helper()
	root := t.TempDir()
	consumer, provider, tmp = filepath.Join(root, "a consumer"), filepath.Join(root, "provider"), filepath.Join(root, "tmp")
	write(t, consumer+"/go.mod", "module qits.example.org/qits-bar-goservice\n\ngo 1.27.0\n")
	write(t, consumer+"/main.go", `package main

import goldenmasters "qits.example.org/qits-foo-golden-masters"

func main() {
	raw, err := goldenmasters.FS.ReadFile("golden-masters/index.json")
	if err != nil {
		panic(err)
	}
	print(string(raw))
}
`)
	write(t, provider+"/.config/qits/release.yml", declared)
	write(t, provider+"/golden-masters/index.json", "first")
	write(t, provider+"/golden-masters/_a-state/get.json", "{}")
	return consumer, provider, tmp
}

// The consumer requires no released module: the provider may never have had a
// release. Neither checkout is written to.
func TestAConsumerBuildsFromAnUnreleasedProvider(t *testing.T) {
	consumer, provider, tmp := checkouts(t)
	program := func(want string) string {
		t.Helper()
		var notes bytes.Buffer
		work, err := run(consumer, tmp, false, []string{"../provider"}, &notes)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(notes.String(), "go.mod does not require qits.example.org/qits-foo-golden-masters") {
			t.Errorf("no note that go.mod lacks the module:\n%s", &notes)
		}
		cmd := exec.Command("go", "run", ".")
		cmd.Dir = consumer
		cmd.Env = append(os.Environ(), "GOWORK="+work, "GOPROXY=off", "GOFLAGS=")
		if out, err := cmd.CombinedOutput(); err != nil || string(out) != want {
			t.Fatalf("%v, want %q:\n%s", err, want, out)
		}
		return work
	}
	before := program("first")
	write(t, provider+"/golden-masters/index.json", "second")
	if again := program("second"); again != before {
		t.Errorf("the go.work moved from %s to %s", before, again)
	}
	for dir, want := range map[string]int{consumer: 2, provider: 2} {
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != want {
			t.Errorf("%s holds %v (%v)", dir, entries, err)
		}
	}
}

func TestRequiredModuleNeedsNoNote(t *testing.T) {
	consumer, provider, tmp := checkouts(t)
	write(t, consumer+"/go.mod", "module qits.example.org/qits-bar-goservice\n\ngo 1.27.0\n\nrequire (\n\tqits.example.org/qits-foo-golden-masters v0.20261224.1\n)\n")
	var notes bytes.Buffer
	if _, err := run(filepath.Join(consumer), tmp, false, []string{provider}, &notes); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(notes.String(), "does not require") {
		t.Errorf("%s", &notes)
	}
}

func TestRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		change func(consumer, provider, tmp string)
		ci     bool
		args   []string
		want   string
	}{
		"in CI":             {ci: true, args: []string{"../provider"}, want: "released golden masters only"},
		"no checkout":       {want: "name the checkouts"},
		"no provider there": {args: []string{"../none"}, want: "no checkout of a provider"},
		"the same twice":    {args: []string{"../provider", "../provider"}, want: "two checkouts"},
		"no golden masters": {args: []string{"../provider"}, want: "declares no contracts.application", change: func(_, provider, _ string) {
			write(t, provider+"/.config/qits/release.yml", "contracts:\n  application: qits-foo\n")
		}},
		"nothing recorded": {args: []string{"../provider"}, want: "holds no golden masters", change: func(_, provider, _ string) {
			_ = os.Remove(provider + "/golden-masters/index.json")
		}},
		"temporary files in a checkout": {args: []string{"../provider"}, want: "set TMPDIR", change: func(_, _, tmp string) {
			write(t, tmp+"/.git", "gitdir: elsewhere")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			consumer, provider, tmp := checkouts(t)
			if c.change != nil {
				c.change(consumer, provider, tmp)
			}
			if _, err := run(consumer, tmp, c.ci, c.args, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v, want %q", err, c.want)
			}
		})
	}
}
