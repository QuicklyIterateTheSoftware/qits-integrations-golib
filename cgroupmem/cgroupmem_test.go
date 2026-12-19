package cgroupmem

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func mkdirs(t *testing.T, root string, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func eqInt(t *testing.T, name string, got *int64, want int64) {
	t.Helper()
	if got == nil || *got != want {
		t.Errorf("%s = %v, want %d", name, got, want)
	}
}

func eqFloat(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil || *got != want {
		t.Errorf("%s = %v, want %g", name, got, want)
	}
}

func TestReadFullTree(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"memory.current": "1048576\n",
		"memory.peak":    "2097152\n",
		"memory.max":     "536870912\n",
		"memory.stat":    "anon 700000\nfile 300000\nkernel 9\n",
		"memory.events":  "low 0\nhigh 0\nmax 4\noom 2\noom_kill 1\noom_group_kill 0\n",
		"cpu.stat":       "usage_usec 5000000\nuser_usec 3500000\nsystem_usec 1500000\n",
	})
	s := Read(dir)
	eqInt(t, "Current", s.Current, 1048576)
	eqInt(t, "Peak", s.Peak, 2097152)
	eqInt(t, "Max", s.Max, 536870912)
	eqInt(t, "Anon", s.Anon, 700000)
	eqInt(t, "File", s.File, 300000)
	want := map[string]int64{"max": 4, "oom": 2, "oom_kill": 1}
	if len(s.Events) != len(want) {
		t.Errorf("Events = %v, want %v", s.Events, want)
	}
	for k, v := range want {
		if s.Events[k] != v {
			t.Errorf("Events[%s] = %d, want %d", k, s.Events[k], v)
		}
	}
	eqFloat(t, "CPUUser", s.CPUUser, 3.5)
	eqFloat(t, "CPUSystem", s.CPUSystem, 1.5)
}

func TestReadMaxIsNoLimit(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"memory.current": "10", "memory.max": "max\n"})
	s := Read(dir)
	eqInt(t, "Current", s.Current, 10)
	if s.Max != nil {
		t.Errorf("Max = %d, want nil for \"max\"", *s.Max)
	}
}

func TestReadMissingFilesAreNil(t *testing.T) {
	for name, dir := range map[string]string{
		"empty dir": t.TempDir(),
		"gone":      filepath.Join(t.TempDir(), "absent"),
	} {
		s := Read(dir)
		if s.Current != nil || s.Peak != nil || s.Max != nil || s.Anon != nil || s.File != nil ||
			s.CPUUser != nil || s.CPUSystem != nil || len(s.Events) != 0 {
			t.Errorf("%s: Read = %+v, want every field nil", name, s)
		}
		if s.Events == nil {
			t.Errorf("%s: Events is a nil map", name)
		}
	}
}

func TestReadPartialAndMalformed(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"memory.current": "not a number",
		"memory.stat":    "garbage\nanon 5\nfile x\n",
		"memory.events":  "oom_kill 3\n",
		"cpu.stat":       "user_usec 250000\n",
	})
	s := Read(dir)
	if s.Current != nil || s.File != nil || s.CPUSystem != nil {
		t.Errorf("unparsable or absent values are not nil: %+v", s)
	}
	eqInt(t, "Anon", s.Anon, 5)
	eqFloat(t, "CPUUser", s.CPUUser, 0.25)
	if len(s.Events) != 1 || s.Events["oom_kill"] != 3 {
		t.Errorf("Events = %v, want only oom_kill 3", s.Events)
	}
}

const id = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestLocateSystemd(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "system.slice/docker-"+id+".scope", "docker/"+id)
	want := filepath.Join(root, "system.slice", "docker-"+id+".scope")
	if got := Locate(root, id, "systemd"); got != want {
		t.Errorf("Locate = %q, want %q", got, want)
	}
	if got := Locate(root, id, ""); got != want {
		t.Errorf("unknown driver: Locate = %q, want %q", got, want)
	}
}

func TestLocateCgroupfs(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "system.slice/docker-"+id+".scope", "docker/"+id)
	want := filepath.Join(root, "docker", id)
	if got := Locate(root, id, "cgroupfs"); got != want {
		t.Errorf("Locate = %q, want %q", got, want)
	}
	only := t.TempDir()
	mkdirs(t, only, "docker/"+id)
	if got := Locate(only, id, ""); got != filepath.Join(only, "docker", id) {
		t.Errorf("unknown driver: Locate = %q", got)
	}
}

func TestLocateSearchesThreeLevels(t *testing.T) {
	root := t.TempDir()
	// The driver's path is absent, so the tree is searched.
	mkdirs(t, root, "kubepods.slice/pod1/docker-"+id+".scope")
	want := filepath.Join(root, "kubepods.slice", "pod1", "docker-"+id+".scope")
	if got := Locate(root, id, "systemd"); got != want {
		t.Errorf("Locate = %q, want %q", got, want)
	}

	bare := t.TempDir()
	mkdirs(t, bare, "a/b/"+id)
	if got := Locate(bare, id, "cgroupfs"); got != filepath.Join(bare, "a", "b", id) {
		t.Errorf("bare id: Locate = %q", got)
	}
}

func TestLocateNotFound(t *testing.T) {
	root := t.TempDir()
	// Four levels down is past the search; a file of that name is no cgroup;
	// a name that merely holds the id is not it.
	mkdirs(t, root, "a/b/c/docker-"+id+".scope", "x/"+id+"-other")
	write(t, filepath.Join(root, "y"), map[string]string{id: ""})
	if got := Locate(root, id, ""); got != "" {
		t.Errorf("Locate = %q, want \"\"", got)
	}
	for _, bad := range []string{"", "../etc", "a/b"} {
		if got := Locate(root, bad, ""); got != "" {
			t.Errorf("Locate(%q) = %q, want \"\"", bad, got)
		}
	}
	if got := Locate(filepath.Join(root, "absent"), id, ""); got != "" {
		t.Errorf("absent root: Locate = %q", got)
	}
}
