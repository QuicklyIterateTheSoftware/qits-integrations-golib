package contracts

import (
	"encoding/json"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/pact-foundation/pact-go/v2/provider"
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

func readReport(t *testing.T, path string) Report {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var r Report
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

const pactA = `{"consumer":{"name":"qits-a-app"},"provider":{"name":"qits-x-service"},
 "interactions":[{"description":"list things","request":{"method":"GET","path":"/things"},"response":{"status":200}},
                 {"description":"delete a thing","request":{"method":"DELETE","path":"/things/1"},"response":{"status":204}}]}`

const pactB = `{"consumer":{"name":"qits-b-service"},"provider":{"name":"qits-x-service"},
 "messages":[{"description":"a thing changed","contents":{"id":"1"}}]}`

func TestFindPactsMatchesTheProviderSuffixOnly(t *testing.T) {
	dir := t.TempDir()
	pinned := filepath.Join(dir, "pacts")
	write(t, filepath.Join(pinned, "qits-a-app_qits-x-service.json"), pactA)
	write(t, filepath.Join(pinned, "qits-x-service_qits-idp-service.json"), "{}") // its own consumer pact
	write(t, filepath.Join(pinned, "_qits-x-service.json"), "{}")                 // no consumer
	write(t, filepath.Join(pinned, "nested", "qits-c-app_qits-x-service.json"), "{}")
	deployed := filepath.Join(dir, "deployed")
	write(t, filepath.Join(deployed, "qits-b-service", "2026.1204.81632", "qits-b-service_qits-x-service.json"), pactB)
	write(t, filepath.Join(deployed, "qits-b-service", "2026.1204.81632", "qits-b-service_qits-other-service.json"), "{}")

	files, err := FindPacts("qits-x-service", []string{pinned, filepath.Join(dir, "missing")}, deployed)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		filepath.Join(deployed, "qits-b-service", "2026.1204.81632", "qits-b-service_qits-x-service.json"),
		filepath.Join(pinned, "qits-a-app_qits-x-service.json"),
	}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("files = %v, want %v", files, want)
	}
}

func TestFindPactsRefusesAMissingDeployedDirectory(t *testing.T) {
	_, err := FindPacts("qits-x-service", nil, filepath.Join(t.TempDir(), "missing"))
	if err == nil || !strings.Contains(err.Error(), DeployedPactsDirEnv) {
		t.Fatalf("err = %v, want one naming %s", err, DeployedPactsDirEnv)
	}
	if _, err := FindPacts("", nil, ""); err == nil {
		t.Fatal("an empty provider name was accepted")
	}
}

func TestReadPactKeepsEachInteractionAsTheFileHoldsIt(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.json")
	write(t, a, pactA)
	pact, err := ReadPact(a)
	if err != nil {
		t.Fatal(err)
	}
	if pact.Consumer != "qits-a-app" || len(pact.Interactions) != 2 {
		t.Fatalf("pact = %+v", pact)
	}
	if pact.Interactions[1].Description != "delete a thing" ||
		!strings.Contains(string(pact.Interactions[1].Raw), `"DELETE"`) {
		t.Fatalf("second interaction = %s", pact.Interactions[1].Raw)
	}

	b := filepath.Join(dir, "b.json")
	write(t, b, pactB)
	pact, err = ReadPact(b)
	if err != nil || len(pact.Interactions) != 1 || pact.Interactions[0].Description != "a thing changed" {
		t.Fatalf("message pact = %+v, %v", pact, err)
	}

	bad := filepath.Join(dir, "bad.json")
	write(t, bad, `{"provider":{"name":"x"}}`)
	if _, err := ReadPact(bad); err == nil {
		t.Fatal("a pact without a consumer was accepted")
	}
}

func TestDescriptionFilterMatchesExactlyThatDescription(t *testing.T) {
	for _, d := range []string{"get a thing", "get a thing (missing)", "a.b*c? [x] {1} ^$ | \\"} {
		re := regexp.MustCompile(DescriptionFilter(d))
		if !re.MatchString(d) {
			t.Errorf("%q does not match itself", d)
		}
		if re.MatchString(d+" again") || re.MatchString("not "+d) {
			t.Errorf("%q matches a longer description", d)
		}
	}
}

func TestWriteReportWritesThePactJvmShapeAndAppends(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ReportSubdir)
	interaction := json.RawMessage(`{"description":"list things","request":{"method":"GET","path":"/things"},"response":{"status":200}}`)
	path, err := WriteReport(dir, "qits-x-service", []Execution{{
		Consumer:     Name{"qits-a-app"},
		Interactions: []Verified{{Interaction: interaction, Verification: Verification{ResultOK}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(dir, "go-qits-x-service.json") {
		t.Fatalf("path = %s", path)
	}

	// The exact field names Pact-JVM's JsonReporter writes.
	var generic map[string]any
	raw, _ := os.ReadFile(path)
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	exec := generic["execution"].([]any)[0].(map[string]any)
	verified := exec["interactions"].([]any)[0].(map[string]any)
	if generic["provider"].(map[string]any)["name"] != "qits-x-service" ||
		exec["consumer"].(map[string]any)["name"] != "qits-a-app" ||
		verified["verification"].(map[string]any)["result"] != "OK" ||
		verified["interaction"].(map[string]any)["request"].(map[string]any)["path"] != "/things" {
		t.Fatalf("report = %s", raw)
	}

	if _, err := WriteReport(dir, "qits-x-service", []Execution{{
		Consumer:     Name{"qits-a-app"},
		Interactions: []Verified{{Interaction: interaction, Verification: Verification{ResultFailed}}},
	}}); err != nil {
		t.Fatal(err)
	}
	r := readReport(t, path)
	if len(r.Execution) != 2 || r.Execution[1].Interactions[0].Verification.Result != ResultFailed {
		t.Fatalf("appended report = %+v", r)
	}

	if _, err := WriteReport(dir, "qits-other-service", nil); err != nil {
		t.Fatal(err)
	}
	if r := readReport(t, filepath.Join(dir, "go-qits-other-service.json")); r.Execution == nil {
		t.Fatal("an empty report has no execution array")
	}
}

func TestWriteReportKeepsAFileThatIsNotItsReport(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "go-qits-x-service.json"), "not json")
	if _, err := WriteReport(dir, "qits-x-service", nil); err == nil {
		t.Fatal("overwrote a file that is not a report")
	}
	write(t, filepath.Join(dir, "go-qits-y-service.json"), `{"provider":{"name":"qits-z-service"},"execution":[]}`)
	if _, err := WriteReport(dir, "qits-y-service", nil); err == nil {
		t.Fatal("appended to another provider's report")
	}
}

func TestRepositoryRootPrefersGitOverGoMod(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "service", "go.mod"), "module x\n")
	pkg := filepath.Join(root, "service", "internal", "api")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := RepositoryRoot(pkg); got != root {
		t.Fatalf("root = %s, want %s", got, root)
	}

	noGit := t.TempDir()
	write(t, filepath.Join(noGit, "go.mod"), "module x\n")
	if err := os.MkdirAll(filepath.Join(noGit, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := RepositoryRoot(filepath.Join(noGit, "a", "b")); got != noGit {
		t.Fatalf("root = %s, want %s", got, noGit)
	}
}

func TestVerifyWithVerifiesEachInteractionOnItsOwn(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "pacts", "qits-a-app_qits-x-service.json"), pactA)
	t.Setenv(DeployedPactsDirEnv, filepath.Join(dir, "deployed"))
	write(t, filepath.Join(dir, "deployed", "qits-b-service", "1", "qits-b-service_qits-x-service.json"), pactB)

	type call struct{ file, filter, provider, base string }
	var calls []call
	reports := filepath.Join(dir, "reports")
	executions := VerifyWith(t, Options{
		Provider:  "qits-x-service",
		Request:   provider.VerifyRequest{ProviderBaseURL: "http://localhost:1", PactDirs: []string{"ignored"}, FilterState: "ignored"},
		PactDirs:  []string{filepath.Join(dir, "pacts")},
		ReportDir: reports,
	}, func(t *testing.T, r provider.VerifyRequest) error {
		if len(r.PactFiles) != 1 || r.PactDirs != nil || r.FilterState != "" {
			t.Errorf("request = %+v", r)
		}
		calls = append(calls, call{filepath.Base(r.PactFiles[0]), r.FilterDescription, r.Provider, r.ProviderBaseURL})
		// The verifier is handed a pact that holds this interaction alone,
		// with the consumer and the provider of the file it came from.
		single, err := ReadPact(r.PactFiles[0])
		if err != nil {
			return err
		}
		if len(single.Interactions) != 1 || DescriptionFilter(single.Interactions[0].Description) != r.FilterDescription {
			t.Errorf("the pact handed over for %s holds %+v", r.FilterDescription, single.Interactions)
		}
		return nil
	})

	// Files in path order (deployed/ before pacts/), interactions in file order.
	want := []call{
		{"qits-b-service_qits-x-service.json", "^a thing changed$", "qits-x-service", "http://localhost:1"},
		{"qits-a-app_qits-x-service.json", "^list things$", "qits-x-service", "http://localhost:1"},
		{"qits-a-app_qits-x-service.json", "^delete a thing$", "qits-x-service", "http://localhost:1"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %+v\nwant %+v", calls, want)
	}
	r := readReport(t, filepath.Join(reports, "go-qits-x-service.json"))
	written, _ := json.Marshal(r.Execution)
	returned, _ := json.Marshal(executions)
	if len(r.Execution) != 3 || string(written) != string(returned) {
		t.Fatalf("report = %+v", r)
	}
	for _, e := range r.Execution {
		if len(e.Interactions) != 1 || e.Interactions[0].Verification.Result != ResultOK {
			t.Fatalf("execution = %+v", e)
		}
	}
	if r.Execution[0].Consumer.Name != "qits-b-service" {
		t.Fatalf("first consumer = %s", r.Execution[2].Consumer.Name)
	}
}

// The cases below fail or skip their test on purpose, so they run in a child
// process (this test binary, one test selected) and the parent reads what it
// left behind.
const childEnv = "QITS_CONTRACTS_CHILD"

func runChild(t *testing.T, test string, env ...string) (string, error) {
	t.Helper()
	args := []string{"-test.run=^" + test + "$", "-test.v"}
	// Under -cover the child writes its counters where the parent's go here,
	// so the code the child runs counts in the coverage too.
	if dir := flag.Lookup("test.gocoverdir"); dir != nil && dir.Value.String() != "" {
		args = append(args, "-test.gocoverdir="+dir.Value.String())
	}
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(append(os.Environ(), childEnv+"=1"), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// childFailingVerifier is TestAFailedInteractionFailsTheTestAndIsReported's child process.
func childFailingVerifier(t *testing.T) {
	VerifyWith(t, Options{
		Provider:  "qits-x-service",
		PactDirs:  []string{os.Getenv("CHILD_PACTS")},
		ReportDir: os.Getenv("CHILD_REPORTS"),
	}, func(t *testing.T, r provider.VerifyRequest) error {
		if r.FilterDescription == "^delete a thing$" {
			return errors.New("status 500, want 204")
		}
		return nil
	})
}

func TestAFailedInteractionFailsTheTestAndIsReported(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		childFailingVerifier(t)
		return
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "pacts", "qits-a-app_qits-x-service.json"), pactA)
	out, err := runChild(t, "TestAFailedInteractionFailsTheTestAndIsReported",
		"CHILD_PACTS="+filepath.Join(dir, "pacts"), "CHILD_REPORTS="+dir, DeployedPactsDirEnv+"=")
	if err == nil {
		t.Fatalf("the test passed with a failing interaction:\n%s", out)
	}
	if !strings.Contains(out, "status 500, want 204") {
		t.Fatalf("the failure is not in the output:\n%s", out)
	}
	r := readReport(t, filepath.Join(dir, "go-qits-x-service.json"))
	got := []string{r.Execution[0].Interactions[0].Verification.Result, r.Execution[1].Interactions[0].Verification.Result}
	if !reflect.DeepEqual(got, []string{ResultOK, ResultFailed}) {
		t.Fatalf("results = %v", got)
	}
}

// childNoPacts is TestNoPactSkipsOrFailsWhenRequired's child process.
func childNoPacts(t *testing.T) {
	VerifyWith(t, Options{
		Provider:  "qits-x-service",
		PactDirs:  []string{os.Getenv("CHILD_PACTS")},
		ReportDir: os.Getenv("CHILD_REPORTS"),
		Required:  os.Getenv("CHILD_REQUIRED") == "true",
	}, func(*testing.T, provider.VerifyRequest) error { return nil })
}

func TestNoPactSkipsOrFailsWhenRequired(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		childNoPacts(t)
		return
	}
	dir := t.TempDir()
	base := []string{"CHILD_PACTS=" + dir, "CHILD_REPORTS=" + dir, DeployedPactsDirEnv + "="}
	out, err := runChild(t, "TestNoPactSkipsOrFailsWhenRequired", base...)
	if err != nil || !strings.Contains(out, "--- SKIP") {
		t.Fatalf("no pact did not skip: %v\n%s", err, out)
	}
	out, err = runChild(t, "TestNoPactSkipsOrFailsWhenRequired", append(base, "CHILD_REQUIRED=true")...)
	if err == nil || !strings.Contains(out, "no consumer pact against qits-x-service") {
		t.Fatalf("no pact passed although required: %v\n%s", err, out)
	}
}
