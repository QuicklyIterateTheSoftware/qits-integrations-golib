package workspacefill

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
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
	if Releases != "/srv/qits/qits-workspaces/node-work/releases" {
		t.Errorf("Releases = %q", Releases)
	}
	if got := Directory("ws-1"); got != "/srv/qits/qits-workspaces/node-work/workspaces/ws-1" {
		t.Errorf("Directory = %q", got)
	}
	if got := ReleaseDirectory("rel-foo-rr-1"); got != "/srv/qits/qits-workspaces/node-work/releases/rel-foo-rr-1" {
		t.Errorf("ReleaseDirectory = %q", got)
	}
	if !strings.Contains(script, "QITS_FILL_ROOT:-"+Root) {
		t.Errorf("fill.sh does not default QITS_FILL_ROOT to %s", Root)
	}
	if !strings.Contains(BareScript(), "QITS_FILL_ROOT:-"+Root) {
		t.Errorf("bare.sh does not default QITS_FILL_ROOT to %s", Root)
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

func (n node) bareLink(project, repo, dest, owner string, env ...string) (string, int) {
	n.t.Helper()
	argv, err := BareCommand(project, repo, dest, owner)
	if err != nil {
		n.t.Fatal(err)
	}
	return n.runBareArgv(argv, "", env...)
}

func (n node) runBareArgv(argv []string, dir string, env ...string) (string, int) {
	n.t.Helper()
	c := exec.Command(argv[0], argv[1:]...)
	if dir != "" {
		c.Dir = dir
	}
	c.Env = append(append(os.Environ(), "GIT_TEST_ASSUME_DIFFERENT_OWNER=1", "QITS_FILL_ROOT="+n.root), env...)
	out, err := c.CombinedOutput()
	if err != nil && c.ProcessState == nil {
		n.t.Fatal(err)
	}
	return string(out), c.ProcessState.ExitCode()
}

type fileSnapshot struct {
	sha256 string
	uid    uint32
	gid    uint32
	mode   fs.FileMode
	mtime  time.Time
}

func snapshotDir(t *testing.T, root string) map[string]fileSnapshot {
	t.Helper()
	out := map[string]fileSnapshot{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		st := info.Sys().(*syscall.Stat_t)
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out[rel] = fileSnapshot{
			sha256: hex.EncodeToString(sum[:]),
			uid:    st.Uid,
			gid:    st.Gid,
			mode:   info.Mode(),
			mtime:  info.ModTime(),
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestBareLinkFromMirror(t *testing.T) {
	t.Parallel()
	n := estate(t)
	tmp := t.TempDir()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "chown"), []byte("#!/bin/sh\necho 'chown must not be called' >&2\nexit 99\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(n.root, "releases", "rel-a-rr-1", "git")
	out, code := n.bareLink("p1", "a", dest, "", "TMPDIR="+tmp, "PATH="+bin+":"+os.Getenv("PATH"))
	if code != 0 {
		t.Fatalf("bareLink failed (exit %d): %s", code, out)
	}

	// Temporary GIT_CONFIG_GLOBAL must be cleaned up on exit.
	leftovers, err := filepath.Glob(filepath.Join(tmp, "qits-bare-gitconfig.*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Errorf("temporary gitconfig left behind: %v", leftovers)
	}

	// Every packfile in the mirror must be hardlinked (exact inode, nlink >= 2).
	mirrorPacks, err := filepath.Glob(filepath.Join(n.bare("p1", "a"), "objects/pack/*"))
	if err != nil || len(mirrorPacks) == 0 {
		t.Fatalf("mirror packs: %v (%v)", mirrorPacks, err)
	}
	for _, mp := range mirrorPacks {
		dp := filepath.Join(dest, "objects/pack", filepath.Base(mp))
		mInfo, err := os.Stat(mp)
		if err != nil {
			t.Fatal(err)
		}
		dInfo, err := os.Stat(dp)
		if err != nil {
			t.Fatalf("linked pack missing %s: %v", dp, err)
		}
		mSt, dSt := mInfo.Sys().(*syscall.Stat_t), dInfo.Sys().(*syscall.Stat_t)
		if mSt.Ino != dSt.Ino {
			t.Errorf("%s copied instead of hardlinked: mirror ino %d != dest ino %d", filepath.Base(mp), mSt.Ino, dSt.Ino)
		}
		if dSt.Nlink < 2 {
			t.Errorf("%s expected nlink >= 2, got %d", filepath.Base(mp), dSt.Nlink)
		}
	}

	// No alternates, no remote.origin, gc.auto=0, maintenance.auto=false, and git fsck passes.
	if _, err := os.Stat(filepath.Join(dest, "objects/info/alternates")); !os.IsNotExist(err) {
		t.Errorf("objects/info/alternates must not exist: %v", err)
	}
	if remotes := n.git(dest, "remote"); remotes != "" {
		t.Errorf("expected no remotes, got %q", remotes)
	}
	if got := n.git(dest, "config", "--local", "--get", "gc.auto"); got != "0" {
		t.Errorf("gc.auto = %q, want 0", got)
	}
	if got := n.git(dest, "config", "--local", "--get", "maintenance.auto"); got != "false" {
		t.Errorf("maintenance.auto = %q, want false", got)
	}
	if saved := n.git(dest, "config", "--local", "--list"); strings.Contains(saved, "remote.origin") || strings.Contains(saved, n.root) {
		t.Errorf("unexpected local config entries: %s", saved)
	}
	n.git(dest, "fsck", "--full", "--strict")

	// Also works with an already-existing empty destination and a relative path (as in makeScript).
	relWork := filepath.Join(n.root, "releases")
	emptyRel := ".making/rel-a-rr-2.id/git"
	if err := os.MkdirAll(filepath.Join(relWork, emptyRel), 0o755); err != nil {
		t.Fatal(err)
	}
	argv, err := BareCommand("p1", "a", emptyRel, "")
	if err != nil {
		t.Fatal(err)
	}
	if out, code := n.runBareArgv(argv, relWork, "QITS_FILL_MIRROR="+filepath.Join(n.root, "mirror/githost")); code != 0 {
		t.Fatalf("relative bareLink into empty dir failed (exit %d): %s", code, out)
	}
	n.git(filepath.Join(relWork, emptyRel), "fsck", "--full", "--strict")
}

func TestBareMirrorUnchangedAfterLinkAndMutations(t *testing.T) {
	t.Parallel()
	n := estate(t)
	mirrorRepo := n.bare("p1", "a")
	before := snapshotDir(t, mirrorRepo)

	dest := filepath.Join(n.root, "releases", "rel-mut-1", "git")
	if out, code := n.bareLink("p1", "a", dest, ""); code != 0 {
		t.Fatalf("bareLink failed (exit %d): %s", code, out)
	}

	assertUnchanged := func(stage string) {
		t.Helper()
		after := snapshotDir(t, mirrorRepo)
		if len(after) != len(before) {
			t.Fatalf("%s: mirror file count changed: %d -> %d", stage, len(before), len(after))
		}
		for rel, want := range before {
			got, ok := after[rel]
			if !ok {
				t.Fatalf("%s: mirror file vanished: %s", stage, rel)
			}
			if got.sha256 != want.sha256 || got.uid != want.uid || got.gid != want.gid || got.mode != want.mode || !got.mtime.Equal(want.mtime) {
				t.Errorf("%s: mirror file %s mutated: got %+v, want %+v", stage, rel, got, want)
			}
		}
	}

	assertUnchanged("after link")

	// Create a worktree from the linked bare store, make a new commit, and mutate refs.
	wt := filepath.Join(t.TempDir(), "wt")
	n.git(dest, "worktree", "add", "-q", "-b", "release-work", wt, "HEAD")
	if err := os.WriteFile(filepath.Join(wt, "file"), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	n.git(wt, "add", "file")
	n.git(wt, "commit", "-qm", "mutate in release")
	assertUnchanged("after worktree commit")

	// Delete the linked bare store and worktree completely.
	if err := os.RemoveAll(dest); err != nil {
		t.Fatal(err)
	}
	assertUnchanged("after deleting linked bare store")
}

func TestBareIntactAfterMirrorDeletion(t *testing.T) {
	t.Parallel()
	n := estate(t)
	wantCommit := n.git(n.bare("p1", "a"), "rev-parse", "HEAD")

	dest := filepath.Join(n.root, "releases", "rel-del-1", "git")
	if out, code := n.bareLink("p1", "a", dest, ""); code != 0 {
		t.Fatalf("bareLink failed (exit %d): %s", code, out)
	}

	// Simulate mirror deletion/reset after linking.
	if err := os.RemoveAll(n.bare("p1", "a")); err != nil {
		t.Fatal(err)
	}

	n.git(dest, "fsck", "--full", "--strict")
	if got := n.git(dest, "rev-parse", "HEAD"); got != wantCommit {
		t.Errorf("HEAD = %s, want %s", got, wantCommit)
	}
	wt := filepath.Join(t.TempDir(), "wt")
	n.git(dest, "worktree", "add", "-q", "--detach", wt, "HEAD")
	content, err := os.ReadFile(filepath.Join(wt, "file"))
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "a" {
		t.Errorf("checked out file = %q, want %q", content, "a")
	}
}

func TestBareCleansLockAndTmpObjects(t *testing.T) {
	t.Parallel()
	n := estate(t)
	mirrorObj := filepath.Join(n.bare("p1", "a"), "objects")
	lockFile := filepath.Join(mirrorObj, "pack", "stale.pack.lock")
	tmpFile := filepath.Join(mirrorObj, "tmp_obj_leftover")
	tmpPack := filepath.Join(mirrorObj, "pack", "tmp_pack_leftover")
	for _, p := range []string{lockFile, tmpFile, tmpPack} {
		if err := os.WriteFile(p, []byte("junk"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	dest := filepath.Join(n.root, "releases", "rel-clean-1", "git")
	if out, code := n.bareLink("p1", "a", dest, ""); code != 0 {
		t.Fatalf("bareLink failed (exit %d): %s", code, out)
	}

	for _, rel := range []string{"objects/pack/stale.pack.lock", "objects/tmp_obj_leftover", "objects/pack/tmp_pack_leftover"} {
		if _, err := os.Stat(filepath.Join(dest, rel)); !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed from dest, got %v", rel, err)
		}
		if _, err := os.Stat(filepath.Join(n.bare("p1", "a"), rel)); err != nil {
			t.Errorf("mirror file %s must remain untouched: %v", rel, err)
		}
	}
	n.git(dest, "fsck", "--full", "--strict")
}

func TestBareRepackRaceAndRetry(t *testing.T) {
	t.Parallel()
	n := estate(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}

	// Simulate pack list changing during git clone (repack finished mid-clone).
	bin := t.TempDir()
	repackBody := "#!/bin/sh\n" + realGit + " \"$@\" || exit\ncase \"$*\" in clone*/a.git*) mkdir " + bin + "/once 2>/dev/null || exit 0\n" +
		"for f in " + n.bare("p1", "a") + "/objects/pack/*; do mv \"$f\" \"${f%/*}/new-${f##*/}\"; done;; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(repackBody), 0o755); err != nil {
		t.Fatal(err)
	}
	dest1 := filepath.Join(n.root, "releases", "rel-repack-1", "git")
	out, code := n.bareLink("p1", "a", dest1, "", "PATH="+bin+":"+os.Getenv("PATH"))
	if code != 0 || !strings.Contains(out, "p1/a failed, attempt 1 of 5") || strings.Contains(out, "attempt 2") {
		t.Fatalf("repack race retry failed: exit %d: %s", code, out)
	}
	n.git(dest1, "fsck", "--full", "--strict")
	if inode(t, dest1+"/objects/pack/*.pack") != inode(t, n.bare("p1", "a")+"/objects/pack/*.pack") {
		t.Errorf("repacked pack was not hardlinked on retry")
	}

	// Simulate transient clone failures recovering on attempt 3.
	bin2 := t.TempDir()
	flaky := func(times string) {
		body := "#!/bin/sh\nif [ \"$1\" = clone ]; then for f in " + times + "; do mkdir " + bin2 + "/failed$f 2>/dev/null && { echo 'fatal: failed to create link' >&2; exit 128; }; done; fi\nexec " + realGit + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(bin2, "git"), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	path2 := "PATH=" + bin2 + ":" + os.Getenv("PATH")
	flaky("1 2")
	dest2 := filepath.Join(n.root, "releases", "rel-retry-1", "git")
	if out, code := n.bareLink("p1", "a", dest2, "", path2); code != 0 || !strings.Contains(out, "attempt 2 of 5") {
		t.Errorf("transient failure retry: exit %d: %s", code, out)
	}

	// Exhausting all 5 attempts fails cleanly and leaves no half-built dest.
	flaky("a b c d e")
	dest3 := filepath.Join(n.root, "releases", "rel-retry-fail", "git")
	if out, code := n.bareLink("p1", "a", dest3, "", path2); code == 0 || !strings.Contains(out, "attempt 5 of 5") {
		t.Errorf("exhausted retries: exit %d: %s", code, out)
	}
	if _, err := os.Stat(dest3); !os.IsNotExist(err) {
		t.Errorf("failed bare link left half-built dest: %v", err)
	}
}

func TestBareNotInMirror(t *testing.T) {
	t.Parallel()
	n := estate(t)

	// 1. Missing repository in mirror.
	dest1 := filepath.Join(n.root, "releases", "rel-miss-1", "git")
	if out, code := n.bareLink("p1", "nonexistent", dest1, ""); code != NotInMirror {
		t.Errorf("missing mirror repo: exit %d, want %d: %s", code, NotInMirror, out)
	}
	if _, err := os.Stat(dest1); !os.IsNotExist(err) {
		t.Errorf("missing mirror left dest: %v", err)
	}

	// 2. Empty mirror repository (no commits yet).
	emptyMirror := n.bare("p1", "empty")
	n.git("/", "init", "-q", "--bare", "-b", "main", emptyMirror)
	dest2 := filepath.Join(n.root, "releases", "rel-miss-2", "git")
	if out, code := n.bareLink("p1", "empty", dest2, ""); code != NotInMirror || !strings.Contains(out, "no commit yet") {
		t.Errorf("empty mirror repo: exit %d, want %d: %s", code, NotInMirror, out)
	}
	if _, err := os.Stat(dest2); !os.IsNotExist(err) {
		t.Errorf("empty mirror left dest: %v", err)
	}

	// 3. Incomplete mirror repository (HEAD points to missing ref while other refs exist).
	n.git(n.bare("p2", "nodes"), "symbolic-ref", "HEAD", "refs/heads/gone")
	dest3 := filepath.Join(n.root, "releases", "rel-miss-3", "git")
	if out, code := n.bareLink("p2", "nodes", dest3, ""); code != NotInMirror || !strings.Contains(out, "does not hold a head") {
		t.Errorf("dangling HEAD mirror repo: exit %d, want %d: %s", code, NotInMirror, out)
	}
	if _, err := os.Stat(dest3); !os.IsNotExist(err) {
		t.Errorf("dangling HEAD mirror left dest: %v", err)
	}

	// 4. Mirror vanishes while checking HEAD (resetting mid-check).
	n.git(n.bare("p2", "nodes"), "symbolic-ref", "HEAD", "refs/heads/main")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	body := "#!/bin/sh\ncase \"$*\" in *nodes.git\\ rev-parse*) mv " + n.bare("p2", "nodes") + " " + bin + "/reset;; esac\nexec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	dest4 := filepath.Join(n.root, "releases", "rel-miss-4", "git")
	if out, code := n.bareLink("p2", "nodes", dest4, "", "PATH="+bin+":"+os.Getenv("PATH")); code != NotInMirror {
		t.Errorf("mirror vanishing during rev-parse: exit %d, want %d: %s", code, NotInMirror, out)
	}
	if _, err := os.Stat(dest4); !os.IsNotExist(err) {
		t.Errorf("vanishing mirror left dest: %v", err)
	}
}

func TestBareOwnerChownsOnlyNonHardlinkedEntries(t *testing.T) {
	t.Parallel()
	n := estate(t)
	mirrorRepo := n.bare("p1", "a")
	before := snapshotDir(t, mirrorRepo)

	// Part 1: Shim chown to verify exact arguments and that hardlinked packfiles are never passed to chown.
	bin := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "chown.log")
	shim := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> " + logFile + "\n"
	if err := os.WriteFile(filepath.Join(bin, "chown"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(n.root, "releases", "rel-own-1", "git")
	if out, code := n.bareLink("p1", "a", dest, "1001:1001", "PATH="+bin+":"+os.Getenv("PATH")); code != 0 {
		t.Fatalf("bareLink with shim chown failed (exit %d): %s", code, out)
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("chown shim was not invoked: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) < 4 || lines[0] != "-h" || lines[1] != "--" || lines[2] != "1001:1001" {
		t.Fatalf("unexpected chown invocation header: %v", lines)
	}
	selected := map[string]bool{}
	for _, line := range lines {
		if line == "-h" || line == "--" || line == "1001:1001" {
			continue
		}
		selected[line] = true
		info, err := os.Lstat(line)
		if err != nil {
			t.Fatalf("chowned path %s stat: %v", line, err)
		}
		st := info.Sys().(*syscall.Stat_t)
		if info.Mode().IsRegular() && st.Nlink != 1 {
			t.Errorf("hardlinked file %s (nlink=%d) was passed to chown", line, st.Nlink)
		}
	}
	for _, must := range []string{dest, filepath.Join(dest, "HEAD"), filepath.Join(dest, "config"), filepath.Join(dest, "objects"), filepath.Join(dest, "objects/pack"), filepath.Join(dest, "refs")} {
		if !selected[must] {
			t.Errorf("expected non-linked entry %s to be chowned", must)
		}
	}
	packs, err := filepath.Glob(filepath.Join(dest, "objects/pack/*"))
	if err != nil || len(packs) == 0 {
		t.Fatalf("dest packs: %v (%v)", packs, err)
	}
	for _, p := range packs {
		if selected[p] {
			t.Errorf("hardlinked packfile %s must NOT be passed to chown", p)
		}
	}

	// Part 2: Run real chown with current uid:gid (succeeds non-root) and verify mirror files stay identical.
	dest2 := filepath.Join(n.root, "releases", "rel-own-2", "git")
	selfOwner := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	if out, code := n.bareLink("p1", "a", dest2, selfOwner); code != 0 {
		t.Fatalf("bareLink with real chown (%s) failed (exit %d): %s", selfOwner, code, out)
	}
	after := snapshotDir(t, mirrorRepo)
	for rel, want := range before {
		got := after[rel]
		if got.sha256 != want.sha256 || got.uid != want.uid || got.gid != want.gid || got.mode != want.mode || !got.mtime.Equal(want.mtime) {
			t.Errorf("mirror %s changed after real chown: got %+v, want %+v", rel, got, want)
		}
	}
}

func TestBareValidationAndRefusals(t *testing.T) {
	t.Parallel()
	n := estate(t)

	for name, call := range map[string]func() ([]string, error){
		"empty project":         func() ([]string, error) { return BareCommand("", "a", "/tmp/x", "") },
		"project traversal":     func() ([]string, error) { return BareCommand("../p1", "a", "/tmp/x", "") },
		"project dotdot":        func() ([]string, error) { return BareCommand("p1..p2", "a", "/tmp/x", "") },
		"project slash":         func() ([]string, error) { return BareCommand("p1/sub", "a", "/tmp/x", "") },
		"repo traversal":        func() ([]string, error) { return BareCommand("p1", "..", "/tmp/x", "") },
		"repo leading dash":     func() ([]string, error) { return BareCommand("p1", "-a", "/tmp/x", "") },
		"empty dest":            func() ([]string, error) { return BareCommand("p1", "a", "", "") },
		"root dest":             func() ([]string, error) { return BareCommand("p1", "a", "/", "") },
		"dot dest":              func() ([]string, error) { return BareCommand("p1", "a", ".", "") },
		"dotdot dest":           func() ([]string, error) { return BareCommand("p1", "a", "..", "") },
		"dest with dotdot seg":  func() ([]string, error) { return BareCommand("p1", "a", "/tmp/foo/../bar", "") },
		"dest leading dash":     func() ([]string, error) { return BareCommand("p1", "a", "-dest", "") },
		"dest with newline":     func() ([]string, error) { return BareCommand("p1", "a", "/tmp/a\nb", "") },
		"owner flag injection":  func() ([]string, error) { return BareCommand("p1", "a", "/tmp/x", "-R") },
		"owner empty group":     func() ([]string, error) { return BareCommand("p1", "a", "/tmp/x", "1001:") },
		"owner empty user":      func() ([]string, error) { return BareCommand("p1", "a", "/tmp/x", ":1001") },
		"owner extra colon":     func() ([]string, error) { return BareCommand("p1", "a", "/tmp/x", "1001:1001:0") },
		"owner shell injection": func() ([]string, error) { return BareCommand("p1", "a", "/tmp/x", "1001;id") },
	} {
		if argv, err := call(); err == nil {
			t.Errorf("BareCommand(%s) succeeded unexpectedly: %v", name, argv)
		}
	}

	// Verify bare.sh enforces validation itself when invoked directly via BareScript().
	runRaw := func(args ...string) (string, int) {
		argv := append([]string{"sh", "-c", BareScript(), "qits-bare-link"}, args...)
		return n.runBareArgv(argv, "")
	}
	for name, args := range map[string][]string{
		"too few args":    {"p1", "a"},
		"too many args":   {"p1", "a", "/tmp/x", "1001:1001", "extra"},
		"bad project":     {"../p1", "a", filepath.Join(n.root, "releases/x")},
		"bad repo":        {"p1", "a/b", filepath.Join(n.root, "releases/x")},
		"dotdot dest":     {"p1", "a", n.root + "/releases/../x"},
		"leading dotdot":  {"p1", "a", "../escape"},
		"trailing dotdot": {"p1", "a", n.root + "/releases/.."},
		"root dest":       {"p1", "a", "/"},
		"slash-only dest": {"p1", "a", "///"},
		"bad owner":       {"p1", "a", filepath.Join(n.root, "releases/x"), "-R"},
	} {
		if out, code := runRaw(args...); code == 0 || code == NotInMirror {
			t.Errorf("bare.sh(%s): exit %d (want validation failure): %s", name, code, out)
		}
	}

	// Symlink destination (both bare and with trailing slash), symlink parent, and non-empty destination must be refused.
	target := t.TempDir()
	symDest := filepath.Join(n.root, "releases", "sym-dest")
	if err := os.MkdirAll(filepath.Dir(symDest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, symDest); err != nil {
		t.Fatal(err)
	}
	if out, code := runRaw("p1", "a", symDest); code != 1 || !strings.Contains(out, "symlink") {
		t.Errorf("symlink dest: exit %d: %s", code, out)
	}
	if out, code := runRaw("p1", "a", symDest+"/"); code != 1 || !strings.Contains(out, "symlink") {
		t.Errorf("symlink dest with trailing slash: exit %d: %s", code, out)
	}
	if out, code := runRaw("p1", "a", filepath.Join(symDest, "git")); code != 1 || !strings.Contains(out, "symlink") {
		t.Errorf("symlink dest parent: exit %d: %s", code, out)
	}

	nonEmpty := filepath.Join(n.root, "releases", "non-empty")
	if err := os.MkdirAll(nonEmpty, 0o755); err != nil {
		t.Fatal(err)
	}
	keepFile := filepath.Join(nonEmpty, "keep")
	if err := os.WriteFile(keepFile, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, code := runRaw("p1", "a", nonEmpty); code != 1 || !strings.Contains(out, "not empty") {
		t.Errorf("non-empty dest: exit %d: %s", code, out)
	}
	if b, err := os.ReadFile(keepFile); err != nil || string(b) != "precious" {
		t.Errorf("non-empty dest contents were harmed: %q (%v)", b, err)
	}

	// Symlink mirror repo must be refused.
	symMirror := n.bare("p1", "symrepo")
	if err := os.Symlink(n.bare("p1", "a"), symMirror); err != nil {
		t.Fatal(err)
	}
	if out, code := runRaw("p1", "symrepo", filepath.Join(n.root, "releases/from-sym")); code != 1 || !strings.Contains(out, "symlink") {
		t.Errorf("symlink mirror repo: exit %d: %s", code, out)
	}
}
