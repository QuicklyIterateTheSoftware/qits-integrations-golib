package contracts

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// excludingRepo is code with an excluded call site (two calls on two lines, a
// third on the second's line), an excluded library used twice, an exempt
// library and a call site with a pact; excluding is what Guard is told.
var excludingRepo = map[string]string{
	ReleaseConfig: declaredRelease,
	"internal/probe/probe.go": `package probe

import "net/http"

func Ping() {
	_, _ = http.Get("a")
	r, _ := http.NewRequest("GET", "b", nil); _, _ = http.Head("c")
	_ = r
}
`,
	"internal/tls/tls.go": `package tls

import "example.test/qits-integrations-golib/trust"

var _ = trust.IssueWorkload

func Again() { _ = trust.IssueWorkload }
`,
	"main.go": `package main

import "example.test/qits-integrations-golib/telemetry"

func main() { _ = telemetry.Setup }
`,
}

var excluding = map[string]string{
	"internal/probe.Ping": "a health probe of <any> URL the operator configures",
	"trust.IssueWorkload": "the workload certificate is issued over the platform CA's own protocol",
	"internal/gone.Call":  "it was removed",
	"auth.SessionGate":    "not used any more",
}

const excludingReport = `{
  "formatVersion": 1,
  "repository": "qits-demo-service",
  "guard": "go",
  "excluded": [
    {
      "kind": "call-site",
      "name": "internal/gone.Call",
      "reason": "it was removed",
      "where": [],
      "count": 0,
      "stale": true
    },
    {
      "kind": "call-site",
      "name": "internal/probe.Ping",
      "reason": "a health probe of <any> URL the operator configures",
      "where": [
        "internal/probe/probe.go"
      ],
      "count": 3,
      "stale": false
    },
    {
      "kind": "library",
      "name": "auth.SessionGate",
      "reason": "not used any more",
      "where": [],
      "count": 0,
      "stale": true
    },
    {
      "kind": "library",
      "name": "trust.IssueWorkload",
      "reason": "the workload certificate is issued over the platform CA's own protocol",
      "where": [
        "internal/tls/tls.go"
      ],
      "count": 2,
      "stale": false
    },
    {
      "kind": "library-exempt",
      "name": "telemetry.Setup",
      "reason": "the OTLP export to qits-observability is an exporter's protocol, not a REST API; the Java services exclude it too",
      "where": [
        "main.go"
      ],
      "count": 1,
      "stale": false
    }
  ]
}
`

func TestTheExcludedReportHoldsEveryExclusionWithWhereAndHowOften(t *testing.T) {
	root := fakeRepo(t, excludingRepo)
	sites, uses, positions, err := scanCalls(root)
	if err != nil {
		t.Fatal(err)
	}
	for range 20 { // map order must not show
		got := renderExcludedReport(buildExcludedReport("qits-demo-service", excluding, sites, uses, positions))
		if got != excludingReport {
			t.Fatalf("report =\n%s\nwant\n%s", got, excludingReport)
		}
	}
}

func TestTheExcludedReportIsEmptyButPresentWithNothingExcluded(t *testing.T) {
	got := renderExcludedReport(buildExcludedReport("qits-x", nil, nil, nil, callPositions{}))
	want := "{\n  \"formatVersion\": 1,\n  \"repository\": \"qits-x\",\n  \"guard\": \"go\",\n  \"excluded\": []\n}\n"
	if got != want {
		t.Fatalf("report = %q", got)
	}
}

func TestWhereDeduplicatesAndSortsFiles(t *testing.T) {
	got, n := where([]string{"b.go", "a.go", "a.go", "c/d.go"})
	if strings.Join(got, ",") != "a.go,b.go,c/d.go" || n != 4 {
		t.Fatalf("where = %v, %d", got, n)
	}
}

func TestGuardRewritesTheExcludedReportUnderUpdate(t *testing.T) {
	root := fakeRepo(t, excludingRepo)
	write(t, filepath.Join(root, ExcludedCallsFile), "old\n")
	t.Setenv(UpdateEnv, "true")
	Guard(t, GuardOptions{Excluded: excluding, Report: ExcludedCallsFile})
	for _, f := range []string{ExcludedCallsFile, ExcludedCallsReportCopy} {
		raw, err := os.ReadFile(filepath.Join(root, f))
		if err != nil || string(raw) != excludingReport {
			t.Fatalf("%s = %s, %v", f, raw, err)
		}
	}
}

func TestGuardPassesOnACurrentExcludedReport(t *testing.T) {
	root := fakeRepo(t, excludingRepo)
	write(t, filepath.Join(root, ExcludedCallsFile), excludingReport)
	t.Setenv(UpdateEnv, "")
	Guard(t, GuardOptions{Excluded: excluding, Report: ExcludedCallsFile})
	if raw, err := os.ReadFile(filepath.Join(root, ExcludedCallsReportCopy)); err != nil || string(raw) != excludingReport {
		t.Fatalf("copy = %s, %v", raw, err)
	}
}

func TestGuardPassesWhenLinesAreAddedAboveAnExcludedCall(t *testing.T) {
	shifted := map[string]string{}
	for k, v := range excludingRepo {
		if strings.HasSuffix(k, ".go") {
			shifted[k] = "// added comment line\n\n" + v
		} else {
			shifted[k] = v
		}
	}
	root := fakeRepo(t, shifted)
	write(t, filepath.Join(root, ExcludedCallsFile), excludingReport)
	t.Setenv(UpdateEnv, "")
	Guard(t, GuardOptions{Excluded: excluding, Report: ExcludedCallsFile})
}

func TestGuardWithoutReportWritesNoReport(t *testing.T) {
	root := fakeRepo(t, excludingRepo)
	t.Setenv(UpdateEnv, "true")
	Guard(t, GuardOptions{Excluded: excluding})
	for _, f := range []string{ExcludedCallsFile, ExcludedCallsReportCopy} {
		if _, err := os.Stat(filepath.Join(root, f)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s was written: %v", f, err)
		}
	}
}

var excludedReportFailures = map[string]failure{
	"stale": {func(t *testing.T) {
		root := fakeRepo(t, excludingRepo)
		write(t, filepath.Join(root, ExcludedCallsFile), strings.Replace(excludingReport, `"count": 3`, `"count": 2`, 1))
		Guard(t, GuardOptions{Excluded: excluding, Report: ExcludedCallsFile})
	}, "excluded-calls.json is stale: run with QITS_GOLDEN_UPDATE=true"},
	"added call": {func(t *testing.T) {
		added := map[string]string{}
		for k, v := range excludingRepo {
			added[k] = v
		}
		added["internal/probe/probe.go"] = strings.Replace(added["internal/probe/probe.go"], `_ = r`, `_, _ = http.Get("d"); _ = r`, 1)
		root := fakeRepo(t, added)
		write(t, filepath.Join(root, ExcludedCallsFile), excludingReport)
		Guard(t, GuardOptions{Excluded: excluding, Report: ExcludedCallsFile})
	}, "excluded-calls.json is stale: run with QITS_GOLDEN_UPDATE=true"},
	"removed call": {func(t *testing.T) {
		removed := map[string]string{}
		for k, v := range excludingRepo {
			removed[k] = v
		}
		removed["internal/probe/probe.go"] = strings.Replace(removed["internal/probe/probe.go"], `; _, _ = http.Head("c")`, "", 1)
		root := fakeRepo(t, removed)
		write(t, filepath.Join(root, ExcludedCallsFile), excludingReport)
		Guard(t, GuardOptions{Excluded: excluding, Report: ExcludedCallsFile})
	}, "excluded-calls.json is stale: run with QITS_GOLDEN_UPDATE=true"},
	"moved file": {func(t *testing.T) {
		moved := map[string]string{}
		for k, v := range excludingRepo {
			moved[k] = v
		}
		moved["main.go"] = "package main\n\nfunc main() {}\n"
		moved["setup.go"] = "package main\n\nimport \"example.test/qits-integrations-golib/telemetry\"\n\nfunc setup() { _ = telemetry.Setup }\n"
		root := fakeRepo(t, moved)
		write(t, filepath.Join(root, ExcludedCallsFile), excludingReport)
		Guard(t, GuardOptions{Excluded: excluding, Report: ExcludedCallsFile})
	}, "excluded-calls.json is stale: run with QITS_GOLDEN_UPDATE=true"},
	"missing": {func(t *testing.T) {
		fakeRepo(t, excludingRepo)
		Guard(t, GuardOptions{Excluded: excluding, Report: ExcludedCallsFile})
	}, "excluded-calls.json is not committed yet: run once with QITS_GOLDEN_UPDATE=true"},
	"outside": {func(t *testing.T) {
		fakeRepo(t, excludingRepo)
		Guard(t, GuardOptions{Excluded: excluding, Report: "../excluded-calls.json"})
	}, `GuardOptions.Report "../excluded-calls.json" is not a path inside the repository`},
}

func TestGuardFailsOnAnExcludedReportThatDiffers(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		excludedReportFailures[os.Getenv("CHILD_CASE")].run(t)
		return
	}
	for name, f := range excludedReportFailures {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out, err := runChild(t, "TestGuardFailsOnAnExcludedReportThatDiffers", "CHILD_CASE="+name, UpdateEnv+"=")
			if err == nil || !strings.Contains(out, f.want) {
				t.Errorf("did not fail with %q: %v\n%s", f.want, err, out)
			}
		})
	}
}
