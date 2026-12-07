package contracts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// readOnly makes dir read-only for the test, or skips when this process may
// write there anyway (root with CAP_DAC_OVERRIDE).
func readOnly(t *testing.T, dir string) {
	t.Helper()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	probe := filepath.Join(dir, "probe")
	if f, err := os.Create(probe); err == nil {
		f.Close()
		_ = os.Remove(probe)
		t.Skip("this process writes into read-only directories")
	}
}

func TestWriteReportSaysWhyItCannotWrite(t *testing.T) {
	parent := t.TempDir()
	readOnly(t, parent)
	if _, err := WriteReport(filepath.Join(parent, "reports"), "svc", nil); err == nil || !strings.Contains(err.Error(), "making") {
		t.Fatalf("a directory that cannot be made: %v", err)
	}
	if _, err := WriteReport(parent, "svc", nil); err == nil || !strings.Contains(err.Error(), "writing the report") {
		t.Fatalf("a directory that cannot be written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(parent, ReportFile("svc"))); !os.IsNotExist(err) {
		t.Fatalf("a report was left behind: %v", err)
	}
}
