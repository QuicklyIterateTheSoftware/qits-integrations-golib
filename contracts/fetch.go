package contracts

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// FetchDeployedPacts downloads the pacts every deployed or rollback version of
// each consumer of provider was built against, with `qits artifacts fetch
// deployed-pacts`, and returns the directory. These are the published pacts:
// qits-maintenance names the packages and qits-artifacts serves them. A CI
// step gets the qits CLI with `qits-cli: true` (the go-service recipe's QA
// step has it); on a workstation the signed-in CLI reads them. Any failure
// fails the test: a gate that verified fewer pacts than are deployed would
// pass for the wrong reason.
func FetchDeployedPacts(t *testing.T, provider string) string {
	t.Helper()
	cli, err := exec.LookPath("qits")
	if err != nil {
		t.Fatalf("contracts: verifying the published pacts against %s needs the qits CLI on PATH (or %s naming a directory that holds them): %v", provider, DeployedPactsDirEnv, err)
	}
	dir := filepath.Join(t.TempDir(), "deployed-pacts")
	out, err := exec.Command(cli, "artifacts", "fetch", "deployed-pacts", "--provider", provider, "--out", dir).CombinedOutput()
	if err != nil {
		t.Fatalf("contracts: could not fetch the deployed consumers' pacts for %s, so none can be verified: %v\n%s", provider, err, out)
	}
	t.Logf("contracts: %s", out)
	return dir
}
