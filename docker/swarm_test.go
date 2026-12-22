package docker

import "testing"

// Ported from SwarmArgvTest: the assertions on the builders the system
// runner uses. Java's requireNonNull on a reference has no Go counterpart: a
// string cannot be null, and "" goes through to docker, which answers for it.

// Java: SwarmArgvTest.inspectPsLogsLsAndRm (serviceInspect, serviceLsQuiet, labelFilter)
func TestInspectAndLsQuiet(t *testing.T) {
	runningImage := "{{.Spec.TaskTemplate.ContainerSpec.Image}}|{{if .UpdateStatus}}{{.UpdateStatus.State}}" +
		"|{{.UpdateStatus.StartedAt}}|{{.UpdateStatus.Message}}{{else}}||{{end}}"
	eqArgv(t, []string{"docker", "service", "inspect", "--format", runningImage, "dev-qits-gateway"},
		dockerArgv.ServiceInspect("dev-qits-gateway", runningImage))
	eqArgv(t, []string{"docker", "service", "ls", "-q", "--filter", "label=qits.platform.deployments.environment=env-id"},
		dockerArgv.ServiceLsQuiet([]string{LabelFilter("qits.platform.deployments.environment", "env-id")}))
	eqArgv(t, []string{"docker", "service", "ls", "-q"}, dockerArgv.ServiceLsQuiet(nil))
}

// Java: SwarmArgvTest.aNullInspectFormatStatesNoneAndAFormatStaysWhereItWas
func TestANullInspectFormatStatesNoneAndAFormatStaysWhereItWas(t *testing.T) {
	eqArgv(t, []string{"docker", "service", "inspect", "dev-qits-gateway"}, dockerArgv.ServiceInspect("dev-qits-gateway", ""))
	eqArgv(t, []string{"docker", "service", "inspect", "--format", "{{.ID}}", "dev-qits-gateway"},
		dockerArgv.ServiceInspect("dev-qits-gateway", "{{.ID}}"))
}

// Java: SwarmArgvTest.networkRmLsAndInspect (networkInspect, labelFilter(key))
func TestNetworkInspect(t *testing.T) {
	if got := LabelPresent("qits.platform.deployments.network"); got != "label=qits.platform.deployments.network" {
		t.Fatal(got)
	}
	eqArgv(t, []string{"docker", "network", "inspect", "qits-private"}, dockerArgv.SwarmNetworkInspect("qits-private", ""))
	eqArgv(t, []string{"docker", "network", "inspect", "--format", "{{.Id}}", "qits-private"},
		dockerArgv.SwarmNetworkInspect("qits-private", "{{.Id}}"))
}

// Java: SwarmArgvTest.theTaskContainerReads (containerInspect, labelFilter)
func TestTheTaskContainerReads(t *testing.T) {
	format := `{{index .Config.Labels "com.docker.swarm.service.name"}}`
	eqArgv(t, []string{"docker", "inspect", "--format", format, "3f2a1b0c9d8e"},
		dockerArgv.SwarmContainerInspect("3f2a1b0c9d8e", format))
	if got := LabelFilter("com.docker.swarm.service.name", "qits_dev-qits-gateway"); got !=
		"label=com.docker.swarm.service.name=qits_dev-qits-gateway" {
		t.Fatal(got)
	}
}
