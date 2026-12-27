package pgtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// go test logs what a test looks at and keeps the log on the disk, so the
// watcher's look at every file of the server must not be in it.
func TestTheSizeOfTheDataIsNotInGosTestLog(t *testing.T) {
	const dirEnv = "PGTEST_SIZE_OF"
	if dir := os.Getenv(dirEnv); dir != "" {
		if size := dirSize(dir); size != 7 {
			t.Errorf("dirSize = %d, want 7", size)
		}
		return
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "base", "1"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"PG_VERSION": "18\n", "base/1/1259": "data"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("PG_VERSION", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "testlog.txt")
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.testlogfile="+log)
	cmd.Env = append(os.Environ(), dirEnv+"="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "getenv "+dirEnv) {
		t.Fatalf("the log misses what the test asked:\n%s", raw)
	}
	for _, file := range []string{"PG_VERSION", "1259"} {
		if strings.Contains(string(raw), file) {
			t.Errorf("the log names %s:\n%s", file, raw)
		}
	}
}
