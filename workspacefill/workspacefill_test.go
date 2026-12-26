package workspacefill

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const gitBase = "https://githost.example/git"

type node struct {
	t    *testing.T
	root string
}

func (n node) git(dir string, args ...string) string {
	n.t.Helper()
	c := exec.Command("git", append([]string{"-C", dir, "-c", "protocol.file.allow=always", "-c", "user.name=t", "-c", "user.email=t@example.org"}, args...)...)
	c.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := c.CombinedOutput()
	if err != nil {
		n.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (n node) bare(project, name string) string {
	return filepath.Join(n.root, "mirror/githost", project, name+".git")
}

// repository makes a mirrored repository with one file and the submodules path -> name.
func (n node) repository(project, name string, submodules map[string]string) {
	n.t.Helper()
	bare, work := n.bare(project, name), filepath.Join(n.t.TempDir(), name)
	n.git("/", "init", "-q", "--bare", "-b", "main", bare)
	n.git("/", "init", "-q", "-b", "main", work)
	if err := os.WriteFile(filepath.Join(work, "file"), []byte(name), 0o644); err != nil {
		n.t.Fatal(err)
	}
	for path, sub := range submodules {
		n.git(work, "submodule", "add", "-q", "--name", sub, n.bare(project, sub), path)
		n.git(work, "config", "-f", ".gitmodules", "submodule."+sub+".url", "../"+sub+".git")
	}
	n.git(work, "add", "-A")
	n.git(work, "commit", "-qm", "one")
	n.git(work, "push", "-q", bare, "main")
	n.git(bare, "repack", "-qad")
}

// estate is a node whose mirror holds the project p1: wrapper -> a, service -> webui (nested).
func estate(t *testing.T) node {
	n := node{t, t.TempDir()}
	n.repository("p1", "a", nil)
	n.repository("p1", "webui", nil)
	n.repository("p1", "service", map[string]string{"src/webui": "webui"})
	n.repository("p1", "wrapper", map[string]string{"components/x/a": "a", "components/x/service": "service"})
	n.repository("p2", "nodes", nil)
	return n
}

var both = []Project{{"p1", "qits", "wrapper"}, {"p2", "nodes", "nodes"}}

func (n node) fill(workspace string, env ...string) (string, int) {
	n.t.Helper()
	argv, err := Command(workspace, gitBase, both)
	if err != nil {
		n.t.Fatal(err)
	}
	c := exec.Command(argv[0], argv[1:]...)
	c.Env = append(append(os.Environ(), "QITS_FILL_ROOT="+n.root, fmt.Sprintf("QITS_FILL_OWNER=%d:%d", os.Getuid(), os.Getgid())), env...)
	out, err := c.CombinedOutput()
	if err != nil && c.ProcessState == nil {
		n.t.Fatal(err)
	}
	return string(out), c.ProcessState.ExitCode()
}

func inode(t *testing.T, pattern string) uint64 {
	t.Helper()
	found, _ := filepath.Glob(pattern)
	if len(found) != 1 {
		t.Fatalf("%s: %v", pattern, found)
	}
	info, err := os.Stat(found[0])
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Ino
}

func TestAWorkspaceIsLinkedFromTheMirror(t *testing.T) {
	t.Parallel()
	n := estate(t)
	out, code := n.fill("ws1")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	base := filepath.Join(n.root, "workspaces/ws1/base")
	service := filepath.Join(base, "qits/components/x/service")
	for dir, name := range map[string]string{filepath.Join(base, "qits"): "p1/wrapper", filepath.Join(base, "nodes"): "p2/nodes",
		filepath.Join(base, "qits/components/x/a"): "p1/a", service: "p1/service", filepath.Join(service, "src/webui"): "p1/webui"} {
		if got := n.git(dir, "remote", "get-url", "origin"); got != gitBase+"/"+name {
			t.Errorf("%s: origin %s", dir, got)
		}
		if got := n.git(dir, "status", "--porcelain", "--ignore-submodules=none"); got != "" {
			t.Errorf("%s is not clean: %s", dir, got)
		}
		content, _ := os.ReadFile(filepath.Join(dir, "file"))
		if string(content) != filepath.Base(name) {
			t.Errorf("%s has file %q", dir, content)
		}
		git := n.git(dir, "rev-parse", "--absolute-git-dir")
		if strings.Contains(git, ".part") || !strings.HasPrefix(git, base) {
			t.Errorf("%s: git directory %s", dir, git)
		}
		if inode(t, git+"/objects/pack/*.pack") != inode(t, n.bare(filepath.Split(name))+"/objects/pack/*.pack") {
			t.Errorf("%s: the pack is a copy", dir)
		}
		if saved := n.git(dir, "config", "--local", "--list"); strings.Contains(saved, "protocol.") || strings.Contains(saved, n.root) {
			t.Errorf("%s keeps a setting of the filling: %s", dir, saved)
		}
	}
	status := n.git(filepath.Join(base, "qits"), "submodule", "status", "--recursive")
	for _, line := range strings.Split(status, "\n") {
		if strings.HasPrefix(line, "-") || strings.HasPrefix(line, "+") {
			t.Errorf("not at its gitlink: %s", line)
		}
	}
	if len(strings.Split(status, "\n")) != 3 {
		t.Errorf("submodules: %s", status)
	}

	// A second run leaves the work in it alone.
	if err := os.WriteFile(filepath.Join(base, "qits/file"), []byte("work"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, code := n.fill("ws1"); code != 0 || !strings.Contains(out, "already") {
		t.Errorf("exit %d: %s", code, out)
	}
	if content, _ := os.ReadFile(filepath.Join(base, "qits/file")); string(content) != "work" {
		t.Errorf("the work is gone: %s", content)
	}
}

func TestWhatTheMirrorLacks(t *testing.T) {
	t.Parallel()
	n := estate(t)
	if err := os.RemoveAll(n.bare("p1", "a")); err != nil {
		t.Fatal(err)
	}
	out, code := n.fill("ws1")
	if code != 0 || !strings.Contains(out, "left out") {
		t.Fatalf("a missing submodule stops nothing: exit %d: %s", code, out)
	}
	if err := os.RemoveAll(n.bare("p2", "nodes")); err != nil {
		t.Fatal(err)
	}
	if out, code := n.fill("ws2"); code != NotInMirror {
		t.Errorf("a missing wrapper: exit %d: %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(n.root, "workspaces/ws2")); !os.IsNotExist(err) {
		t.Errorf("a refused filling left a directory: %v", err)
	}
}

// git clone fails now and then while the mirror repacks.
func TestALinkingThatFailsIsRepeated(t *testing.T) {
	t.Parallel()
	n := estate(t)
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	flaky := func(times string) {
		body := "#!/bin/sh\nif [ \"$1\" = clone ]; then for f in " + times + "; do mkdir " + bin + "/failed$f 2>/dev/null && { echo 'fatal: failed to create link' >&2; exit 128; }; done; fi\nexec " + real + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(bin, "git"), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	path := "PATH=" + bin + ":" + os.Getenv("PATH")
	flaky("1 2")
	if out, code := n.fill("ws1", path); code != 0 || !strings.Contains(out, "attempt 2 of 3") {
		t.Errorf("exit %d: %s", code, out)
	}
	flaky("a b c")
	if out, code := n.fill("ws2", path); code == 0 || !strings.Contains(out, "failed to create link") {
		t.Errorf("exit %d: %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(n.root, "workspaces/ws2")); !os.IsNotExist(err) {
		t.Errorf("a broken filling looks finished: %v", err)
	}
	if out, code := n.fill("ws2"); code != 0 {
		t.Errorf("what broke off is in the way: exit %d: %s", code, out)
	}
}

func TestCommandRefuses(t *testing.T) {
	for name, call := range map[string]func() ([]string, error){
		"a workspace that leaves the directory": func() ([]string, error) { return Command("../x", gitBase, both) },
		"a slug that leaves the directory":      func() ([]string, error) { return Command("1", gitBase, []Project{{"p1", "..", "w"}}) },
		"no project":                            func() ([]string, error) { return Command("1", gitBase, nil) },
		"a slug twice":                          func() ([]string, error) { return Command("1", gitBase, []Project{both[0], both[0]}) },
		"a base that is no URL":                 func() ([]string, error) { return Command("1", "--upload-pack=x", both) },
	} {
		if argv, err := call(); err == nil {
			t.Errorf("%s: %v", name, argv)
		}
	}
}
