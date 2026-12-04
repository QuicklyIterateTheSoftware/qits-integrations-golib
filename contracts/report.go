package contracts

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// ReportSubdir is where verification reports go, below the repository root.
const ReportSubdir = ".qits-reports/pact-verification"

// Results of one verified interaction, as Pact-JVM writes them.
const (
	ResultOK     = "OK"
	ResultFailed = "failed"
)

// Report is a verification report in Pact-JVM's JSON shape.
type Report struct {
	Provider  Name        `json:"provider"`
	Execution []Execution `json:"execution"`
}

// Name is a pacticipant: {"name": "..."}.
type Name struct {
	Name string `json:"name"`
}

// Execution is one verification run: one consumer and what it verified.
type Execution struct {
	Consumer     Name       `json:"consumer"`
	Interactions []Verified `json:"interactions"`
}

// Verified is one interaction and its result.
type Verified struct {
	Interaction  json.RawMessage `json:"interaction"`
	Verification Verification    `json:"verification"`
}

// Verification holds the result: ResultOK or ResultFailed.
type Verification struct {
	Result string `json:"result"`
}

// ReportFile is the report's file name for provider: go-<provider>.json. The
// go- prefix keeps it apart from Pact-JVM's <provider>.json in the same
// directory.
func ReportFile(provider string) string {
	return "go-" + provider + ".json"
}

// WriteReport appends executions to dir/go-<provider>.json, making dir and the
// file when missing. An existing file that is not a report is an error, not
// overwritten.
func WriteReport(dir, provider string, executions []Execution) (string, error) {
	path := filepath.Join(dir, ReportFile(provider))
	report := Report{Provider: Name{provider}}
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return "", fmt.Errorf("contracts: reading the report %s: %w", path, err)
	default:
		if err := json.Unmarshal(raw, &report); err != nil {
			return "", fmt.Errorf("contracts: %s is not a verification report: %w", path, err)
		}
		if report.Provider.Name != provider {
			return "", fmt.Errorf("contracts: %s is the report of %q, not %q", path, report.Provider.Name, provider)
		}
	}
	report.Execution = append(report.Execution, executions...)
	if report.Execution == nil {
		report.Execution = []Execution{}
	}
	out, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", fmt.Errorf("contracts: encoding the report: %w", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("contracts: making %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".go-report-*")
	if err != nil {
		return "", fmt.Errorf("contracts: writing the report: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(out, '\n')); err != nil {
		tmp.Close()
		return "", fmt.Errorf("contracts: writing the report: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("contracts: writing the report: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", fmt.Errorf("contracts: writing the report: %w", err)
	}
	return path, nil
}

// RepositoryRoot is the nearest directory at or above dir that holds .git,
// else the nearest that holds go.mod, else dir.
func RepositoryRoot(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	modRoot := ""
	for d := abs; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		if modRoot == "" {
			if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
				modRoot = d
			}
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	if modRoot != "" {
		return modRoot
	}
	return abs
}
