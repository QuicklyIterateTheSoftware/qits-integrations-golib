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

// Java: SwarmArgvTest.scaleAndRestartAreUpdates (serviceForceUpdate)
func TestScaleAndRestartAreUpdates(t *testing.T) {
	eqArgv(t, []string{"docker", "service", "update", "--detach", "--force", "dev-qits-gateway"},
		dockerArgv.ServiceForceUpdate("dev-qits-gateway"))
}

// Java: SwarmArgvTest.inspectPsLogsLsAndRm (serviceLogsTail)
func TestServiceLogsTail(t *testing.T) {
	eqArgv(t, []string{"docker", "service", "logs", "--tail", "200", "dev-qits-gateway"},
		must(t)(dockerArgv.ServiceLogsTail("dev-qits-gateway", 200)))
	eqArgv(t, []string{"docker", "service", "logs", "--tail", "100", "x1y2z3"},
		must(t)(dockerArgv.ServiceLogsTail("x1y2z3", 100)))
	refusedWith(t, "Invalid log tail: 0 lines")(dockerArgv.ServiceLogsTail("svc", 0))
}

// Java: SwarmArgvTest.theBootstrapSwarmAndStackCommandsAreTheClisElementForElement
func TestTheBootstrapSwarmAndStackCommandsAreTheClisElementForElement(t *testing.T) {
	eqArgv(t, []string{"docker", "swarm", "init"}, dockerArgv.SwarmInit())
	eqArgv(t, []string{"docker", "stack", "deploy", "--resolve-image", "never", "-c", "/w/docker-compose.qits.yml", "qits"},
		must(t)(dockerArgv.StackDeploy("/w/docker-compose.qits.yml", "qits")))
	eqArgv(t, []string{"docker", "stack", "rm", "qits"}, must(t)(dockerArgv.StackRm("qits")))
	eqArgv(t, []string{"docker", "service", "ls", "--format", "{{.Name}}"}, dockerArgv.ServiceLs(nil, "{{.Name}}"))
	eqArgv(t, []string{"docker", "service", "ls", "--filter", "label=qits.platform.deployments.app-name",
		"--format", "{{.Name}}"},
		dockerArgv.ServiceLs([]string{"label=qits.platform.deployments.app-name"}, "{{.Name}}"))
	eqArgv(t, []string{"docker", "service", "rm", "qits_prod-qits-ci", "qits_prod-qits-events"},
		must(t)(dockerArgv.ServiceRmReferences([]string{"qits_prod-qits-ci", "qits_prod-qits-events"})))
	eqArgv(t, []string{"docker", "network", "create", "-d", "overlay", "--attachable", "qits-net"},
		dockerArgv.OverlayNetworkCreate("qits-net", true, false, "", nil))
	eqArgv(t, []string{"docker", "network", "ls", "--format", "{{.Name}}"}, dockerArgv.NetworkLs(nil, "{{.Name}}"))
	eqArgv(t, []string{"docker", "network", "ls", "--filter", "label=qits.cd.network", "--format", "{{.Name}}"},
		dockerArgv.NetworkLs([]string{"label=qits.cd.network"}, "{{.Name}}"))
	// One change, no --detach.
	eqArgv(t, []string{"docker", "service", "update", "--env-add", "QITS_STARTUP_SEED_ENABLED=true", "qits_qits-projects"},
		must(t)(dockerArgv.ServiceEnvAdd("qits_qits-projects", []string{"QITS_STARTUP_SEED_ENABLED=true"})))
}

// Java: SwarmArgvTest.theBootstrapSecretCommandsAreTheClisElementForElement
func TestTheBootstrapSecretCommandsAreTheClisElementForElement(t *testing.T) {
	eqArgv(t, []string{"docker", "secret", "inspect", "qits-dns-hetzner-token-0a1b2c3d4e5f"},
		must(t)(dockerArgv.SecretInspect("qits-dns-hetzner-token-0a1b2c3d4e5f")))
	eqArgv(t, []string{"docker", "secret", "create", "qits-dns-hetzner-token-0a1b2c3d4e5f", "-"},
		must(t)(dockerArgv.SecretCreateFromStdin("qits-dns-hetzner-token-0a1b2c3d4e5f")))
}

// Java: SwarmArgvTest.theBootstrapSwarmCommandsBeltWhatTheyAreHanded
func TestTheBootstrapSwarmCommandsBeltWhatTheyAreHanded(t *testing.T) {
	refused(t)(dockerArgv.StackDeploy("-c", "qits"))
	refused(t)(dockerArgv.StackDeploy("/w/a.yml", "-q"))
	refused(t)(dockerArgv.StackRm("a b"))
	refused(t)(dockerArgv.SecretInspect("-f"))
	refused(t)(dockerArgv.SecretCreateFromStdin("a/b"))
	refused(t)(dockerArgv.ServiceRmReferences([]string{"ok", "-f"}))
	refused(t)(dockerArgv.ServiceRmReferences(nil))
	refusedWith(t, "Invalid environment entry: ")(dockerArgv.ServiceEnvAdd("svc", []string{"NO_VALUE"}))
	refused(t)(dockerArgv.ServiceEnvAdd("svc", []string{"A-B=1"}))
	refusedWith(t, "Invalid service env-add: no variable")(dockerArgv.ServiceEnvAdd("svc", nil))
	refused(t)(dockerArgv.ServiceEnvAdd("-svc", []string{"A=1"}))
}

// Java: SwarmArgvTest.theOverlaysAreCreatedAsTheDeployerCreatesThem
func TestTheOverlaysAreCreatedAsTheDeployerCreatesThem(t *testing.T) {
	eqArgv(t, []string{"docker", "network", "create", "-d", "overlay", "--attachable", "--label",
		"qits.platform.deployments.network=bundle", "qits-net"},
		dockerArgv.OverlayNetworkCreate("qits-net", true, false, "", []string{"qits.platform.deployments.network=bundle"}))
	eqArgv(t, []string{"docker", "network", "create", "-d", "overlay", "--attachable", "--opt", "encrypted",
		"--subnet", "10.231.0.0/20", "--label", "qits.platform.deployments.network=private", "qits-private"},
		dockerArgv.OverlayNetworkCreate("qits-private", true, true, "10.231.0.0/20",
			[]string{"qits.platform.deployments.network=private"}))
	// An application's network carries its three labels in the deployer's order.
	eqArgv(t, []string{"docker", "network", "create", "-d", "overlay", "--attachable",
		"--label", "qits.platform.deployments.network=application",
		"--label", "qits.platform.deployments.environment=env-id",
		"--label", "qits.platform.deployments.app-name=qits-gateway",
		"qits-env-dev-qits-gateway"},
		dockerArgv.OverlayNetworkCreate("qits-env-dev-qits-gateway", true, false, "", []string{
			"qits.platform.deployments.network=application",
			"qits.platform.deployments.environment=env-id",
			"qits.platform.deployments.app-name=qits-gateway",
		}))
}

// Java: SwarmArgvTest.networkRmLsAndInspect (networkLs)
func TestNetworkLs(t *testing.T) {
	eqArgv(t, []string{"docker", "network", "ls", "--filter", "label=qits.platform.deployments.network",
		"--format", "{{.Name}}|{{.Labels}}"},
		dockerArgv.NetworkLs([]string{LabelPresent("qits.platform.deployments.network")}, "{{.Name}}|{{.Labels}}"))
}
