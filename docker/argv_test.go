package docker

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// Ported from DockerArgvTest: the argvs the system runner issues, asserted
// whole. Tests of builders the runner does not use (runBuildkitd, the
// bootstrap's cp/load/build/tag/push, inspectState, wait, ...) stay in Java
// until their ports; see doc.go.

var (
	argvCS     = MustLabelNamespace("qits.containers.")
	argvRunner = MustLabelNamespace("qits.system.runner.")
	argvWsRun  = MustLabelNamespace("qits.workspaces.runner.")
	dockerArgv = Argv{Binary: "docker"}
)

const (
	argvBootstrap   = "set -e\nexec /tmp/qits-ci-daemon\n"
	argvLease       = "qits-system-runner-lease-l1-r1"
	argvOwnerFilter = "label=qits.system.runner=r1"
)

func i64(v int64) *int64 { return &v }
func iptr(v int) *int    { return &v }
func sptr(v string) *string {
	return &v
}

func ciStep() ContainerSpec {
	return ContainerSpec{
		Image:            "maven:3.9",
		Network:          "qits-net",
		Aliases:          []string{"ci-step-1"},
		AddHosts:         []string{"host.docker.internal:host-gateway"},
		ExtraLabels:      map[string]string{"qits.ci.run": "run-1"},
		VolumeMounts:     []VolumeMount{{"qits-ci-run-1", "/work"}},
		SharedMounts:     []SharedMount{{"qits_shared_m2", "/caches/m2"}},
		HostDockerSocket: true,
		Security: SecurityPosture{CapDropAll: true, NoNewPrivileges: true, Memory: "4g", MemorySwap: "4g",
			PidsLimit: i64(2048), Cpus: "2", OomScoreAdj: iptr(1000)},
		Env:          map[string]string{"QITS_CI_SHA": "cafebabe", "QITS_CI_DAEMON_ID": "daemon-7"},
		Entrypoint:   []string{"/bin/sh"},
		Args:         []string{"-c", argvBootstrap},
		ExplicitName: "qits-ci-abc-0",
		User:         "build",
	}
}

func ciLabels(t *testing.T, ns LabelNamespace) map[string]string {
	t.Helper()
	labels, err := ns.ForContainer("qits-ci", "step", "run-1", "row-1", "instance-1")
	if err != nil {
		t.Fatal(err)
	}
	return labels
}

// must answers an argv the builder rendered: must(t)(builder(...)).
func must(t *testing.T) func([]string, error) []string {
	return func(argv []string, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatalf("refused: %v", err)
		}
		return argv
	}
}

func eqArgv(t *testing.T, want, got []string) {
	t.Helper()
	if !slices.Equal(want, got) {
		t.Fatalf("argv\n got  %q\n want %q", got, want)
	}
}

// refusedWith asserts a refusal whose message starts with prefix:
// refusedWith(t, prefix)(builder(...)).
func refusedWith(t *testing.T, prefix string) func([]string, error) {
	return func(_ []string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("not refused, want %q", prefix)
		}
		if !errors.Is(err, ErrRefused) {
			t.Fatalf("%v is not a refusal", err)
		}
		if !strings.HasPrefix(err.Error(), prefix) {
			t.Fatalf("refused with %q, want prefix %q", err.Error(), prefix)
		}
	}
}

// refused asserts any refusal: refused(t)(builder(...)).
func refused(t *testing.T) func([]string, error) {
	return func(_ []string, err error) {
		t.Helper()
		if !errors.Is(err, ErrRefused) {
			t.Fatalf("want a refusal, got %v", err)
		}
	}
}

func renderRun(t *testing.T, spec ContainerSpec, policy LifecyclePolicy) []string {
	t.Helper()
	return must(t)(dockerArgv.Run(argvCS, "qits-ci-abc-0", spec, ciLabels(t, argvCS), policy, CreateOptions{}))
}

func without(argv []string, from, to int) []string {
	return slices.Concat(argv[:from], argv[to:])
}

func labelsOf(argv []string) []string {
	var out []string
	for i := 0; i < len(argv)-1; i++ {
		if argv[i] == "--label" {
			out = append(out, argv[i+1])
		}
	}
	return out
}

// Java: DockerArgvTest.rendersTheWholeEphemeralStepArgv
func TestRendersTheWholeEphemeralStepArgv(t *testing.T) {
	eqArgv(t, []string{
		"docker", "run", "-d", "--name", "qits-ci-abc-0", "--network", "qits-net",
		"--network-alias", "ci-step-1", "--add-host=host.docker.internal:host-gateway",
		"--user", "build",
		"--label", "qits.ci.run=run-1",
		"--label", "qits.containers.instance=instance-1",
		"--label", "qits.containers.managed=container",
		"--label", "qits.containers.owner=qits-ci",
		"--label", "qits.containers.ref=run-1",
		"--label", "qits.containers.row=row-1",
		"--label", "qits.containers.workload=step",
		"--security-opt=no-new-privileges", "--cap-drop=ALL",
		"--memory", "4g", "--memory-swap", "4g", "--pids-limit", "2048", "--cpus", "2",
		"--oom-score-adj", "1000",
		"-v", "qits-ci-run-1:/work", "-v", "qits_shared_m2:/caches/m2",
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-e", "QITS_CI_DAEMON_ID=daemon-7", "-e", "QITS_CI_SHA=cafebabe",
		"--entrypoint", "/bin/sh", "maven:3.9", "-c", argvBootstrap,
	}, renderRun(t, ciStep(), Ephemeral(6*time.Hour)))
}

// Java: DockerArgvTest.dnsServersRenderOneFlagPerEntryRightAfterAddHost
func TestDNSServersRenderOneFlagPerEntryRightAfterAddHost(t *testing.T) {
	spec := ciStep()
	spec.DNS = []string{"8.8.8.8", "2001:4860:4860::8888"}
	argv := renderRun(t, spec, Ephemeral(0))
	addHost := slices.Index(argv, "--add-host=host.docker.internal:host-gateway")
	eqArgv(t, []string{"--dns", "8.8.8.8", "--dns", "2001:4860:4860::8888", "--user"}, argv[addHost+1:addHost+6])
	eqArgv(t, renderRun(t, ciStep(), Ephemeral(0)), without(argv, addHost+1, addHost+5))
}

// Java: DockerArgvTest.devicesAndGroupsRenderRightAfterUserAndNothingElseMoves
func TestDevicesAndGroupsRenderRightAfterUserAndNothingElseMoves(t *testing.T) {
	spec := ciStep()
	spec.Devices = []string{"/dev/kvm", "/dev/dri/renderD128"}
	spec.GroupAdd = []string{"kvm", "109"}
	argv := renderRun(t, spec, Ephemeral(0))
	user := slices.Index(argv, "--user")
	eqArgv(t, []string{"--device", "/dev/kvm", "--device", "/dev/dri/renderD128", "--group-add", "kvm",
		"--group-add", "109"}, argv[user+2:user+10])
	eqArgv(t, renderRun(t, ciStep(), Ephemeral(0)), without(argv, user+2, user+10))
}

// qits-5317: the shared memory's size right after the groups, only when set.
func TestShmSizeRendersOnlyWhenSetAndIsBelted(t *testing.T) {
	spec := ciStep()
	spec.GroupAdd = []string{"kvm"}
	spec.ShmSize = "1g"
	argv := renderRun(t, spec, Ephemeral(0))
	at := slices.Index(argv, "--shm-size")
	if at < 0 || argv[at+1] != "1g" || argv[at-1] != "kvm" {
		t.Fatal(argv)
	}
	spec.ShmSize = ""
	eqArgv(t, renderRun(t, spec, Ephemeral(0)), without(argv, at, at+2))
	for _, bad := range []string{"-1g", "1t", "1 g", " ", "g", "1g --privileged"} {
		spec.ShmSize = bad
		if err := spec.Validate(); !errors.Is(err, ErrRefused) {
			t.Errorf("shm size %q: %v", bad, err)
		}
	}
}

// qits-5474: a directory in memory that programs run from, right after the
// shared memory's size.
func TestTmpfsRendersOnlyWhenSetAndIsBelted(t *testing.T) {
	spec := ciStep()
	spec.ShmSize = "1g"
	spec.Tmpfs = []Tmpfs{{ContainerPath: "/go-tmp", Size: "2g"}}
	argv := renderRun(t, spec, Ephemeral(0))
	at := slices.Index(argv, "--tmpfs")
	if at < 0 || argv[at+1] != "/go-tmp:rw,exec,nosuid,nodev,mode=1777,size=2g" || argv[at-1] != "1g" {
		t.Fatal(argv)
	}
	spec.Tmpfs = nil
	eqArgv(t, renderRun(t, spec, Ephemeral(0)), without(argv, at, at+2))
	for _, bad := range []Tmpfs{{"/go-tmp", ""}, {"/go-tmp", "2g,mode=0"}, {"go-tmp", "2g"}, {"/go-tmp:exec", "2g"}, {"", "2g"}} {
		spec.Tmpfs = []Tmpfs{bad}
		if err := spec.Validate(); !errors.Is(err, ErrRefused) {
			t.Errorf("tmpfs %q: %v", bad, err)
		}
	}
}

// Java: DockerArgvTest.aSpecWithNoDevicesOrGroupsRendersNeitherFlag
func TestASpecWithNoDevicesOrGroupsRendersNeitherFlag(t *testing.T) {
	argv := renderRun(t, ciStep(), Ephemeral(0))
	if slices.Contains(argv, "--device") || slices.Contains(argv, "--group-add") {
		t.Fatal(argv)
	}
}

// Java: DockerArgvTest.devicesAndGroupsAreBelted
func TestDevicesAndGroupsAreBelted(t *testing.T) {
	for _, bad := range []string{"dev/kvm", "/dev/kvm:/x", "/dev/kv m", "", "-/dev/kvm"} {
		spec := ciStep()
		spec.Devices = []string{bad}
		if err := spec.Validate(); !errors.Is(err, ErrRefused) {
			t.Errorf("device %q: %v", bad, err)
		}
	}
	for _, bad := range []string{"-kvm", "kvm:rw", "", "KVM"} {
		spec := ciStep()
		spec.GroupAdd = []string{bad}
		if err := spec.Validate(); !errors.Is(err, ErrRefused) {
			t.Errorf("group %q: %v", bad, err)
		}
	}
}

// Java: DockerArgvTest.aSpecWithNoDnsRendersNoDnsFlagAtAll
func TestASpecWithNoDNSRendersNoDNSFlagAtAll(t *testing.T) {
	if slices.Contains(renderRun(t, ciStep(), Ephemeral(0)), "--dns") {
		t.Fatal("a spec with no dns entries must render no --dns flag")
	}
}

// Java: DockerArgvTest.theSocketMountIsTheOnlyDifferenceBetweenAskingAndNotAsking
func TestTheSocketMountIsTheOnlyDifferenceBetweenAskingAndNotAsking(t *testing.T) {
	with := renderRun(t, ciStep(), Ephemeral(0))
	spec := ciStep()
	spec.HostDockerSocket = false
	mount := slices.Index(with, "/var/run/docker.sock:/var/run/docker.sock")
	if mount <= 0 || with[mount-1] != "-v" {
		t.Fatal(with)
	}
	eqArgv(t, renderRun(t, spec, Ephemeral(0)), without(with, mount-1, mount+1))
	if !slices.Contains(with, "--cap-drop=ALL") || !slices.Contains(with, "--security-opt=no-new-privileges") {
		t.Fatal(with)
	}
}

// Java: DockerArgvTest.theSocketsGroupIsJoinedBesideTheBindAndNowhereElse
func TestTheSocketsGroupIsJoinedBesideTheBindAndNowhereElse(t *testing.T) {
	joined := must(t)(dockerArgv.Run(argvCS, "qits-ci-abc-0", ciStep(), ciLabels(t, argvCS), Ephemeral(0),
		CreateOptions{SocketGroup: "993"}))
	mount := slices.Index(joined, "/var/run/docker.sock:/var/run/docker.sock")
	eqArgv(t, []string{"-v", "/var/run/docker.sock:/var/run/docker.sock", "--group-add", "993"}, joined[mount-1:mount+3])
	eqArgv(t, renderRun(t, ciStep(), Ephemeral(0)), without(joined, mount+1, mount+3))
}

// Java: DockerArgvTest.aWorkloadWithNoSocketJoinsNoGroupWhateverTheHostsIs
func TestAWorkloadWithNoSocketJoinsNoGroupWhateverTheHostsIs(t *testing.T) {
	spec := ciStep()
	spec.HostDockerSocket = false
	argv := must(t)(dockerArgv.Run(argvCS, "qits-ci-abc-0", spec, ciLabels(t, argvCS), Ephemeral(0),
		CreateOptions{SocketGroup: "993"}))
	if slices.Contains(argv, "--group-add") || slices.Contains(argv, "993") {
		t.Fatal(argv)
	}
}

// Java: DockerArgvTest.aGroupThatCouldReadAsAFlagIsRefused
func TestAGroupThatCouldReadAsAFlagIsRefused(t *testing.T) {
	refused(t)(dockerArgv.Run(argvCS, "qits-ci-abc-0", ciStep(), ciLabels(t, argvCS), Ephemeral(0),
		CreateOptions{SocketGroup: "-rf"}))
}

// Java: DockerArgvTest.aSpecThatAskedForNoSocketSeesNoSocketAtAll
func TestASpecThatAskedForNoSocketSeesNoSocketAtAll(t *testing.T) {
	spec := ciStep()
	spec.HostDockerSocket = false
	for _, element := range renderRun(t, spec, Ephemeral(0)) {
		if strings.Contains(element, "docker.sock") {
			t.Fatalf("no workload may see a socket it did not ask for: %s", element)
		}
	}
}

// Java: DockerArgvTest.aSpecThatNamedNoUserRendersNoUserFlagAtAll and
// theUserFlagIsTheOnlyDifferenceBetweenNamingOneAndNot
func TestTheUserFlagIsTheOnlyDifferenceBetweenNamingOneAndNot(t *testing.T) {
	with := renderRun(t, ciStep(), Ephemeral(0))
	spec := ciStep()
	spec.User = ""
	none := renderRun(t, spec, Ephemeral(0))
	if slices.Contains(none, "--user") || slices.Contains(none, "build") {
		t.Fatal(none)
	}
	flag := slices.Index(with, "--user")
	if flag <= 0 || with[flag+1] != "build" {
		t.Fatal(with)
	}
	eqArgv(t, none, without(with, flag, flag+2))
}

// Java: DockerArgvTest.aHostileUserNeverReachesTheArgv
func TestAHostileUserNeverReachesTheArgv(t *testing.T) {
	for _, hostile := range []string{"build:root", "-u", "Build", "root user", ""} {
		if _, err := RequireUser(hostile); !errors.Is(err, ErrRefused) {
			t.Errorf("%q accepted", hostile)
		}
	}
	if err := (ContainerSpec{Image: "img", Network: "qits-net", User: "build:root"}).Validate(); err == nil {
		t.Fatal("build:root accepted")
	}
	if u, err := RequireUser("1001"); err != nil || u != "1001" {
		t.Fatal(u, err)
	}
}

// Java: DockerArgvTest.aSecurityWithNoOomScoreAdjRendersNoFlagAtAll
func TestASecurityWithNoOomScoreAdjRendersNoFlagAtAll(t *testing.T) {
	spec := ciStep()
	spec.Security.OomScoreAdj = nil
	if slices.Contains(renderRun(t, spec, Ephemeral(0)), "--oom-score-adj") {
		t.Fatal("rendered --oom-score-adj")
	}
}

// Java: DockerArgvTest.aSpecThatAskedForNoInitRendersNoInitFlagAtAll and
// theInitFlagIsTheOnlyDifferenceBetweenAskingForItAndNot
func TestTheInitFlagIsTheOnlyDifferenceBetweenAskingForItAndNot(t *testing.T) {
	none := renderRun(t, ciStep(), Ephemeral(0))
	if slices.Contains(none, "--init") {
		t.Fatal(none)
	}
	spec := ciStep()
	spec.Init = true
	with := renderRun(t, spec, Ephemeral(0))
	if with[2] != "-d" || with[3] != "--init" {
		t.Fatal(with)
	}
	eqArgv(t, none, without(with, 3, 4))
}

// Java: DockerArgvTest.ephemeralRendersNoRestartPolicyAndRefusesRecreate
func TestEphemeralRendersNoRestartPolicyAndRefusesRecreate(t *testing.T) {
	policy := Ephemeral(6 * time.Hour)
	if slices.Contains(renderRun(t, ciStep(), policy), "--restart") || policy.RestartsUnlessStopped() ||
		policy.Recreatable() {
		t.Fatal("ephemeral restarts")
	}
}

// Java: DockerArgvTest.theLongLivedPoliciesRenderUnlessStopped
func TestTheLongLivedPoliciesRenderUnlessStopped(t *testing.T) {
	for _, policy := range []LifecyclePolicy{IdleStop(4 * time.Hour), ExplicitLifetime()} {
		argv := renderRun(t, ciStep(), policy)
		flag := slices.Index(argv, "--restart")
		if flag <= 0 || argv[flag+1] != "unless-stopped" || !policy.RestartsUnlessStopped() || !policy.Recreatable() {
			t.Fatalf("%v -> %q", policy.Type, argv)
		}
	}
	refusedWith(t, "Invalid lifecycle policy: no type")(dockerArgv.Run(argvCS, "c", ciStep(), nil, LifecyclePolicy{}, CreateOptions{}))
}

// Java: DockerArgvTest.nothingThisClassRendersEverCarriesRm (the ported builders)
func TestNothingThisClassRendersEverCarriesRm(t *testing.T) {
	owner := map[string]string{argvCS.Owner(): "qits-ci"}
	everything := [][]string{
		renderRun(t, ciStep(), Ephemeral(0)),
		renderRun(t, ciStep(), IdleStop(4*time.Hour)),
		renderRun(t, ciStep(), ExplicitLifetime()),
		must(t)(dockerArgv.Stop("c")),
		must(t)(dockerArgv.Rm("c")),
		must(t)(dockerArgv.LogsTail("c", 200)),
		dockerArgv.PsByLabels(owner),
		must(t)(dockerArgv.Pull("maven:3.9")),
		must(t)(dockerArgv.VolumeCreate(argvCS, VolumeSpec{Name: "v"}, nil)),
		must(t)(dockerArgv.VolumeRm("v")),
		dockerArgv.VolumeLsByLabels(owner),
	}
	for _, argv := range everything {
		if slices.Contains(argv, "--rm") {
			t.Fatal(argv)
		}
	}
}

// Java: DockerArgvTest.theLabelSetIsCompleteAndSorted
func TestTheLabelSetIsCompleteAndSorted(t *testing.T) {
	eqArgv(t, []string{
		"qits.ci.run=run-1",
		"qits.containers.instance=instance-1",
		"qits.containers.managed=container",
		"qits.containers.owner=qits-ci",
		"qits.containers.ref=run-1",
		"qits.containers.row=row-1",
		"qits.containers.workload=step",
	}, labelsOf(renderRun(t, ciStep(), Ephemeral(0))))
}

// Java: DockerArgvTest.theSmallCommandsAreWhatTheySay (the ported builders)
func TestTheSmallCommandsAreWhatTheySay(t *testing.T) {
	eqArgv(t, []string{"docker", "start", "c"}, must(t)(dockerArgv.Start("c")))
	eqArgv(t, []string{"docker", "stop", "c"}, must(t)(dockerArgv.Stop("c")))
	eqArgv(t, []string{"docker", "rm", "-f", "c"}, must(t)(dockerArgv.Rm("c")))
	eqArgv(t, []string{"docker", "logs", "--tail", "200", "c"}, must(t)(dockerArgv.LogsTail("c", 200)))
	eqArgv(t, []string{"docker", "pull", "maven:3.9"}, must(t)(dockerArgv.Pull("maven:3.9")))
	eqArgv(t, []string{"docker", "volume", "rm", "v"}, must(t)(dockerArgv.VolumeRm("v")))
	refusedWith(t, "Invalid log tail")(dockerArgv.LogsTail("c", 0))
}

const argvJSONLines = "{{json .}}"

// Java: DockerArgvTest.theHostReadsAreTheSystemServicesElementForElement
func TestTheHostReadsAreTheSystemServicesElementForElement(t *testing.T) {
	eqArgv(t, []string{"docker", "info", "--format", argvJSONLines}, dockerArgv.Info(argvJSONLines))
	eqArgv(t, []string{"docker", "system", "df", "--format", argvJSONLines}, dockerArgv.SystemDfFormat(argvJSONLines))
	eqArgv(t, []string{"/tmp/fake-docker/docker", "version", "--format", "{{.Server.Version}}"},
		Argv{Binary: "/tmp/fake-docker/docker"}.Version("{{.Server.Version}}"))
	eqArgv(t, []string{"docker", "info"}, dockerArgv.Info(""))
	eqArgv(t, []string{"docker", "version"}, dockerArgv.Version(""))
	eqArgv(t, []string{"docker", "system", "df", "--format", DiskUsageFormat}, dockerArgv.SystemDf())
}

// Java: DockerArgvTest.theNodeListingsAreTheSystemServicesElementForElement (the ported builders)
func TestTheNodeListingsAreTheSystemServicesElementForElement(t *testing.T) {
	eqArgv(t, []string{"docker", "ps", "-a", "--no-trunc", "--format", argvJSONLines}, dockerArgv.Ps(true, true, argvJSONLines))
	eqArgv(t, []string{"docker", "ps", "--no-trunc", "--format", argvJSONLines}, dockerArgv.Ps(false, true, argvJSONLines))
	eqArgv(t, []string{"docker", "ps"}, dockerArgv.Ps(false, false, ""))
	eqArgv(t, []string{"docker", "image", "ls", "--no-trunc", "--format", argvJSONLines}, dockerArgv.ImageLsFormat(argvJSONLines))
	eqArgv(t, []string{"docker", "volume", "ls", "--format", argvJSONLines}, dockerArgv.VolumeLs(argvJSONLines))
}

// Java: DockerArgvTest.aContainerIsInspectedByAReferenceSomebodyTyped (the ported builders)
func TestAContainerIsInspectedByAReferenceSomebodyTyped(t *testing.T) {
	eqArgv(t, []string{"docker", "container", "inspect", "cid"}, must(t)(dockerArgv.ContainerInspect("cid", "")))
	eqArgv(t, []string{"docker", "container", "inspect", "--format", "{{.Id}}|{{.State.Running}}|{{.Name}}",
		"dev-qits-ci.1.abc"},
		must(t)(dockerArgv.ContainerInspect("dev-qits-ci.1.abc", "{{.Id}}|{{.State.Running}}|{{.Name}}")))
}

// Java: DockerArgvTest.theSweepsListingAndRemovalAreTheSystemServices
func TestTheSweepsListingAndRemovalAreTheSystemServices(t *testing.T) {
	eqArgv(t, []string{"docker", "ps", "-aq", "--filter", "label=qits.system.owner=qits-platform-system"},
		dockerArgv.PsByLabels(map[string]string{"qits.system.owner": "qits-platform-system"}))
	eqArgv(t, []string{"docker", "rm", "-f", "a", "b"}, must(t)(dockerArgv.RmReferences([]string{"a", "b"})))
	eqArgv(t, []string{"docker", "rm", "-f", "qits-system-glances-11111111-2222-3333-4444-555555555555"},
		must(t)(dockerArgv.RmReferences([]string{"qits-system-glances-11111111-2222-3333-4444-555555555555"})))
	refusedWith(t, "Invalid rm: no container named")(dockerArgv.RmReferences(nil))
	refused(t)(dockerArgv.RmReferences([]string{"a", "-f"}))
	glances := "mirror.dev.localhost:8080/hub/nicolargo/glances:4.5.6-full"
	eqArgv(t, []string{"docker", "pull", glances}, must(t)(dockerArgv.Pull(glances)))
}

// Java: DockerArgvTest.anImplausibleReferenceNeverReachesAnArgv (the ported builders)
func TestAnImplausibleReferenceNeverReachesAnArgv(t *testing.T) {
	refused(t)(dockerArgv.ContainerInspect("--privileged", ""))
}

// Java: DockerArgvTest.theBootstrapReadsAreTheClisElementForElement
func TestTheBootstrapReadsAreTheClisElementForElement(t *testing.T) {
	eqArgv(t, []string{"docker", "version"}, dockerArgv.Version(""))
	eqArgv(t, []string{"docker", "info", "--format", "{{.Swarm.LocalNodeState}} {{.Swarm.ControlAvailable}}"},
		dockerArgv.Info("{{.Swarm.LocalNodeState}} {{.Swarm.ControlAvailable}}"))
	eqArgv(t, []string{"docker", "image", "inspect", "-f", "{{.Id}}", "qits/ci:latest"},
		must(t)(dockerArgv.ImageInspect("qits/ci:latest", "{{.Id}}")))
	eqArgv(t, []string{"docker", "inspect", "--type", "container", "-f", "{{.Name}}", "0123456789ab"},
		must(t)(dockerArgv.InspectTypeContainer("0123456789ab", "{{.Name}}")))
	networks := "{{range $net, $_ := .NetworkSettings.Networks}}{{$net}} {{end}}"
	eqArgv(t, []string{"docker", "inspect", "-f", networks, "qits-bootstrap-progress"},
		must(t)(dockerArgv.Inspect("qits-bootstrap-progress", networks)))
	eqArgv(t, []string{"docker", "network", "inspect", "-f", "{{.Driver}}", "qits-net"},
		must(t)(dockerArgv.NetworkInspect("qits-net", "{{.Driver}}")))
	eqArgv(t, []string{"docker", "ps", "-a", "--format", "{{.Names}}"}, dockerArgv.Ps(true, false, "{{.Names}}"))
	eqArgv(t, []string{"docker", "ps", "-a", "--filter", "label=qits.system.runner.process=7c1d2f0e",
		"--format", "{{.Names}} {{.State}}"},
		must(t)(dockerArgv.PsFiltered(true, []string{"label=qits.system.runner.process=7c1d2f0e"}, "{{.Names}} {{.State}}")))
	eqArgv(t, []string{"docker", "logs", "--timestamps", "--since", "2026-11-16T10:00:00Z", "qits_qits-ci.1.x"},
		must(t)(dockerArgv.LogsSince("qits_qits-ci.1.x", "2026-11-16T10:00:00Z")))
	eqArgv(t, []string{"docker", "images", "--format", "{{.Repository}}:{{.Tag}}"},
		dockerArgv.Images("{{.Repository}}:{{.Tag}}"))
	eqArgv(t, []string{"docker", "buildx", "ls"}, dockerArgv.BuildxLs())
	eqArgv(t, []string{"docker", "volume", "ls", "-q", "-f", "dangling=true"}, dockerArgv.VolumeLsDanglingShort())
	eqArgv(t, []string{"docker", "volume", "ls", "-q"}, dockerArgv.VolumeLsByLabels(nil))
	eqArgv(t, []string{"docker", "volume", "inspect", "qits-system-runner-state-7c1d2f0e"},
		must(t)(dockerArgv.VolumeInspect("qits-system-runner-state-7c1d2f0e")))
}

// Java: DockerArgvTest.theBootstrapContainerLifecycleIsTheClisElementForElement
func TestTheBootstrapContainerLifecycleIsTheClisElementForElement(t *testing.T) {
	cid := "4f3c2b1a0e9d8c7b6a5f4e3d2c1b0a9f8e7d6c5b4a3f2e1d0c9b8a7f6e5d4c3b"
	eqArgv(t, []string{"docker", "cp", "/src/.exports/qits-runner@1/.", cid + ":/src@1"},
		must(t)(dockerArgv.CpIn("/src/.exports/qits-runner@1/.", cid, "/src@1")))
	eqArgv(t, []string{"docker", "cp", cid + ":/qits", "/w/.qits-bootstrap/qits"},
		must(t)(dockerArgv.CpOut(cid, "/qits", "/w/.qits-bootstrap/qits")))
	eqArgv(t, []string{"docker", "start", "-a", cid}, must(t)(dockerArgv.StartAttached(cid)))
	eqArgv(t, []string{"docker", "rm", cid}, must(t)(dockerArgv.RmStopped(cid)))
	eqArgv(t, []string{"docker", "rm", "-f", cid}, must(t)(dockerArgv.RmReferences([]string{cid})))
	eqArgv(t, []string{"docker", "start", "qits-system-runner-7c1d2f0e-2026.1023.112622"},
		must(t)(dockerArgv.StartByReference("qits-system-runner-7c1d2f0e-2026.1023.112622")))
	eqArgv(t, []string{"docker", "start", "qits-buildkitd"}, must(t)(dockerArgv.Start("qits-buildkitd")))
	eqArgv(t, []string{"docker", "logs", "--tail", "20", "qits-system-runner-7c1d2f0e-2026.1023.112622"},
		must(t)(dockerArgv.LogsTailByReference("qits-system-runner-7c1d2f0e-2026.1023.112622", 20)))
}

// Java: DockerArgvTest.theBootstrapImageCommandsAreTheClisElementForElement
func TestTheBootstrapImageCommandsAreTheClisElementForElement(t *testing.T) {
	eqArgv(t, []string{"docker", "load", "-i", "/tmp/qits-scratch/image-1/image.tar"},
		must(t)(dockerArgv.Load("/tmp/qits-scratch/image-1/image.tar")))
	eqArgv(t, []string{"docker", "build", "-f", "/src/cli/docker/Dockerfile", "-t", "qits-bootstrap:abc", "/src/cli"},
		must(t)(dockerArgv.Build("/src/cli/docker/Dockerfile", "qits-bootstrap:abc", "/src/cli")))
	eqArgv(t, []string{"docker", "tag", "qits/build-images/ci-slot:latest",
		"registry.qits.qits-dev.eu/qits/build-images/ci-slot:latest"},
		must(t)(dockerArgv.Tag("qits/build-images/ci-slot:latest",
			"registry.qits.qits-dev.eu/qits/build-images/ci-slot:latest")))
	// The global --config BEFORE the verb: docker --config <dir> push <ref>.
	ref := "registry.qits.qits-dev.eu/qits/build-images/ci-base:latest"
	eqArgv(t, []string{"docker", "--config", "/tmp/qits-push-1", "push", ref},
		must(t)(dockerArgv.Push("/tmp/qits-push-1", ref)))
	eqArgv(t, []string{"docker", "--config", "/tmp/qits-pull-1", "pull", ref},
		must(t)(dockerArgv.PullWithConfig("/tmp/qits-pull-1", ref)))
	eqArgv(t, []string{"docker", "push", ref}, must(t)(dockerArgv.Push("", ref)))
	eqArgv(t, must(t)(dockerArgv.Pull(ref)), must(t)(dockerArgv.PullWithConfig("", ref)))
	// Forced, one reference per call there.
	eqArgv(t, []string{"docker", "rmi", "-f", "qits/ci:latest"}, must(t)(dockerArgv.RmiForce([]string{"qits/ci:latest"})))
	eqArgv(t, []string{"docker", "buildx", "rm", "qits-bootstrap-builder-v4"},
		must(t)(dockerArgv.BuildxRm("qits-bootstrap-builder-v4")))
}

// Java: DockerArgvTest.theBootstrapVolumeAndNetworkCommandsAreTheClisElementForElement
func TestTheBootstrapVolumeAndNetworkCommandsAreTheClisElementForElement(t *testing.T) {
	eqArgv(t, []string{"docker", "volume", "create", "qits-buildkitd-state"},
		must(t)(dockerArgv.VolumeCreateNamed("qits-buildkitd-state")))
	eqArgv(t, []string{"docker", "volume", "rm", "qits_shared_m2"}, must(t)(dockerArgv.VolumeRm("qits_shared_m2")))
	eqArgv(t, []string{"docker", "network", "connect", "qits-net", "0123456789ab"},
		must(t)(dockerArgv.NetworkConnect("qits-net", "0123456789ab")))
	eqArgv(t, []string{"docker", "network", "disconnect", "qits-net", "qits-bootstrap-progress"},
		must(t)(dockerArgv.NetworkDisconnect("qits-net", "qits-bootstrap-progress")))
	eqArgv(t, []string{"docker", "network", "rm", "qits_default"}, must(t)(dockerArgv.NetworkRm("qits_default")))
}

// Java: DockerArgvTest.theBootstrapCommandsBeltWhatTheyAreHanded
func TestTheBootstrapCommandsBeltWhatTheyAreHanded(t *testing.T) {
	refused(t)(dockerArgv.ImageInspect("-x", "{{.Id}}"))
	refused(t)(dockerArgv.InspectTypeContainer("a b", "{{.Id}}"))
	refused(t)(dockerArgv.Inspect("--all", "{{.Id}}"))
	refused(t)(dockerArgv.NetworkInspect("a:b", "x"))
	refused(t)(dockerArgv.PsFiltered(true, []string{"a\nb"}, ""))
	refused(t)(dockerArgv.LogsSince("x", "--follow"))
	refused(t)(dockerArgv.StartAttached("-x"))
	refused(t)(dockerArgv.StartByReference("a/b"))
	refused(t)(dockerArgv.RmStopped("-f"))
	refused(t)(dockerArgv.Tag("a", "-b"))
	refused(t)(dockerArgv.Load("-i"))
	refused(t)(dockerArgv.Load("evil:/x"))
	refused(t)(dockerArgv.Build("f", "t", "-"))
	refused(t)(dockerArgv.Push("--debug", "a/b:c"))
	refused(t)(dockerArgv.PullWithConfig("/d", "a b"))
	refused(t)(dockerArgv.PullWithConfig("--debug", "a/b:c"))
	refused(t)(dockerArgv.CpIn("/h", "c", "rel"))
	refused(t)(dockerArgv.CpIn("/h", "c", "/a:b"))
	refused(t)(dockerArgv.CpOut("-c", "/a", "/h"))
	refused(t)(dockerArgv.CpOut("c", "/a", ""))
	refused(t)(dockerArgv.RmiForce(nil))
	refused(t)(dockerArgv.RmiForce([]string{"-a"}))
	refused(t)(dockerArgv.BuildxRm("-f"))
	refused(t)(dockerArgv.VolumeCreateNamed("a/b"))
	refused(t)(dockerArgv.VolumeInspect("-v"))
	refused(t)(dockerArgv.NetworkDisconnect("net", "-f"))
	refused(t)(dockerArgv.NetworkRm("-f"))
	// A relative host path is fine where it carries no colon, and a colon is fine on an absolute or
	// dot-relative path: docker's own rule for telling a local path from container:path.
	for _, path := range []string{"./a:b", "/a:b", "image.tar"} {
		argv := must(t)(dockerArgv.Load(path))
		if argv[len(argv)-1] != path {
			t.Fatalf("load %q rendered %q", path, argv)
		}
	}
}

// Java: DockerArgvTest.listingsRenderOneFilterPerLabelInASortedOrder
func TestListingsRenderOneFilterPerLabelInASortedOrder(t *testing.T) {
	eqArgv(t, []string{"docker", "ps", "-aq", "--filter", "label=qits.containers.owner=qits-ci", "--filter",
		"label=qits.containers.workload=step"},
		dockerArgv.PsByLabels(map[string]string{argvCS.Workload(): "step", argvCS.Owner(): "qits-ci"}))
	eqArgv(t, []string{"docker", "volume", "ls", "-q", "--filter", "label=qits.containers.owner=qits-ci"},
		dockerArgv.VolumeLsByLabels(map[string]string{argvCS.Owner(): "qits-ci"}))
}

// Java: DockerArgvTest.aVolumeIsCreatedWithItsLabelsSorted
func TestAVolumeIsCreatedWithItsLabelsSorted(t *testing.T) {
	labels, err := argvCS.ForVolume("qits-ci", "workspace", "ws-1")
	if err != nil {
		t.Fatal(err)
	}
	eqArgv(t, []string{"docker", "volume", "create",
		"--label", "qits.containers.managed=volume", "--label", "qits.containers.owner=qits-ci",
		"--label", "qits.containers.ref=ws-1", "--label", "qits.containers.workload=workspace", "qits-ws-1"},
		must(t)(dockerArgv.VolumeCreate(argvCS, VolumeSpec{Name: "qits-ws-1"}, labels)))
}

// Java: DockerArgvTest.anOptionShapedImageIsRefusedBeforeAnyDockerCall
func TestAnOptionShapedImageIsRefusedBeforeAnyDockerCall(t *testing.T) {
	for _, image := range []string{"--privileged", "  "} {
		if err := (ContainerSpec{Image: image}).Validate(); !errors.Is(err, ErrRefused) {
			t.Errorf("%q: %v", image, err)
		}
	}
	refused(t)(dockerArgv.Pull("--privileged"))
}

// Java: DockerArgvTest.aHostileEnvironmentKeyIsRefused
func TestAHostileEnvironmentKeyIsRefused(t *testing.T) {
	spec := ContainerSpec{Image: "img", Network: "qits-net", Env: map[string]string{"PATH=/evil ANY": "x"}}
	if err := spec.Validate(); !errors.Is(err, ErrRefused) {
		t.Fatal(err)
	}
}

// Java: DockerArgvTest.anExtraLabelMayNotCollideWithTheServicesOwnNamespace
func TestAnExtraLabelMayNotCollideWithTheServicesOwnNamespace(t *testing.T) {
	spec := ContainerSpec{Image: "img", Network: "qits-net", ExtraLabels: map[string]string{argvCS.Owner(): "somebody-else"}}
	_, err := dockerArgv.Run(argvCS, "qits-ct-x", spec, ciLabels(t, argvCS), Ephemeral(0), CreateOptions{})
	if err == nil || !strings.Contains(err.Error(), "qits.containers.") {
		t.Fatal(err)
	}
}

// Java: DockerArgvTest.aMountPathMayNotForgeAMountsOwnFields
func TestAMountPathMayNotForgeAMountsOwnFields(t *testing.T) {
	for _, path := range []string{"/work:ro", "relative/path"} {
		spec := ContainerSpec{Image: "img", VolumeMounts: []VolumeMount{{"v", path}}}
		if err := spec.Validate(); !errors.Is(err, ErrRefused) {
			t.Errorf("%q: %v", path, err)
		}
	}
}

// Java: DockerArgvTest.aHostnameIsRefusedAsADnsServerAndLiteralsAreNot
func TestAHostnameIsRefusedAsADNSServerAndLiteralsAreNot(t *testing.T) {
	for _, literal := range []string{"8.8.8.8", "1.1.1.1", "::1", "2001:4860:4860::8888", "fe80::1", "::ffff:10.0.0.1"} {
		if got, err := RequireDNSServer(literal); err != nil || got != literal {
			t.Errorf("%q: %v", literal, err)
		}
	}
	for _, hostname := range []string{"resolver.example.com", "localhost", "dns", "8.8.8.8.", "not-an-address", ""} {
		if _, err := RequireDNSServer(hostname); err == nil {
			t.Errorf("dns server accepted %q", hostname)
		}
	}
	if err := (ContainerSpec{Image: "img", Network: "qits-net", DNS: []string{"resolver.example.com"}}).Validate(); err == nil {
		t.Fatal("a host name passed as a dns server")
	}
}

// Java: DockerArgvTest.anExtraNetworkMayNotRepeatTheNetworkOrAnotherExtraNetwork
func TestAnExtraNetworkMayNotRepeatTheNetworkOrAnotherExtraNetwork(t *testing.T) {
	for _, extra := range [][]string{{"qits-net"}, {"qits-build", "qits-build"}} {
		err := (ContainerSpec{Image: "img", Network: "qits-net", ExtraNetworks: extra}).Validate()
		if err == nil || !strings.HasPrefix(err.Error(), "Invalid extra network") {
			t.Errorf("%q: %v", extra, err)
		}
	}
	if err := (ContainerSpec{Image: "img", Network: "qits-net", ExtraNetworks: []string{"qits-build", "qits-agents"}}).Validate(); err != nil {
		t.Fatal(err)
	}
}

// Java: DockerArgvTest.networkConnectRendersTheNetworkAndTheContainerName
func TestNetworkConnectRendersTheNetworkAndTheContainerName(t *testing.T) {
	eqArgv(t, []string{"docker", "network", "connect", "qits-build", "qits-ct-x"},
		must(t)(dockerArgv.NetworkConnect("qits-build", "qits-ct-x")))
}

// Java: DockerArgvTest.theRunnersBridgesAreItsNetworkCreatesElementForElement
func TestTheRunnersBridgesAreItsNetworkCreatesElementForElement(t *testing.T) {
	eqArgv(t, []string{"docker", "network", "create", "--driver", "bridge", "--label", "qits.system.runner=r1",
		"qits-system-runner-build-r1"},
		must(t)(dockerArgv.BridgeNetworkCreate([]KeyValue{{"qits.system.runner", "r1"}}, nil, "qits-system-runner-build-r1")))
	eqArgv(t, []string{"docker", "network", "create", "--driver", "bridge", "--label", "qits.system.runner=r1",
		"--opt", "com.docker.network.bridge.enable_icc=false", "qits-system-runner-leases-r1"},
		must(t)(dockerArgv.BridgeNetworkCreate([]KeyValue{{"qits.system.runner", "r1"}},
			[]KeyValue{{"com.docker.network.bridge.enable_icc", "false"}}, "qits-system-runner-leases-r1")))
	eqArgv(t, []string{"docker", "network", "create", "--driver", "bridge", "--label", "z=1", "--label", "a=",
		"--opt", "y=2", "--opt", "b=3", "n"},
		must(t)(dockerArgv.BridgeNetworkCreate([]KeyValue{{"z", "1"}, {"a", ""}}, []KeyValue{{"y", "2"}, {"b", "3"}}, "n")))
}

// Java: DockerArgvTest.aBridgeCreateBeltsItsNameItsKeysAndItsValues
func TestABridgeCreateBeltsItsNameItsKeysAndItsValues(t *testing.T) {
	refusedWith(t, "Invalid network")(dockerArgv.BridgeNetworkCreate(nil, nil, "--internal"))
	refusedWith(t, "Invalid label key")(dockerArgv.BridgeNetworkCreate([]KeyValue{{"a=b", "v"}}, nil, "n"))
	refusedWith(t, "Invalid label value")(dockerArgv.BridgeNetworkCreate([]KeyValue{{"a", "x\ny"}}, nil, "n"))
	refusedWith(t, "Invalid network option")(dockerArgv.BridgeNetworkCreate(nil, []KeyValue{{"-o", "v"}}, "n"))
	refusedWith(t, "Invalid network option")(dockerArgv.BridgeNetworkCreate(nil, []KeyValue{{"k=v", "v"}}, "n"))
	refusedWith(t, "Invalid network option value")(dockerArgv.BridgeNetworkCreate(nil, []KeyValue{{"k", "\x00"}}, "n"))
}

// createRewritten is the runner's old spelling: the run argv with "run -d" rewritten to "create".
func createRewritten(run []string) []string {
	return slices.Concat([]string{"docker", "create"}, run[3:])
}

// Java: DockerArgvTest.theLeaseCreateIsTheRunnersRewrittenRunArgvElementForElement
func TestTheLeaseCreateIsTheRunnersRewrittenRunArgvElementForElement(t *testing.T) {
	spec := ContainerSpec{Image: "registry.example/ci-slot:1", Network: "bridge",
		DNS: []string{"100.96.0.1", "10.255.255.254"}, Init: true, Env: map[string]string{"TZ": "UTC"}}
	labels := map[string]string{"qits.system.runner.spec-hash": "h1"}
	create := must(t)(dockerArgv.Create(argvRunner, argvLease, spec, labels, ExplicitLifetime(), CreateOptions{}))
	eqArgv(t, []string{"docker", "create", "--init", "--name", argvLease, "--network", "bridge",
		"--dns", "100.96.0.1", "--dns", "10.255.255.254",
		"--label", "qits.system.runner.spec-hash=h1",
		"--restart", "unless-stopped",
		"-e", "TZ=UTC",
		"registry.example/ci-slot:1"}, create)
	run := must(t)(dockerArgv.Run(argvRunner, argvLease, spec, labels, ExplicitLifetime(), CreateOptions{}))
	eqArgv(t, createRewritten(run), create)
}

// Java: DockerArgvTest.createIsRunWithCreateForRunMinusDetachForEveryShape
func TestCreateIsRunWithCreateForRunMinusDetachForEveryShape(t *testing.T) {
	for _, policy := range []LifecyclePolicy{Ephemeral(0), IdleStop(4 * time.Hour), ExplicitLifetime()} {
		opts := CreateOptions{SocketGroup: "998"}
		run := must(t)(dockerArgv.Run(argvCS, "qits-ci-abc-0", ciStep(), ciLabels(t, argvCS), policy, opts))
		create := must(t)(dockerArgv.Create(argvCS, "qits-ci-abc-0", ciStep(), ciLabels(t, argvCS), policy, opts))
		eqArgv(t, createRewritten(run), create)
		if !slices.Contains(create, "--group-add") || slices.Contains(create, "--rm") || slices.Contains(create, "-d") {
			t.Fatal(create)
		}
	}
	eqArgv(t, renderRun(t, ciStep(), ExplicitLifetime())[3:10],
		must(t)(dockerArgv.Create(argvCS, "qits-ci-abc-0", ciStep(), ciLabels(t, argvCS), ExplicitLifetime(), CreateOptions{}))[2:9])
	refusedWith(t, "Invalid container name")(dockerArgv.Create(argvCS, "-x", ciStep(), ciLabels(t, argvCS), Ephemeral(0), CreateOptions{}))
}

// Java: DockerArgvTest.theBuildNetworkListingIsTheRunnersPsElementForElement
func TestTheBuildNetworkListingIsTheRunnersPsElementForElement(t *testing.T) {
	eqArgv(t, []string{"docker", "ps", "--format", "{{.Names}}", "--filter", "network=qits-system-runner-build-r1"},
		must(t)(dockerArgv.PsFormatFirst(false, "{{.Names}}", []string{"network=qits-system-runner-build-r1"})))
	eqArgv(t, []string{"docker", "ps", "-a", "--format", "{{.Names}}"}, must(t)(dockerArgv.PsFormatFirst(true, "{{.Names}}", nil)))
	eqArgv(t, []string{"docker", "ps", "-a", "--filter", argvOwnerFilter, "--format", "{{json .}}"},
		must(t)(dockerArgv.PsFiltered(true, []string{argvOwnerFilter}, "{{json .}}")))
	refused(t)(dockerArgv.PsFormatFirst(false, "", nil)) // Java: NullPointerException
	refusedWith(t, "Invalid filter")(dockerArgv.PsFormatFirst(false, "{{.Names}}", []string{"a\nb"}))
}

// Java: DockerArgvTest.theEventsStreamNamesItsActionsAndResumesFromATime
func TestTheEventsStreamNamesItsActionsAndResumesFromATime(t *testing.T) {
	eqArgv(t, []string{"docker", "events", "--filter", "type=container", "--filter", "event=die", "--filter",
		"event=oom", "--format", "{{.TimeNano}}|{{.Action}}"},
		must(t)(dockerArgv.Events([]string{"die", "oom"}, nil, "{{.TimeNano}}|{{.Action}}")))
	eqArgv(t, []string{"docker", "events", "--filter", "type=container", "--filter", "event=start", "--since",
		"1796633387.614966473", "--format", "{{.Action}}"},
		must(t)(dockerArgv.Events([]string{"start"}, sptr("1796633387.614966473"), "{{.Action}}")))
	refusedWith(t, "Invalid event actions")(dockerArgv.Events(nil, nil, "x"))
	refusedWith(t, "Invalid event action")(dockerArgv.Events([]string{"--until"}, nil, "x"))
	refusedWith(t, "Invalid event action")(dockerArgv.Events([]string{"die x"}, nil, "x"))
	refusedWith(t, "Invalid events since")(dockerArgv.Events([]string{"die"}, sptr("10m"), "x"))
	refusedWith(t, "Invalid events since")(dockerArgv.Events([]string{"die"}, sptr("-1"), "x"))
	refusedWith(t, "Invalid format")(dockerArgv.Events([]string{"die"}, nil, "a\nb"))
	refused(t)(dockerArgv.Events([]string{"die"}, nil, "")) // Java: NullPointerException
}

// Java: DockerArgvTest.theRunnersQuietListingsAreItsPsElementForElement
func TestTheRunnersQuietListingsAreItsPsElementForElement(t *testing.T) {
	eqArgv(t, []string{"docker", "ps", "-aq", "--filter", argvOwnerFilter, "--filter", "label=qits.system.runner.lease"},
		must(t)(dockerArgv.PsAllQuiet([]string{argvOwnerFilter, LabelPresent("qits.system.runner.lease")})))
	eqArgv(t, []string{"docker", "ps", "-a", "-q", "--no-trunc", "--filter", argvOwnerFilter},
		must(t)(dockerArgv.PsAllQuietSeparate(true, []string{argvOwnerFilter})))
	eqArgv(t, []string{"docker", "ps", "-a", "-q", "--filter", "ancestor=moby/buildkit:v0.33.0"},
		must(t)(dockerArgv.PsAllQuietSeparate(false, []string{"ancestor=moby/buildkit:v0.33.0"})))
	id := "sha256:" + strings.Repeat("a", 64)
	eqArgv(t, []string{"docker", "ps", "-a", "-q", "--filter", "ancestor=" + id}, must(t)(dockerArgv.PsAncestor(id)))
	eqArgv(t, []string{"docker", "ps", "-aq"}, must(t)(dockerArgv.PsAllQuiet(nil)))
	refusedWith(t, "Invalid filter")(dockerArgv.PsAllQuiet([]string{"a\rb"}))
	refusedWith(t, "Invalid image")(dockerArgv.PsAncestor("-q"))
}

// Java: DockerArgvTest.theRunnersVolumeReadsAreItsElementForElement
func TestTheRunnersVolumeReadsAreItsElementForElement(t *testing.T) {
	eqArgv(t, []string{"docker", "volume", "ls", "--filter", argvOwnerFilter, "--format", "{{json .}}"},
		must(t)(dockerArgv.VolumeLsFiltered([]string{argvOwnerFilter}, "{{json .}}")))
	eqArgv(t, []string{"docker", "volume", "ls", "--format", "{{json .}}"}, must(t)(dockerArgv.VolumeLsFiltered(nil, "{{json .}}")))
	eqArgv(t, []string{"docker", "volume", "ls", "--filter", argvOwnerFilter},
		must(t)(dockerArgv.VolumeLsFiltered([]string{argvOwnerFilter}, "")))
	eqArgv(t, []string{"docker", "volume", "inspect", "--format", "{{.Name}}", "qits-system-runner-work-ws-42-r1"},
		must(t)(dockerArgv.VolumeInspectFormat("qits-system-runner-work-ws-42-r1", "{{.Name}}")))
	refusedWith(t, "Invalid filter")(dockerArgv.VolumeLsFiltered([]string{"a\nb"}, "{{json .}}"))
	refusedWith(t, "Invalid volume name")(dockerArgv.VolumeInspectFormat("a/b", "{{.Name}}"))
	refused(t)(dockerArgv.VolumeInspectFormat("v", "")) // Java: NullPointerException
}

// Java: DockerArgvTest.theRunnersLogsAreItsElementForElement
func TestTheRunnersLogsAreItsElementForElement(t *testing.T) {
	eqArgv(t, []string{"docker", "logs", "--tail", "5000", "--since", "10m", argvLease},
		must(t)(dockerArgv.LogsTailSince(argvLease, 5000, sptr("10m"))))
	eqArgv(t, []string{"docker", "logs", "--tail", "42", "--since", "2026-10-26T10:00:00Z", argvLease},
		must(t)(dockerArgv.LogsTailSince(argvLease, 42, sptr("2026-10-26T10:00:00Z"))))
	eqArgv(t, []string{"docker", "logs", "--tail", "200", argvLease}, must(t)(dockerArgv.LogsTailSince(argvLease, 200, nil)))
	eqArgv(t, []string{"docker", "logs", "--tail", "1", "--since", "2026-10-26T10:00:00+02:00", "C_1"},
		must(t)(dockerArgv.LogsTailSince("C_1", 1, sptr("2026-10-26T10:00:00+02:00"))))
}

// Java: DockerArgvTest.aLogsSinceIsTheCallersValueButNeverAnOptionOrALine
func TestALogsSinceIsTheCallersValueButNeverAnOptionOrALine(t *testing.T) {
	refusedWith(t, "Invalid since")(dockerArgv.LogsTailSince(argvLease, 5, sptr("-10m")))
	refusedWith(t, "Invalid since")(dockerArgv.LogsTailSince(argvLease, 5, sptr("10m\n")))
	refusedWith(t, "Invalid since")(dockerArgv.LogsTailSince(argvLease, 5, sptr("")))
	refusedWith(t, "Invalid log tail")(dockerArgv.LogsTailSince(argvLease, 0, sptr("10m")))
	refusedWith(t, "Invalid container reference")(dockerArgv.LogsTailSince("a b", 5, nil))
}

// Java: DockerArgvTest.theRunnersFormattedInspectsAreItsElementForElement
func TestTheRunnersFormattedInspectsAreItsElementForElement(t *testing.T) {
	stamp := `{{index .Config.Labels "qits.system.runner.buildkitd"}}|{{.State.Status}}`
	eqArgv(t, []string{"docker", "inspect", "--type", "container", "--format", stamp, "qits-system-runner-buildkitd-r1"},
		must(t)(dockerArgv.InspectTypeContainerFormat("qits-system-runner-buildkitd-r1", stamp)))
	eqArgv(t, []string{"docker", "inspect", "--type", "container", "--format", "{{.Id}}", argvLease},
		must(t)(dockerArgv.InspectTypeContainerFormat(argvLease, "{{.Id}}")))
	eqArgv(t, []string{"docker", "image", "inspect", "--format", "{{.Id}}", "moby/buildkit:v0.33.0"},
		must(t)(dockerArgv.ImageInspectFormat("moby/buildkit:v0.33.0", "{{.Id}}")))
	eqArgv(t, []string{"docker", "inspect", "--type", "container", "-f", "{{.Id}}", argvLease},
		must(t)(dockerArgv.InspectTypeContainer(argvLease, "{{.Id}}")))
	refusedWith(t, "Invalid container reference")(dockerArgv.InspectTypeContainerFormat("-x", "{{.Id}}"))
	refusedWith(t, "Invalid image")(dockerArgv.ImageInspectFormat("a b", "{{.Id}}"))
	refused(t)(dockerArgv.InspectTypeContainerFormat(argvLease, "")) // Java: NullPointerException
}

// Java: DockerArgvTest.theRunnersWholeInspectsAreItsElementForElement
func TestTheRunnersWholeInspectsAreItsElementForElement(t *testing.T) {
	eqArgv(t, []string{"docker", "inspect", "--type", "container", argvLease},
		must(t)(dockerArgv.InspectTypeContainers([]string{argvLease})))
	id := strings.Repeat("a", 64)
	eqArgv(t, []string{"docker", "inspect", "--type", "container", id, "Legacy_Name.1"},
		must(t)(dockerArgv.InspectTypeContainers([]string{id, "Legacy_Name.1"})))
	refusedWith(t, "Invalid inspect: no container named")(dockerArgv.InspectTypeContainers(nil))
	refusedWith(t, "Invalid container reference")(dockerArgv.InspectTypeContainers([]string{argvLease, "--size"}))
}

// Java: DockerArgvTest.theRunnersStopIsItsElementForElement
func TestTheRunnersStopIsItsElementForElement(t *testing.T) {
	eqArgv(t, []string{"docker", "stop", "-t", "10", argvLease}, must(t)(dockerArgv.StopByReference(argvLease, 10)))
	eqArgv(t, []string{"docker", "stop", "-t", "0", "My_Container"}, must(t)(dockerArgv.StopByReference("My_Container", 0)))
	refusedWith(t, "Invalid stop timeout")(dockerArgv.StopByReference(argvLease, -1))
	refusedWith(t, "Invalid container reference")(dockerArgv.StopByReference("a/b", 10))
	eqArgv(t, []string{"docker", "stop", "c"}, must(t)(dockerArgv.Stop("c")))
}

// Java: DockerArgvTest.nothingTheRunnersBuildersRenderCarriesRmOrExec
func TestNothingTheRunnersBuildersRenderCarriesRmOrExec(t *testing.T) {
	everything := [][]string{
		must(t)(dockerArgv.Create(argvCS, "c", ciStep(), ciLabels(t, argvCS), Ephemeral(0), CreateOptions{})),
		must(t)(dockerArgv.BridgeNetworkCreate([]KeyValue{{"k", "v"}}, []KeyValue{{"o", "p"}}, "n")),
		must(t)(dockerArgv.PsFormatFirst(true, "{{.Names}}", []string{"x=y"})),
		must(t)(dockerArgv.PsAllQuiet([]string{"x=y"})),
		must(t)(dockerArgv.PsAllQuietSeparate(true, []string{"x=y"})),
		must(t)(dockerArgv.PsAncestor("alpine")),
		must(t)(dockerArgv.VolumeLsFiltered([]string{"x=y"}, "{{json .}}")),
		must(t)(dockerArgv.VolumeInspectFormat("v", "{{.Name}}")),
		must(t)(dockerArgv.LogsTailSince("c", 5, sptr("10m"))),
		must(t)(dockerArgv.InspectTypeContainerFormat("c", "{{.Id}}")),
		must(t)(dockerArgv.ImageInspectFormat("alpine", "{{.Id}}")),
		must(t)(dockerArgv.InspectTypeContainers([]string{"c"})),
		must(t)(dockerArgv.StopByReference("c", 10)),
	}
	for _, argv := range everything {
		if slices.Contains(argv, "--rm") || slices.Contains(argv, "exec") {
			t.Fatal(argv)
		}
	}
}

// Java: DockerArgvTest.aRunnerNamespaceRendersItsOwnLabelsAndNoneOfCss
func TestARunnerNamespaceRendersItsOwnLabelsAndNoneOfCss(t *testing.T) {
	run := must(t)(dockerArgv.Run(argvWsRun, "qits-ci-abc-0", ciStep(), ciLabels(t, argvWsRun), Ephemeral(0), CreateOptions{}))
	eqArgv(t, []string{
		"qits.ci.run=run-1",
		"qits.workspaces.runner.instance=instance-1",
		"qits.workspaces.runner.managed=container",
		"qits.workspaces.runner.owner=qits-ci",
		"qits.workspaces.runner.ref=run-1",
		"qits.workspaces.runner.row=row-1",
		"qits.workspaces.runner.workload=step",
	}, labelsOf(run))
	owner, err := argvWsRun.ForOwnerVolume("qits-ci")
	if err != nil {
		t.Fatal(err)
	}
	eqArgv(t, []string{"docker", "volume", "create", "--label", "qits.workspaces.runner.managed=volume",
		"--label", "qits.workspaces.runner.owner=qits-ci", "qits-ws-1"},
		must(t)(dockerArgv.VolumeCreate(argvWsRun, VolumeSpec{Name: "qits-ws-1"}, owner)))
}

// Java: DockerArgvTest.anOwnerLabelInsideTheDriversNamespaceIsRefusedAndOneOutsideItIsNot
func TestAnOwnerLabelInsideTheDriversNamespaceIsRefusedAndOneOutsideItIsNot(t *testing.T) {
	forging := ContainerSpec{Image: "img", Network: "qits-net",
		ExtraLabels: map[string]string{"qits.workspaces.runner.managed": "volume"}}
	_, err := dockerArgv.Run(argvWsRun, "qits-ct-x", forging, nil, Ephemeral(0), CreateOptions{})
	if err == nil || err.Error() != "Invalid label key (the qits.workspaces.runner.namespace is this service's):"+
		" 'qits.workspaces.runner.managed'" {
		t.Fatal(err)
	}
	refused(t)(dockerArgv.VolumeCreate(argvWsRun,
		VolumeSpec{Name: "v", ExtraLabels: map[string]string{"QITS.WORKSPACES.RUNNER.owner": "x"}}, nil))
	argv := must(t)(dockerArgv.Run(argvCS, "qits-ct-x", forging, nil, Ephemeral(0), CreateOptions{}))
	if !slices.Contains(labelsOf(argv), "qits.workspaces.runner.managed=volume") {
		t.Fatal(argv)
	}
}

// Java: DockerArgvTest.inspectWithNoFormatIsTheRunnersWholeContainerDocument
func TestInspectWithNoFormatIsTheRunnersWholeContainerDocument(t *testing.T) {
	eqArgv(t, []string{"docker", "inspect", "c"}, must(t)(dockerArgv.InspectDocument("c")))
	refused(t)(dockerArgv.InspectDocument("-x"))
	refused(t)(dockerArgv.InspectDocument("a\nb"))
}

// Java: DockerArgvTest.imageInspectWithNoFormatIsTheRunnersImageConfig
func TestImageInspectWithNoFormatIsTheRunnersImageConfig(t *testing.T) {
	eqArgv(t, []string{"docker", "image", "inspect", "alpine:3"}, must(t)(dockerArgv.ImageInspectDocument("alpine:3")))
	refused(t)(dockerArgv.ImageInspectDocument("-x"))
	refused(t)(dockerArgv.ImageInspectDocument("a\nb"))
}

// Java: DockerArgvTest.updateRestartNoTakesTheRestartPolicyOff
func TestUpdateRestartNoTakesTheRestartPolicyOff(t *testing.T) {
	eqArgv(t, []string{"docker", "update", "--restart=no", "c"}, must(t)(dockerArgv.UpdateRestartNo("c")))
	refused(t)(dockerArgv.UpdateRestartNo("-x"))
	refused(t)(dockerArgv.UpdateRestartNo("a\nb"))
}

// Java: DockerArgvTest.updateMemoryRaisesTheCapAndSwapInPlace
func TestUpdateMemoryRaisesTheCapAndSwapInPlace(t *testing.T) {
	eqArgv(t, []string{"docker", "update", "--memory", "8589934592", "--memory-swap", "17179869184", "qits-buildkitd"},
		must(t)(dockerArgv.UpdateMemory("qits-buildkitd", 8589934592, 17179869184)))
	eqArgv(t, []string{"docker", "update", "--memory", "1024", "--memory-swap", "-1", "c"},
		must(t)(dockerArgv.UpdateMemory("c", 1024, -1)))
	eqArgv(t, []string{"docker", "update", "--memory", "1024", "--memory-swap", "1024", "c"},
		must(t)(dockerArgv.UpdateMemory("c", 1024, 1024)))
	refused(t)(dockerArgv.UpdateMemory("c", 0, 1024))
	refused(t)(dockerArgv.UpdateMemory("c", -1, -1))
	refused(t)(dockerArgv.UpdateMemory("c", 1024, 1023))
	refused(t)(dockerArgv.UpdateMemory("c", 1024, 0))
	refused(t)(dockerArgv.UpdateMemory("c", 1024, -2))
	refused(t)(dockerArgv.UpdateMemory("-x", 1024, 2048))
	refused(t)(dockerArgv.UpdateMemory("a\nb", 1024, 2048))
}

// Java: DockerArgvTest.imagePruneDanglingIsTheSanctionedExceptionAndNeverCarriesAll
func TestImagePruneDanglingIsTheSanctionedExceptionAndNeverCarriesAll(t *testing.T) {
	eqArgv(t, []string{"docker", "image", "prune", "-f"}, dockerArgv.ImagePruneDangling())
}

// Java: DockerArgvTest.viewsRenderAsMountsAfterTheSpecsVolumes
func TestViewsRenderAsMountsAfterTheSpecsVolumes(t *testing.T) {
	spec := ContainerSpec{Image: "registry.example/release:1", Network: "bridge",
		VolumeMounts: []VolumeMount{{"qits_release_r1", "/work"}}, SharedMounts: []SharedMount{{"qits_shared_m2", "/caches/m2"}},
		HostDockerSocket: true}
	labels := map[string]string{"qits.system.runner.spec-hash": "h1"}
	opts := CreateOptions{SocketGroup: "998", Views: []VolumeView{
		VolumeViewReadOnly("qits_node_git", "repos/a.git/objects", "/mirror/objects"),
		{VolumeName: "qits_node_git", ContainerPath: "/whole"},
	}}
	create := must(t)(dockerArgv.Create(argvRunner, argvLease, spec, labels, ExplicitLifetime(), opts))
	eqArgv(t, []string{"docker", "create", "--name", argvLease, "--network", "bridge",
		"--label", "qits.system.runner.spec-hash=h1",
		"--restart", "unless-stopped",
		"-v", "qits_release_r1:/work",
		"-v", "qits_shared_m2:/caches/m2",
		"--mount", "type=volume,source=qits_node_git,target=/mirror/objects,readonly,volume-subpath=repos/a.git/objects",
		"--mount", "type=volume,source=qits_node_git,target=/whole",
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"--group-add", "998",
		"registry.example/release:1"}, create)
	run := must(t)(dockerArgv.Run(argvRunner, argvLease, spec, labels, ExplicitLifetime(), opts))
	eqArgv(t, createRewritten(run), create)
}

func nestable() ContainerSpec {
	return ContainerSpec{Image: "registry.example/release:1", Network: "bridge", User: "1001",
		Security: SecurityPosture{CapDropAll: true, Memory: "1024m"}}
}

var nestedUserNamespaces = UserNamespaces{SeccompProfilePath: "/state/seccomp-userns.json", GID: 1001}

// Java: DockerArgvTest.userNamespacesRenderAfterTheDrop
func TestUserNamespacesRenderAfterTheDrop(t *testing.T) {
	labels := map[string]string{"qits.system.runner.spec-hash": "h1"}
	userns := nestedUserNamespaces
	create := must(t)(dockerArgv.Create(argvRunner, argvLease, nestable(), labels, ExplicitLifetime(),
		CreateOptions{UserNamespaces: &userns}))
	eqArgv(t, []string{"docker", "create", "--name", argvLease, "--network", "bridge",
		"--user", "1001:1001",
		"--label", "qits.system.runner.spec-hash=h1",
		"--cap-drop=ALL",
		"--cap-add=SETGID", "--cap-add=SETUID",
		"--security-opt=seccomp=/state/seccomp-userns.json",
		"--memory", "1024m",
		"--restart", "unless-stopped",
		"registry.example/release:1"}, create)
	armored := UserNamespaces{SeccompProfilePath: "/state/seccomp-userns.json", AppArmorProfile: "qits-release-builder", GID: 1001}
	argv := must(t)(dockerArgv.Create(argvRunner, argvLease, nestable(), labels, ExplicitLifetime(),
		CreateOptions{UserNamespaces: &armored}))
	seccomp := slices.Index(argv, "--security-opt=seccomp=/state/seccomp-userns.json")
	if argv[seccomp+1] != "--security-opt=apparmor=qits-release-builder" {
		t.Fatal(argv)
	}
	refused(t)(dockerArgv.Run(argvRunner, argvLease, nestable(), labels, ExplicitLifetime(),
		CreateOptions{UserNamespaces: &userns})) // Go only: Java's run had no user-namespace overload
}

func refusedNested(t *testing.T, spec ContainerSpec) string {
	t.Helper()
	userns := nestedUserNamespaces
	_, err := dockerArgv.Create(argvRunner, argvLease, spec, nil, ExplicitLifetime(), CreateOptions{UserNamespaces: &userns})
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("not refused: %v", err)
	}
	return err.Error()
}

// Java: DockerArgvTest.userNamespacesRefuseNoNewPrivileges
func TestUserNamespacesRefuseNoNewPrivileges(t *testing.T) {
	spec := nestable()
	spec.Security = SecurityPosture{CapDropAll: true, NoNewPrivileges: true}
	if why := refusedNested(t, spec); !strings.Contains(why, "no-new-privileges") {
		t.Fatal(why)
	}
}

// Java: DockerArgvTest.userNamespacesRefuseASpecThatKeepsItsCapabilities
func TestUserNamespacesRefuseASpecThatKeepsItsCapabilities(t *testing.T) {
	spec := nestable()
	spec.Security = SecurityPosture{}
	if why := refusedNested(t, spec); !strings.Contains(why, "drop every capability") {
		t.Fatal(why)
	}
}

// Java: DockerArgvTest.userNamespacesRefuseAnythingButANumericUidOtherThanZero
func TestUserNamespacesRefuseAnythingButANumericUidOtherThanZero(t *testing.T) {
	for _, user := range []string{"0", "000", "root", "build", "01001", ""} {
		spec := nestable()
		spec.User = user
		if why := refusedNested(t, spec); !strings.Contains(why, "numeric uid") {
			t.Fatalf("%q: %s", user, why)
		}
	}
}

// Java: DockerArgvTest.userNamespacesRefuseTheDockerSocket
func TestUserNamespacesRefuseTheDockerSocket(t *testing.T) {
	spec := nestable()
	spec.HostDockerSocket = true
	if why := refusedNested(t, spec); !strings.Contains(why, "docker socket") {
		t.Fatal(why)
	}
}

// Java: DockerArgvTest.noViewsRenderTheUnchangedArgv
func TestNoViewsRenderTheUnchangedArgv(t *testing.T) {
	for _, policy := range []LifecyclePolicy{Ephemeral(0), ExplicitLifetime()} {
		before := must(t)(dockerArgv.Run(argvCS, "qits-ci-abc-0", ciStep(), ciLabels(t, argvCS), policy, CreateOptions{SocketGroup: "998"}))
		eqArgv(t, before, must(t)(dockerArgv.Run(argvCS, "qits-ci-abc-0", ciStep(), ciLabels(t, argvCS), policy,
			CreateOptions{SocketGroup: "998", Views: []VolumeView{}})))
		if slices.Contains(before, "--mount") {
			t.Fatal(before)
		}
	}
}

// --- DockerGcArgvTest ----------------------------------------------------------------------

// Java: DockerGcArgvTest.readsTheFourStoresInOneCall
func TestReadsTheFourStoresInOneCall(t *testing.T) {
	eqArgv(t, []string{"docker", "system", "df", "--format", "{{.Type}}|{{.TotalCount}}|{{.Active}}|{{.Size}}|{{.Reclaimable}}"},
		dockerArgv.SystemDf())
}

// Java: DockerGcArgvTest.readsEveryVolumeSizeFromTheVerboseDiskUsage
func TestReadsEveryVolumeSizeFromTheVerboseDiskUsage(t *testing.T) {
	eqArgv(t, []string{"docker", "system", "df", "-v", "--format", "{{range .Volumes}}{{.Name}}|{{.Links}}|{{.Size}}\\n{{end}}"},
		dockerArgv.SystemDfVolumes())
}

// Java: DockerGcArgvTest.listsEveryImageIncludingTheOnesOnlyDashAllShows
func TestListsEveryImageIncludingTheOnesOnlyDashAllShows(t *testing.T) {
	eqArgv(t, []string{"docker", "image", "ls", "--all", "--no-trunc", "--format",
		"{{.ID}}|{{.Repository}}|{{.Tag}}|{{.CreatedAt}}|{{.Size}}"}, dockerArgv.ImageLs())
}

// Java: DockerGcArgvTest.asksWhatContainersWereCreatedFromRatherThanForAnImageIdField
func TestAsksWhatContainersWereCreatedFromRatherThanForAnImageIDField(t *testing.T) {
	eqArgv(t, []string{"docker", "ps", "-a", "--no-trunc", "--format", "{{.Image}}"}, dockerArgv.PsImageReferences())
}

// Java: DockerGcArgvTest.removesAnImageByIdAndNeverForced
func TestRemovesAnImageByIDAndNeverForced(t *testing.T) {
	id := "sha256:14beaf669b73a3a348fe5c82e7129f42394a933dd8b81e358e430964148397bb"
	argv := must(t)(dockerArgv.ImageRm(id))
	eqArgv(t, []string{"docker", "image", "rm", id}, argv)
	for _, forbidden := range []string{"-f", "--force", "prune"} {
		if slices.Contains(argv, forbidden) {
			t.Fatal(argv)
		}
	}
}

// Java: DockerGcArgvTest.refusesAnImageReferenceWhereAnIdBelongs
func TestRefusesAnImageReferenceWhereAnIDBelongs(t *testing.T) {
	refused(t)(dockerArgv.ImageRm("alpine:3"))
	refused(t)(dockerArgv.ImageRm("sha256:zz"))
}

// Java: DockerGcArgvTest.removesATaggedImageByEveryReferenceThatNamesIt
func TestRemovesATaggedImageByEveryReferenceThatNamesIt(t *testing.T) {
	refs := []string{"registry:8080/qits/projects-daemon:2026.820.154053", "registry:8080/qits/projects-daemon:863933e"}
	argv := must(t)(dockerArgv.ImageRmRefs(refs))
	eqArgv(t, slices.Concat([]string{"docker", "image", "rm"}, refs), argv)
	if slices.Contains(argv, "-f") || slices.Contains(argv, "--force") {
		t.Fatal(argv)
	}
}

// Java: DockerGcArgvTest.refusesAReferenceListThatIsEmptyOrCarriesSomethingAnArgvWillNotTake
func TestRefusesAReferenceListThatIsEmptyOrCarriesSomethingAnArgvWillNotTake(t *testing.T) {
	refusedWith(t, "Invalid image references: none")(dockerArgv.ImageRmRefs(nil))
	refused(t)(dockerArgv.ImageRmRefs([]string{"--force"}))
	refused(t)(dockerArgv.ImageRmRefs([]string{"alpine:3", "a tag with spaces"}))
}

// Java: DockerGcArgvTest.theHostCacheCallsCarryTheirOwnBuildxState
func TestTheHostCacheCallsCarryTheirOwnBuildxState(t *testing.T) {
	env := BuildxEnvironment()
	if len(env) != 1 || env["BUILDX_CONFIG"] != "/tmp/qits-buildx" {
		t.Fatal(env)
	}
}

// Java: DockerGcArgvTest.readsAVolumesTimeAndLabelsInOneCall
func TestReadsAVolumesTimeAndLabelsInOneCall(t *testing.T) {
	eqArgv(t, []string{"docker", "volume", "inspect", "--format",
		`{{.CreatedAt}}{{"\n"}}{{range $k, $v := .Labels}}{{$k}}={{$v}}{{"\n"}}{{end}}`,
		"buildx_buildkit_qits-bootstrap-builder-v40_state"},
		must(t)(dockerArgv.VolumeInspectDetail("buildx_buildkit_qits-bootstrap-builder-v40_state")))
}

// Java: DockerGcArgvTest.listsTheBuilderContainersByTheirOwnPrefix
func TestListsTheBuilderContainersByTheirOwnPrefix(t *testing.T) {
	eqArgv(t, []string{"docker", "ps", "-a", "--filter", "name=buildx_buildkit_", "--format", "{{.Names}}"},
		dockerArgv.PsBuildxBuilders())
}

// Java: DockerGcArgvTest.prunesTheHostCacheInBytesWithoutAPromptAndOverEveryUnusedRecord
func TestPrunesTheHostCacheInBytesWithoutAPromptAndOverEveryUnusedRecord(t *testing.T) {
	eqArgv(t, []string{"docker", "builder", "prune", "--all", "--force", "--keep-storage", "20000000000"},
		must(t)(dockerArgv.BuilderPrune(20_000_000_000)))
}

// Java: DockerGcArgvTest.readsTheHostCacheWithoutPruningIt
func TestReadsTheHostCacheWithoutPruningIt(t *testing.T) {
	eqArgv(t, []string{"docker", "buildx", "du"}, dockerArgv.BuildxDu())
}

// Java: DockerGcArgvTest.prunesABuilderInMegabytesBecauseThatIsWhatBuildctlTakes
func TestPrunesABuilderInMegabytesBecauseThatIsWhatBuildctlTakes(t *testing.T) {
	eqArgv(t, []string{"docker", "exec", "buildx_buildkit_qits-bootstrap-builder-v40", "buildctl", "prune", "--keep-storage", "20000"},
		must(t)(dockerArgv.BuildctlPrune("buildx_buildkit_qits-bootstrap-builder-v40", 20_000_000_000)))
}

// Java: DockerGcArgvTest.roundsTheMegabytesUpSoARoundingErrorKeepsCache
func TestRoundsTheMegabytesUpSoARoundingErrorKeepsCache(t *testing.T) {
	for bytes, want := range map[int64]int64{1: 1, 1_000_000: 1, 1_000_001: 2, 0: 0} {
		if got, err := keepStorageMegabytes(bytes); err != nil || got != want {
			t.Errorf("%d bytes: %d, %v; want %d", bytes, got, err, want)
		}
	}
}

// Java: DockerGcArgvTest.readsABuilderCacheWithoutPruningIt
func TestReadsABuilderCacheWithoutPruningIt(t *testing.T) {
	eqArgv(t, []string{"docker", "exec", "buildx_buildkit_qits-bootstrap-builder-v40", "buildctl", "du"},
		must(t)(dockerArgv.BuildctlDu("buildx_buildkit_qits-bootstrap-builder-v40")))
}

// Java: DockerGcArgvTest.execRunsInsideABuilderAndNowhereElse
func TestExecRunsInsideABuilderAndNowhereElse(t *testing.T) {
	refused(t)(dockerArgv.BuildctlDu("dev-qits-ci.1.iu93lb6d12ycijfw7wo50jnw9"))
	refused(t)(dockerArgv.BuildctlPrune("postgres", 1))
}

// Java: DockerGcArgvTest.refusesAKeepStorageNoPruneCouldMean
func TestRefusesAKeepStorageNoPruneCouldMean(t *testing.T) {
	refused(t)(dockerArgv.BuilderPrune(-1))
	refused(t)(dockerArgv.BuilderPrune(1<<63 - 1))
}

// Java: DockerArgvTest.aHostileOwnerNeverReachesALabel
func TestAHostileOwnerNeverReachesALabel(t *testing.T) {
	_, err := argvCS.ForContainer("qits ci\n--privileged", "step", "r", "r", "i")
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "owner") || strings.Contains(err.Error(), "\n") {
		t.Fatal(err)
	}
}

// Java: DockerArgvTest.aHostileRefNeverReachesALabel
func TestAHostileRefNeverReachesALabel(t *testing.T) {
	if _, err := argvCS.ForContainer("qits-ci", "step", "../../etc", "r", "i"); !errors.Is(err, ErrRefused) {
		t.Fatal(err)
	}
}

// Java: DockerArgvTest.devicesAndGroupsAreImmutableCopiesAndDefaultEmpty is not ported: a Go
// ContainerSpec is a value whose slices the caller owns, there is no builder to copy from.

// qits-5400: a volume that is a directory of the host, and only one below /srv.
func TestAVolumeCanBeADirectoryBelowSrv(t *testing.T) {
	argv, err := dockerArgv.VolumeCreate(argvCS, VolumeSpec{Name: "v", Directory: "/srv/qits/mirror/githost"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(argv, " "), "volume create --driver local --opt type=none --opt o=bind --opt device=/srv/qits/mirror/githost v"; !strings.HasSuffix(got, want) {
		t.Fatalf("got %s", got)
	}
	for _, directory := range []string{"/", "/srv", "/srv/", "/etc", "/srvx/a", "srv/qits", "/srv/../etc", "/srv/qits/..", "/srv//qits", "/srv/qits/", "/srv/a,b", "/srv/a b", "/srv/a\n", "/srv/.ssh"} {
		if _, err := dockerArgv.VolumeCreate(argvCS, VolumeSpec{Name: "v", Directory: directory}, nil); !errors.Is(err, ErrRefused) {
			t.Errorf("%q: %v", directory, err)
		}
	}
}
