package workspacefill

import (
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
	// Keep safe.directory coverage even when the mirror belongs to another user.
	c.Env = append(append(os.Environ(), "GIT_TEST_ASSUME_DIFFERENT_OWNER=1", "QITS_FILL_ROOT="+n.root), env...)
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
	if out, code := n.fill("ws1", path); code != 0 || !strings.Contains(out, "attempt 2 of 5") {
		t.Errorf("exit %d: %s", code, out)
	}
	flaky("a b c d e")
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

// A repack that ends during a clone can leave it without history, and git says nothing.
func TestAMirrorThatRepacksMeanwhile(t *testing.T) {
	t.Parallel()
	n := estate(t)
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	body := "#!/bin/sh\n" + real + " \"$@\" || exit\ncase \"$*\" in clone*/a.git*) mkdir " + bin + "/once 2>/dev/null || exit 0\n" +
		"for f in " + n.bare("p1", "a") + "/objects/pack/*; do mv $f ${f%/*}/new-${f##*/}; done;; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	out, code := n.fill("ws1", "PATH="+bin+":"+os.Getenv("PATH"))
	if code != 0 || !strings.Contains(out, "/p1/a failed, attempt 1 of 5") || strings.Contains(out, "attempt 2") {
		t.Errorf("exit %d: %s", code, out)
	}
}

func TestOneBadRepositoryStopsNothing(t *testing.T) {
	t.Parallel()
	n := estate(t)
	// nodes has no commit, webui no objects, and one path of the wrapper looks like an option.
	if err := os.RemoveAll(n.bare("p2", "nodes")); err != nil {
		t.Fatal(err)
	}
	n.git("/", "init", "-q", "--bare", "-b", "main", n.bare("p2", "nodes"))
	work := t.TempDir()
	n.git("/", "clone", "-q", n.bare("p1", "wrapper"), work)
	n.git(work, "config", "-f", ".gitmodules", "submodule.odd.path", "-odd")
	n.git(work, "config", "-f", ".gitmodules", "submodule.odd.url", "../a.git")
	n.git(work, "update-index", "--add", "--cacheinfo", "160000,"+n.git(n.bare("p1", "a"), "rev-parse", "HEAD")+",-odd")
	n.git(work, "commit", "-qam", "odd")
	n.git(work, "push", "-q", "origin", "main")
	// Its commit is there, its file is not: the checkout fails.
	tree := n.git(n.bare("p1", "webui"), "rev-parse", "HEAD:file")
	pack, _ := filepath.Glob(n.bare("p1", "webui") + "/objects/pack/*.pack")
	data, err := os.ReadFile(pack[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{".pack", ".idx", ".rev"} {
		_ = os.Remove(strings.TrimSuffix(pack[0], ".pack") + f)
	}
	c := exec.Command("git", "-C", n.bare("p1", "webui"), "unpack-objects", "-q")
	c.Stdin = strings.NewReader(string(data))
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := os.Remove(filepath.Join(n.bare("p1", "webui"), "objects", tree[:2], tree[2:])); err != nil {
		t.Fatal(err)
	}

	out, code := n.fill("ws1")
	if code != 0 || !strings.Contains(out, "p2/nodes has no commit") || !strings.Contains(out, "p1/webui could not be linked") {
		t.Fatalf("exit %d: %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(n.root, "workspaces/ws1/base/qits/components/x/a/file")); err != nil {
		t.Error(err)
	}
}

func TestAWrapperWithoutSubmodules(t *testing.T) {
	t.Parallel()
	n := estate(t)
	work := t.TempDir()
	n.git("/", "clone", "-q", n.bare("p2", "nodes"), work)
	if err := os.WriteFile(filepath.Join(work, ".gitmodules"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	n.git(work, "add", "-A")
	n.git(work, "commit", "-qm", "no submodule is left")
	n.git(work, "push", "-q", "origin", "main")
	if out, code := n.fill("ws1"); code != 0 {
		t.Errorf("exit %d: %s", code, out)
	}
}

// Neither may count as a wrapper without a commit, or the workspace would come up empty.
func TestAMirrorThatIsNotWhole(t *testing.T) {
	t.Parallel()
	n := estate(t)
	n.git(n.bare("p2", "nodes"), "symbolic-ref", "HEAD", "refs/heads/gone")
	if out, code := n.fill("ws1"); code != NotInMirror {
		t.Errorf("a head that is not there: exit %d: %s", code, out)
	}
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	n.git(n.bare("p2", "nodes"), "symbolic-ref", "HEAD", "refs/heads/main")
	bin := t.TempDir()
	body := "#!/bin/sh\ncase \"$*\" in *nodes.git\\ rev-parse*) mv " + n.bare("p2", "nodes") + " " + bin + "/reset;; esac\nexec " + real + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, code := n.fill("ws2", "PATH="+bin+":"+os.Getenv("PATH")); code != NotInMirror {
		t.Errorf("a mirror that goes meanwhile: exit %d: %s", code, out)
	}
	for _, ws := range []string{"ws1", "ws2"} {
		if _, err := os.Stat(filepath.Join(n.root, "workspaces", ws)); !os.IsNotExist(err) {
			t.Errorf("%s looks filled: %v", ws, err)
		}
	}
}

func TestOtherFillings(t *testing.T) {
	t.Parallel()
	n := estate(t)
	workspaces := filepath.Join(n.root, "workspaces")
	if err := os.MkdirAll(filepath.Join(workspaces, ".ws9.part/base"), 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := os.Create(filepath.Join(workspaces, ".lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if out, code := n.fill("ws1", "QITS_FILL_WAIT=0"); code != Busy {
		t.Errorf("while another fills: exit %d: %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(workspaces, ".ws9.part")); err != nil {
		t.Errorf("the other's work is gone: %v", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if out, code := n.fill("ws1", "QITS_FILL_WAIT=0"); code != 0 {
		t.Errorf("exit %d: %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(workspaces, ".ws9.part")); !os.IsNotExist(err) {
		t.Errorf("what a killed filling left stays: %v", err)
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

func TestDefaultPaths(t *testing.T) {
	if Root != "/srv/qits/qits-workspaces/node-work" {
		t.Errorf("Root = %q", Root)
	}
	if Mirror != "/srv/qits/qits-workspaces/node-work/mirror/githost" {
		t.Errorf("Mirror = %q", Mirror)
	}
	if Workspaces != "/srv/qits/qits-workspaces/node-work/workspaces" {
		t.Errorf("Workspaces = %q", Workspaces)
	}
	if got := Directory("ws-1"); got != "/srv/qits/qits-workspaces/node-work/workspaces/ws-1" {
		t.Errorf("Directory = %q", got)
	}
	if !strings.Contains(script, "QITS_FILL_ROOT:-"+Root) {
		t.Errorf("fill.sh does not default QITS_FILL_ROOT to %s", Root)
	}
}

func TestNonRootFillAndCacheDirTag(t *testing.T) {
	t.Parallel()
	n := estate(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "chown"), []byte("#!/bin/sh\necho 'chown must not be called' >&2\nexit 99\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pathEnv := "PATH=" + bin + ":" + os.Getenv("PATH")

	out, code := n.fill("ws1", pathEnv)
	if code != 0 {
		t.Fatalf("non-root fill failed (exit %d): %s", code, out)
	}
	base := filepath.Join(n.root, "workspaces/ws1/base")
	gitDir := n.git(filepath.Join(base, "qits"), "rev-parse", "--absolute-git-dir")
	if inode(t, gitDir+"/objects/pack/*.pack") != inode(t, n.bare("p1", "wrapper")+"/objects/pack/*.pack") {
		t.Errorf("non-root fill copied pack instead of hard-linking")
	}

	tagPath := filepath.Join(n.root, "workspaces/CACHEDIR.TAG")
	tag, err := os.ReadFile(tagPath)
	if err != nil {
		t.Fatalf("CACHEDIR.TAG missing: %v", err)
	}
	const sig = "Signature: 8a477f597d28d172789f06886806bc55"
	if !strings.HasPrefix(string(tag), sig) {
		t.Errorf("CACHEDIR.TAG = %q, want prefix %q", string(tag), sig)
	}

	// An existing CACHEDIR.TAG is left untouched.
	custom := sig + "\n# existing\n"
	if err := os.WriteFile(tagPath, []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, code := n.fill("ws2", pathEnv); code != 0 {
		t.Fatalf("second non-root fill failed (exit %d): %s", code, out)
	}
	after, err := os.ReadFile(tagPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != custom {
		t.Errorf("existing CACHEDIR.TAG was overwritten: got %q, want %q", string(after), custom)
	}
}
