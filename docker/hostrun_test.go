package docker

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// The host runs' argvs, element for element as qits-bootstrap-cli and the
// system runner render them. Java: HostRunArgvTest.

const hrBuildkit = "moby/buildkit:v0.33.0"

var hrArgv = Argv{Binary: "docker"}

func hrRender(t *testing.T, spec HostRunSpec) []string {
	t.Helper()
	argv, err := hrArgv.HostRun(spec)
	if err != nil {
		t.Fatalf("HostRun: %v", err)
	}
	return argv
}

func hrEqual(t *testing.T, want []string, spec HostRunSpec) {
	t.Helper()
	if got := hrRender(t, spec); !slices.Equal(want, got) {
		t.Errorf("argv\n got %q\nwant %q", got, want)
	}
}

func hrRefused(t *testing.T, spec HostRunSpec, message string) {
	t.Helper()
	argv, err := hrArgv.HostRun(spec)
	if err == nil {
		t.Fatalf("rendered %q, want a refusal starting %q", argv, message)
	}
	if !errors.Is(err, ErrRefused) || !strings.HasPrefix(err.Error(), message) {
		t.Errorf("refusal %q, want one starting %q", err, message)
	}
}

func hrConcat(parts ...[]string) []string {
	var out []string
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// Java: HostRunArgvTest.theBootstrapBuilderIsTheCliBuildkitdElementForElement
func TestHostRunTheBootstrapBuilderIsTheCliBuildkitdElementForElement(t *testing.T) {
	spec := HostRunDetachedSpec("qits-buildkitd", hrBuildkit).
		Privileged().
		Network("host").
		Restart("unless-stopped").
		OomScoreAdj(500).
		Memory("9g").
		CPUQuota(400000).
		CpusetCpus("0-3").
		Volume("qits-buildkitd-state:/var/lib/buildkit").
		Args("--addr", "unix:///run/buildkit/buildkitd.sock", "--addr", "tcp://0.0.0.0:1234",
			"--oci-worker-net=host").
		Build()
	hrEqual(t, []string{
		"docker", "run", "-d", "--name", "qits-buildkitd",
		"--privileged", "--network", "host",
		"--restart", "unless-stopped",
		"--oom-score-adj", "500",
		"--memory", "9g", "--cpu-quota", "400000", "--cpuset-cpus", "0-3",
		"-v", "qits-buildkitd-state:/var/lib/buildkit",
		hrBuildkit,
		"--addr", "unix:///run/buildkit/buildkitd.sock",
		"--addr", "tcp://0.0.0.0:1234", "--oci-worker-net=host",
	}, spec)
}

const (
	hrRunnerID    = "7c1d2f0e-5a8b-4c3d-9e1f-0a2b3c4d5e6f"
	hrPin         = "2026.1023.112622"
	hrTgContainer = "qits-system-runner-7c1d2f0e-" + hrPin
	hrTgImageRef  = "registry.qits.qits-dev.eu/qits/qits-system-runner:" + hrPin
)

// Java: HostRunArgvTest.theTargetRunnerIsTheCliTargetRunCommandElementForElement
func TestHostRunTheTargetRunnerIsTheCliTargetRunCommandElementForElement(t *testing.T) {
	spec := HostRunDetachedSpec(hrTgContainer, hrTgImageRef).
		Restart("unless-stopped").
		Label("qits.system.runner.process", hrRunnerID).
		Label("qits.system.runner.version", hrPin).
		Volume("/var/run/docker.sock:/var/run/docker.sock").
		Volume("qits-system-runner-state-7c1d2f0e:/var/lib/qits-system-runner").
		Env("QITS_SYSTEM_RUNNER_ID", hrRunnerID).
		Env("QITS_SYSTEM_RUNNER_SLOTS", "3").
		Env("QITS_SYSTEM_RUNNER_URL", "https://system.qits.qits-dev.eu").
		EnvName("QITS_SYSTEM_RUNNER_REGISTRATION_TOKEN").
		Env("QITS_SYSTEM_RUNNER_CREDENTIAL_VOLUME", "qits_shared_dot_claude").
		Env("QITS_SYSTEM_RUNNER_M2_VOLUME", "qits_shared_m2").
		Env("QITS_SYSTEM_RUNNER_PNPM_VOLUME", "qits_shared_pnpm").
		Build()
	hrEqual(t, []string{
		"docker", "run", "-d",
		"--name", hrTgContainer,
		"--restart", "unless-stopped",
		"--label", "qits.system.runner.process=" + hrRunnerID,
		"--label", "qits.system.runner.version=" + hrPin,
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-v", "qits-system-runner-state-7c1d2f0e:/var/lib/qits-system-runner",
		"-e", "QITS_SYSTEM_RUNNER_ID=" + hrRunnerID,
		"-e", "QITS_SYSTEM_RUNNER_SLOTS=3",
		"-e", "QITS_SYSTEM_RUNNER_URL=https://system.qits.qits-dev.eu",
		"-e", "QITS_SYSTEM_RUNNER_REGISTRATION_TOKEN",
		"-e", "QITS_SYSTEM_RUNNER_CREDENTIAL_VOLUME=qits_shared_dot_claude",
		"-e", "QITS_SYSTEM_RUNNER_M2_VOLUME=qits_shared_m2",
		"-e", "QITS_SYSTEM_RUNNER_PNPM_VOLUME=qits_shared_pnpm",
		hrTgImageRef,
	}, spec)
}

// Java: HostRunArgvTest.theSeedPostgresIsTheCliRunElementForElement
func TestHostRunTheSeedPostgresIsTheCliRunElementForElement(t *testing.T) {
	hrEqual(t, []string{
		"docker", "run", "-d", "--name", "prod-qits-oci-postgresql",
		"--network", "qits-net",
		"-v", "qits-oci-postgresql-data:/var/lib/postgresql",
		"-e", "POSTGRES_PASSWORD=s3cr3t",
		"qits/oci-postgresql:latest",
	}, HostRunDetachedSpec("prod-qits-oci-postgresql", "qits/oci-postgresql:latest").
		Network("qits-net").
		Volume("qits-oci-postgresql-data:/var/lib/postgresql").
		Env("POSTGRES_PASSWORD", "s3cr3t").
		Build())
}

// Java: HostRunArgvTest.theProgressSupervisorIsTheCliRunElementForElement
func TestHostRunTheProgressSupervisorIsTheCliRunElementForElement(t *testing.T) {
	hrEqual(t, []string{
		"docker", "run", "-d", "--name", "qits-bootstrap-progress",
		"--restart", "unless-stopped", "--user", "1000:1000",
		"-v", "/home/dev/qits-qits:/home/dev/qits-qits",
		"-w", "/home/dev/qits-qits", "-e", "QITS_WEB_BIND=true", "-e", "QITS_WEB_HOST=0.0.0.0",
		"qits-bootstrap:0123456789ab", "progress-supervisor",
		"--state", "/home/dev/qits-qits/.qits-bootstrap-progress.json",
	}, HostRunDetachedSpec("qits-bootstrap-progress", "qits-bootstrap:0123456789ab").
		Restart("unless-stopped").
		User("1000:1000").
		Volume("/home/dev/qits-qits:/home/dev/qits-qits").
		Workdir("/home/dev/qits-qits").
		Env("QITS_WEB_BIND", "true").
		Env("QITS_WEB_HOST", "0.0.0.0").
		Args("progress-supervisor", "--state", "/home/dev/qits-qits/.qits-bootstrap-progress.json").
		Build())
}

func hrEdge() *HostRunBuilder {
	return HostRunDetachedSpec("qits-bootstrap-edge", "qits-bootstrap:0123456789ab").
		Label("qits.bootstrap.ingress", "true").
		Label("qits.bootstrap.ingress.expires-at", "1763300000").
		Restart("unless-stopped").
		Network("qits-net").
		CapDrop("ALL").
		SecurityOpt("no-new-privileges")
}

// Java: HostRunArgvTest.theBootstrapEdgeIsTheCliRunInBothShapes
func TestHostRunTheBootstrapEdgeIsTheCliRunInBothShapes(t *testing.T) {
	tls := hrEdge().
		Publish("80:8080").
		Publish("443:8443").
		Volume("qits-edge-letsencrypt:/cert:ro").
		EnvFile("/home/dev/qits-qits/.qits-bootstrap-edge.env").
		Args("bootstrap-edge").
		Build()
	loopback := hrEdge().
		Publish("127.0.0.1:8481:8080").
		EnvFile("/home/dev/qits-qits/.qits-bootstrap-edge.env").
		Args("bootstrap-edge").
		Build()
	head := []string{
		"docker", "run", "-d", "--name", "qits-bootstrap-edge",
		"--label", "qits.bootstrap.ingress=true",
		"--label", "qits.bootstrap.ingress.expires-at=1763300000",
		"--restart", "unless-stopped",
		"--network", "qits-net",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
	}
	hrEqual(t, hrConcat(head, []string{
		"-p", "80:8080", "-p", "443:8443", "-v", "qits-edge-letsencrypt:/cert:ro",
		"--env-file", "/home/dev/qits-qits/.qits-bootstrap-edge.env",
		"qits-bootstrap:0123456789ab", "bootstrap-edge",
	}), tls)
	hrEqual(t, hrConcat(head, []string{
		"-p", "127.0.0.1:8481:8080",
		"--env-file", "/home/dev/qits-qits/.qits-bootstrap-edge.env",
		"qits-bootstrap:0123456789ab", "bootstrap-edge",
	}), loopback)
}

// Java: HostRunArgvTest.thePayloadRunIsTheCliContainerRunElementForElement
func TestHostRunThePayloadRunIsTheCliContainerRunElementForElement(t *testing.T) {
	hrEqual(t, []string{
		"docker", "run", "--rm", "--name", "qits-bootstrap-cli",
		"-it",
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"--user", "1000:1000",
		"--group-add", "988",
		"-v", "/home/dev/qits-qits:/home/dev/qits-qits",
		"-w", "/home/dev/qits-qits",
		"-e", "HOME=/tmp",
		"-e", "TZ=Europe/Berlin",
		"-e", "QITS_IN_CONTAINER=1",
		"-e", "QITS_WRAPPER_DIR=/home/dev/qits-qits",
		"-e", "QITS_WEB_BIND=false",
		"-e", "QITS_WEB_HOST=0.0.0.0",
		"-e", "QITS_PROGRESS_FILE=/home/dev/qits-qits/.qits-bootstrap-progress.json",
		"qits-bootstrap:0123456789ab", "bootstrap",
	}, HostRunRemovedSpec("qits-bootstrap:0123456789ab").
		Name("qits-bootstrap-cli").
		InteractiveTTY().
		Volume("/var/run/docker.sock:/var/run/docker.sock").
		User("1000:1000").
		GroupAdd("988").
		Volume("/home/dev/qits-qits:/home/dev/qits-qits").
		Workdir("/home/dev/qits-qits").
		Env("HOME", "/tmp").
		Env("TZ", "Europe/Berlin").
		Env("QITS_IN_CONTAINER", "1").
		Env("QITS_WRAPPER_DIR", "/home/dev/qits-qits").
		Env("QITS_WEB_BIND", "false").
		Env("QITS_WEB_HOST", "0.0.0.0").
		Env("QITS_PROGRESS_FILE", "/home/dev/qits-qits/.qits-bootstrap-progress.json").
		Args("bootstrap").
		Build())
}

// Java: HostRunArgvTest.thePayloadRunPassesSecretsByNameAndPublishesLast
func TestHostRunThePayloadRunPassesSecretsByNameAndPublishesLast(t *testing.T) {
	hrEqual(t, []string{
		"docker", "run", "--rm", "--name", "qits-bootstrap-cli",
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"--user", "1000:1000", "--group-add", "988",
		"-w", "/home/dev/qits-qits",
		"-e", "HOME=/tmp", "-e", "QITS_DNS_HETZNER_TOKEN",
		"-p", "127.0.0.1:8481:8481",
		"qits-bootstrap:0123456789ab", "bootstrap",
	}, HostRunRemovedSpec("qits-bootstrap:0123456789ab").
		Name("qits-bootstrap-cli").
		Volume("/var/run/docker.sock:/var/run/docker.sock").
		User("1000:1000").
		GroupAdd("988").
		Workdir("/home/dev/qits-qits").
		Env("HOME", "/tmp").
		EnvName("QITS_DNS_HETZNER_TOKEN").
		Publish("127.0.0.1:8481:8481").
		Args("bootstrap").
		Build())
}

// Java: HostRunArgvTest.theBuildctlBuildIsTheCliBuildkitBuildElementForElement
func TestHostRunTheBuildctlBuildIsTheCliBuildkitBuildElementForElement(t *testing.T) {
	args := []string{
		"--addr", "tcp://127.0.0.1:1234",
		"build", "--frontend", "dockerfile.v0",
		"--local", "context=/ctx",
		"--local", "dockerfile=/dfdir",
		"--opt", "filename=Dockerfile",
		"--local", "qits-m2=/named/qits-m2",
		"--opt", "context:qits-m2=local:qits-m2",
		"--output", "type=docker,name=qits/ci:latest,dest=/out/image.tar",
	}
	hrEqual(t, hrConcat([]string{
		"docker", "run", "--rm", "--network", "host",
		"-v", "/src/qits-ci:/ctx:ro",
		"-v", "/tmp/qits-scratch/dockerfile-1:/dfdir:ro",
		"-v", "/tmp/qits-scratch/image-2:/out",
		"-v", "qits-maven-seed:/named/qits-m2:ro",
		"--entrypoint", "buildctl", hrBuildkit,
	}, args), HostRunRemovedSpec(hrBuildkit).
		Network("host").
		Volume("/src/qits-ci:/ctx:ro").
		Volume("/tmp/qits-scratch/dockerfile-1:/dfdir:ro").
		Volume("/tmp/qits-scratch/image-2:/out").
		Volume("qits-maven-seed:/named/qits-m2:ro").
		Entrypoint("buildctl").
		Args(args...).
		Build())
}

// Java: HostRunArgvTest.theLayoutOneShotsAreTheCliCommandsElementForElement
func TestHostRunTheLayoutOneShotsAreTheCliCommandsElementForElement(t *testing.T) {
	hrEqual(t, []string{
		"docker", "run", "--rm", "-v", "qits-oci-seed:/layouts", "--entrypoint", "rm",
		hrBuildkit, "-rf", "/layouts/workspace-base@1",
	}, HostRunRemovedSpec(hrBuildkit).
		Volume("qits-oci-seed:/layouts").
		Entrypoint("rm").
		Args("-rf", "/layouts/workspace-base@1").
		Build())
	hrEqual(t, []string{
		"docker", "run", "--rm", "-v", "qits-oci-seed:/layouts:ro", "--entrypoint", "cat",
		hrBuildkit, "/layouts/workspace-base@1/index.json",
	}, HostRunRemovedSpec(hrBuildkit).
		Volume("qits-oci-seed:/layouts:ro").
		Entrypoint("cat").
		Args("/layouts/workspace-base@1/index.json").
		Build())
}

// Java: HostRunArgvTest.theVolumeProbesAreTheCliProbeCommandsElementForElement
func TestHostRunTheVolumeProbesAreTheCliProbeCommandsElementForElement(t *testing.T) {
	script := "[ -f '/qits-npm/qits-ui-components-2026.1021.185351.tgz' ] && echo" +
		" 'qits-ui-components-2026.1021.185351.tgz'\n" +
		"[ -f '/qits-npm/qits-ci-golden-masters-2026.1026.163551.tgz' ] && echo" +
		" 'qits-ci-golden-masters-2026.1026.163551.tgz'\n" +
		"exit 0\n"
	hrEqual(t, []string{
		"docker", "run", "--rm", "-v", "qits-npm-seed:/qits-npm:ro",
		"--entrypoint", "sh", "node:24-bookworm-slim", "-c", script,
	}, HostRunRemovedSpec("node:24-bookworm-slim").
		Volume("qits-npm-seed:/qits-npm:ro").
		Entrypoint("sh").
		Args("-c", script).
		Build())
	hrEqual(t, []string{
		"docker", "run", "--rm", "-v", "qits-maven-seed:/repo:ro",
		"--entrypoint", "sh", "maven:3.9-eclipse-temurin-25", "-c", "exit 0\n",
	}, HostRunRemovedSpec("maven:3.9-eclipse-temurin-25").
		Volume("qits-maven-seed:/repo:ro").
		Entrypoint("sh").
		Args("-c", "exit 0\n").
		Build())
}

// Java: HostRunArgvTest.theNsenterHelperIsTheCliRunElementForElement
func TestHostRunTheNsenterHelperIsTheCliRunElementForElement(t *testing.T) {
	hrEqual(t, []string{
		"docker", "run", "--rm", "--privileged", "--pid=host",
		"--network", "host", "alpine:3",
		"nsenter", "-t", "1", "-m", "-n", "--",
		"sh", "-c", "echo ok",
	}, HostRunRemovedSpec("alpine:3").
		Privileged().
		PidHost().
		Network("host").
		Args("nsenter", "-t", "1", "-m", "-n", "--", "sh", "-c", "echo ok").
		Build())
}

// Java: HostRunArgvTest.theCredentialWriteKeepsStdinOpen
func TestHostRunTheCredentialWriteKeepsStdinOpen(t *testing.T) {
	script := "cat > /cfg/config.json && chown 1001:0 /cfg/config.json && chmod 600 /cfg/config.json"
	hrEqual(t, []string{
		"docker", "run", "--rm", "-i",
		"-v", "qits-ci-docker-config:/cfg",
		"--entrypoint", "sh", "alpine/git",
		"-c", script,
	}, HostRunRemovedSpec("alpine/git").
		Interactive().
		Volume("qits-ci-docker-config:/cfg").
		Entrypoint("sh").
		Args("-c", script).
		Build())
}

// Java: HostRunArgvTest.theEntrypointLandsWhereEachCliCallPutsIt
func TestHostRunTheEntrypointLandsWhereEachCliCallPutsIt(t *testing.T) {
	hrEqual(t, []string{
		"docker", "run", "--rm",
		"--network", "qits-net",
		"-v", "qits-edge-letsencrypt:/cert",
		"-v", "qits-edge-acme:/acme",
		"-e", "MODE=staging",
		"-e", "DIRECTORY=https://acme-staging-v02.api.letsencrypt.org/directory",
		"-e", "DOMAIN=qits-dev.eu",
		"-e", "EMAIL=ops@qits-dev.eu",
		"-e", "EDGE_URL=http://qits-edge:8081",
		"--entrypoint", "sh", "alpine/git", "-c", "certbot",
	}, HostRunRemovedSpec("alpine/git").
		Network("qits-net").
		Volume("qits-edge-letsencrypt:/cert").
		Volume("qits-edge-acme:/acme").
		Env("MODE", "staging").
		Env("DIRECTORY", "https://acme-staging-v02.api.letsencrypt.org/directory").
		Env("DOMAIN", "qits-dev.eu").
		Env("EMAIL", "ops@qits-dev.eu").
		Env("EDGE_URL", "http://qits-edge:8081").
		Entrypoint("sh").
		Args("-c", "certbot").
		Build())
	hrEqual(t, []string{
		"docker", "run", "--rm",
		"--entrypoint", "rm",
		"-v", "qits-system-runner-state-7c1d2f0e:/var/lib/qits-system-runner", hrTgImageRef,
		"-f", "/var/lib/qits-system-runner/client.json",
	}, HostRunRemovedSpec(hrTgImageRef).
		Entrypoint("rm").
		Volume("qits-system-runner-state-7c1d2f0e:/var/lib/qits-system-runner").
		Args("-f", "/var/lib/qits-system-runner/client.json").
		Build())
}

// Java: HostRunArgvTest.theSeedCreatesAreTheCliCommandsElementForElement
func TestHostRunTheSeedCreatesAreTheCliCommandsElementForElement(t *testing.T) {
	hrEqual(t, []string{
		"docker", "create", "--label", "qits.bootstrap.temporary=true",
		"--user", "root", "--entrypoint", "bash",
		"--memory", "6g", "--cpu-quota", "400000", "--cpuset-cpus", "0-3",
		"-v", "qits-maven-cache:/cache", "qits/graalvmce-musl-builder:jdk-25",
		"-c", "cd /qits-build",
	}, HostRunCreatedSpec("qits/graalvmce-musl-builder:jdk-25").
		Label("qits.bootstrap.temporary", "true").
		User("root").
		Entrypoint("bash").
		Memory("6g").
		CPUQuota(400000).
		CpusetCpus("0-3").
		Volume("qits-maven-cache:/cache").
		Args("-c", "cd /qits-build").
		Build())
	hrEqual(t, []string{
		"docker", "create", "--label", "qits.bootstrap.temporary=true",
		"--network", "qits-net", "--user", "root",
		"--entrypoint", "sh", "-v", "qits-maven-seed:/repo:ro",
		"maven:3.9-eclipse-temurin-25", "-c", "upload",
	}, HostRunCreatedSpec("maven:3.9-eclipse-temurin-25").
		Label("qits.bootstrap.temporary", "true").
		Network("qits-net").
		User("root").
		Entrypoint("sh").
		Volume("qits-maven-seed:/repo:ro").
		Args("-c", "upload").
		Build())
}

// Java: HostRunArgvTest.aBareCreateIsTheImageAndItsArgument
func TestHostRunABareCreateIsTheImageAndItsArgument(t *testing.T) {
	hrEqual(t, []string{"docker", "create", "qits/platform-access-binary:1", "/qits"},
		HostRunCreatedSpec("qits/platform-access-binary:1").Args("/qits").Build())
}

const hrSrBootstrap = `set -e
mkdir -p /etc/buildkit
printf '%s' "$BUILDKITD_TOML" > /etc/buildkit/buildkitd.toml
exec buildkitd --addr unix:///run/buildkit/buildkitd.sock --addr tcp://0.0.0.0:1234
`

func hrRunnerBuilder(dns []string) HostRunSpec {
	spec := HostRunDetachedSpec("qits-system-runner-buildkitd-r1", hrBuildkit).
		Network("qits-system-runner-build-r1")
	for _, server := range dns {
		spec.DNS(server)
	}
	return spec.Label("qits.system.runner.buildkitd", "0123456789abcdef").
		Privileged().
		Restart("unless-stopped").
		Volume("qits-system-runner-buildkitd-state-r1:/var/lib/buildkit").
		Env("BUILDKITD_TOML", "[worker.oci]\n  gc = true\n").
		Entrypoint("/bin/sh").
		Args("-c", hrSrBootstrap).
		Build()
}

// Java: HostRunArgvTest.theSystemRunnersBuilderIsItsRunArgvElementForElement
func TestHostRunTheSystemRunnersBuilderIsItsRunArgvElementForElement(t *testing.T) {
	tail := []string{
		"--label", "qits.system.runner.buildkitd=0123456789abcdef",
		"--privileged",
		"--restart", "unless-stopped",
		"-v", "qits-system-runner-buildkitd-state-r1:/var/lib/buildkit",
		"-e", "BUILDKITD_TOML=[worker.oci]\n  gc = true\n",
		"--entrypoint", "/bin/sh",
		hrBuildkit,
		"-c", hrSrBootstrap,
	}
	head := []string{
		"docker", "run", "-d", "--name", "qits-system-runner-buildkitd-r1",
		"--network", "qits-system-runner-build-r1",
	}
	hrEqual(t, hrConcat(head, []string{"--dns", "100.96.0.1", "--dns", "192.168.188.1"}, tail),
		hrRunnerBuilder([]string{"100.96.0.1", "192.168.188.1"}))
	hrEqual(t, hrConcat(head, tail), hrRunnerBuilder(nil))
}

// Java: HostRunArgvTest.aDnsOptionIsAnIpLiteralAndNothingWider
// (Java's dns(null) is dns("") here.)
func TestHostRunADnsOptionIsAnIpLiteralAndNothingWider(t *testing.T) {
	hrEqual(t, []string{"docker", "run", "--rm", "--dns", "fd00::1", "alpine"},
		HostRunRemovedSpec("alpine").DNS("fd00::1").Build())
	for _, bad := range []string{"resolver.local", "--privileged", "1.1.1.1 ", ""} {
		hrRefused(t, HostRunRemovedSpec("alpine").DNS(bad).Build(), "Invalid dns server")
	}
}

// Java: HostRunArgvTest.aDetachedContainerIsNamed (Java threw a
// NullPointerException at build; Go refuses at render.)
func TestHostRunADetachedContainerIsNamed(t *testing.T) {
	if argv, err := hrArgv.HostRun(HostRunDetachedSpec("", "alpine:3").Build()); err == nil {
		t.Fatalf("an unnamed detached run rendered %q", argv)
	}
}

// Java: HostRunArgvTest.everyCallerShapedElementIsBelted
func TestHostRunEveryCallerShapedElementIsBelted(t *testing.T) {
	r := func() *HostRunBuilder { return HostRunRemovedSpec("alpine") }
	hrRefused(t, HostRunRemovedSpec("-alpine").Build(), "Invalid image")
	hrRefused(t, r().Name("-x").Build(), "Invalid container reference")
	hrRefused(t, r().Network("--privileged").Build(), "Invalid network")
	hrRefused(t, r().Volume("/host").Build(), "Invalid mount")
	hrRefused(t, r().Volume("vol:relative").Build(), "Invalid mount")
	hrRefused(t, r().Volume("a/b:/x").Build(), "Invalid mount")
	hrRefused(t, r().Volume("/h:/c:ro:x").Build(), "Invalid mount")
	hrRefused(t, r().Volume("/h:/c:R0").Build(), "Invalid mount")
	hrRefused(t, r().Label("a=b", "v").Build(), "Invalid label key")
	hrRefused(t, r().Label("a", "x\ny").Build(), "Invalid label value")
	hrRefused(t, r().Env("A-B", "v").Build(), "Invalid environment key")
	hrRefused(t, r().EnvName("A=B").Build(), "Invalid environment key")
	hrRefused(t, r().Restart("sometimes").Build(), "Invalid restart policy")
	hrRefused(t, r().CapDrop("all").Build(), "Invalid capability")
	hrRefused(t, r().SecurityOpt("-x").Build(), "Invalid security option")
	hrRefused(t, r().Publish("-p").Build(), "Invalid publish")
	hrRefused(t, r().Publish("80 :80").Build(), "Invalid publish")
	hrRefused(t, r().Memory("9 g").Build(), "Invalid memory")
	hrRefused(t, r().CPUQuota(-1).Build(), "Invalid cpu quota")
	hrRefused(t, r().CpusetCpus("-0").Build(), "Invalid cpuset")
	hrRefused(t, r().OomScoreAdj(1001).Build(), "Invalid oom score adj")
	hrRefused(t, r().EnvFile("-f").Build(), "Invalid env file")
	hrRefused(t, r().User("root:-x").Build(), "Invalid user")
	hrRefused(t, r().GroupAdd("-1").Build(), "Invalid group")
	hrRefused(t, r().Workdir("relative").Build(), "Invalid working directory")
	hrRefused(t, r().Entrypoint("sh -c").Build(), "Invalid entrypoint")
}

// Java: HostRunArgvTest.aLegalValueOfEveryKindPasses
func TestHostRunALegalValueOfEveryKindPasses(t *testing.T) {
	argv := hrRender(t, HostRunRemovedSpec("alpine").
		Restart("on-failure:3").
		Publish("[::1]:80:80/tcp").
		Memory("512m").
		OomScoreAdj(-1000).
		User("root").
		Volume("/a/b:/c:ro,z").
		Build())
	for _, want := range []string{"on-failure:3", "[::1]:80:80/tcp", "-1000"} {
		if !slices.Contains(argv, want) {
			t.Errorf("%q lacks %q", argv, want)
		}
	}
}

// Java: HostRunArgvTest.capAddAndDeviceRenderInCallOrder
func TestHostRunCapAddAndDeviceRenderInCallOrder(t *testing.T) {
	hrEqual(t, []string{
		"docker", "run", "-d", "--name", "r", "--network", "qits-net", "--device", "/dev/kmsg",
		"--cap-add", "SYSLOG", "--cap-add", "SYS_ADMIN", "--device", "/dev/fuse:/dev/fuse:rwm",
		"--device", "/dev/sda:/dev/xvda", "--restart", "no", "img:1",
	}, HostRunDetachedSpec("r", "img:1").
		Network("qits-net").
		Device("/dev/kmsg").
		CapAdd("SYSLOG").
		CapAdd("SYS_ADMIN").
		Device("/dev/fuse:/dev/fuse:rwm").
		Device("/dev/sda:/dev/xvda").
		Restart("no").
		Build())
}

// Java: HostRunArgvTest.capAddAndDeviceBeltsRefuseBadValues
// (Java's capAdd(null) is covered by "".)
func TestHostRunCapAddAndDeviceBeltsRefuseBadValues(t *testing.T) {
	for _, bad := range []string{"ALL", "syslog", "-SYSLOG", "SYS ADMIN", "SYS1", ""} {
		hrRefused(t, HostRunRemovedSpec("alpine").CapAdd(bad).Build(), "Invalid capability")
	}
	for _, bad := range []string{
		"/etc/passwd", "kmsg", "-/dev/kmsg", "/dev/../etc/shadow", "/dev/a/../b", "/dev/",
		"/dev/kmsg:rwx", "/dev/kmsg:", "/dev/kmsg:/c:rww", "/dev/kmsg:/c:", "/dev/kmsg:rw:/c",
		"/dev/kmsg:rel", "/dev/k msg", "/dev/kmsg\n", "/dev/kmsg:/a/../b", "/dev/kmsg:/c:rw:x",
	} {
		hrRefused(t, HostRunRemovedSpec("alpine").Device(bad).Build(), "Invalid device")
	}
}

// Java: HostRunArgvTest.aMountOptionRendersTheLongFormVerbatim
func TestHostRunAMountOptionRendersTheLongFormVerbatim(t *testing.T) {
	hrEqual(t, []string{"docker", "create", "--mount", "type=volume,source=x,target=/y,readonly", "alpine"},
		HostRunCreatedSpec("alpine").Mount("type=volume,source=x,target=/y,readonly").Build())
	hrEqual(t, []string{"docker", "create", "--mount", "type=volume,source=x,target=/y", "alpine"},
		HostRunCreatedSpec("alpine").Mount("type=volume,source=x,target=/y").Build())
}

// Java: HostRunArgvTest.aMountOptionRefusesALeadingDashOrAControlCharacter
// (Java's mount(null) is covered by "".)
func TestHostRunAMountOptionRefusesALeadingDashOrAControlCharacter(t *testing.T) {
	for _, bad := range []string{"-x", "type=volume,source=x\ntarget=/y", ""} {
		hrRefused(t, HostRunCreatedSpec("alpine").Mount(bad).Build(), "Invalid mount spec")
	}
}

// Java: HostRunArgvTest.aWidenedLabelKeyIsDockersOwnShapeAndABindsSelinuxModePasses
func TestHostRunAWidenedLabelKeyIsDockersOwnShapeAndABindsSelinuxModePasses(t *testing.T) {
	hrEqual(t, []string{"docker", "run", "--rm", "--label", "io.example/owner=team-a", "alpine"},
		HostRunRemovedSpec("alpine").Label("io.example/owner", "team-a").Build())
	hrEqual(t, []string{"docker", "run", "--rm", "-v", "/a:/b:ro,Z", "alpine"},
		HostRunRemovedSpec("alpine").Volume("/a:/b:ro,Z").Build())
}

// Java: HostRunArgvTest.aLabelKeyStillRefusesWhitespaceAndALeadingDash
func TestHostRunALabelKeyStillRefusesWhitespaceAndALeadingDash(t *testing.T) {
	hrRefused(t, HostRunRemovedSpec("alpine").Label("a b", "v").Build(), "Invalid label key")
	hrRefused(t, HostRunRemovedSpec("alpine").Label("-a", "v").Build(), "Invalid label key")
}
