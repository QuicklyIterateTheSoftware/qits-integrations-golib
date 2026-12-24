package docker

import "testing"

// Java: ComposeArgvTest.thePluginProbeIsComposeVersion
func TestThePluginProbeIsComposeVersion(t *testing.T) {
	eqArgv(t, []string{"docker", "compose", "version"}, dockerArgv.ComposeVersion())
}

// Java: ComposeArgvTest.theLegacyTeardownNamesTheProjectAndTheFileBeforeDown
func TestTheLegacyTeardownNamesTheProjectAndTheFileBeforeDown(t *testing.T) {
	eqArgv(t, []string{"docker", "compose", "-p", "qits", "-f", "/w/docker-compose.qits.yml", "down"},
		must(t)(dockerArgv.ComposeDown("qits", "/w/docker-compose.qits.yml")))
}

// Java: ComposeArgvTest.anOptionShapedProjectOrFileIsRefused
func TestAnOptionShapedProjectOrFileIsRefused(t *testing.T) {
	refused(t)(dockerArgv.ComposeDown("-v", "/w/a.yml"))
	refused(t)(dockerArgv.ComposeDown("qits", "-v"))
	refused(t)(dockerArgv.ComposeDown("qits", ""))
}
