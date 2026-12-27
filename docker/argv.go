package docker

import (
	"strconv"
)

// Argv renders docker command lines as pure functions: no I/O, no process,
// no clock. A spec goes in, a []string comes out, and that is what lets the
// argvs be asserted whole in a docker-free suite: the argv is the sandbox,
// and a flag lost in a refactor is invisible everywhere else. Binary is the
// docker CLI every argv begins with ("docker", or a path).
//
// The belts run here too, on every value that reaches an element: a builder
// that can refuse returns a *RefusedError and no argv. Element order is the
// Java library's, element for element, so the Go runner issues the same
// commands as the Java one. Java: docker.DockerArgv (the builders the system
// runner uses; doc.go maps every method to its Java name).
//
// Where a Java parameter was a nullable String with "null states none" (a
// --format, a --config, a socket group), Go takes "" for none. Where Java's
// null and "" differed (a logs --since, an events --since), Go takes a *string.
//
// No --rm here, ever: a self-removing container races the logs capture that
// is the only diagnosis of a container that died at once. HostRun is the
// sanctioned exception (qits-2212). No general exec either: BuildctlPrune and
// BuildctlDu are constant, and Exec is the runner relay's (qits-2289).
type Argv struct{ Binary string }

// DockerSocket is the host docker socket, both sides of the bind. A
// constant, so what gets mounted is never a caller's choice.
// Java: DockerArgv.DOCKER_SOCKET.
const DockerSocket = "/var/run/docker.sock"

// CreateOptions are the run/create arguments beyond the spec.
type CreateOptions struct {
	// SocketGroup is the group owning the host's docker socket, rendered as a
	// --group-add only beside the socket bind; "" is none. It is not a spec
	// field: it is read off the socket by the process holding it
	// (DockerSocketGroup), so no caller can name a group.
	SocketGroup string
	// Views are volumes mounted read-only or by one directory (qits-3545),
	// one --mount each after the spec's -v mounts, in order.
	Views []VolumeView
	// UserNamespaces (qits-3959), nil for none. Create only: Java's run had
	// no such overload, and Run refuses it.
	UserNamespaces *UserNamespaces
}

// Run is the whole docker run: detached, never self-removing, every flag in
// a fixed order. labels is the embedder's namespace (ForContainer); the
// spec's ExtraLabels are merged in and the union rendered sorted.
// Java: DockerArgv.run (all three overloads).
func (a Argv) Run(ns LabelNamespace, name string, spec ContainerSpec, labels map[string]string,
	policy LifecyclePolicy, opts CreateOptions) ([]string, error) {
	if opts.UserNamespaces != nil {
		return nil, refusal("Invalid run: user namespaces are a create's")
	}
	return a.render([]string{"run", "-d"}, ns, name, spec, labels, policy, opts)
}

// Create is Run as a docker create: the same container, every flag in the
// same order, made and not started, so the caller can NetworkConnect it
// before its first process runs and then Start it (qits-2289).
// Java: DockerArgv.create (all four overloads).
func (a Argv) Create(ns LabelNamespace, name string, spec ContainerSpec, labels map[string]string,
	policy LifecyclePolicy, opts CreateOptions) ([]string, error) {
	return a.render([]string{"create"}, ns, name, spec, labels, policy, opts)
}

// requireNestable (qits-3959): a container given UserNamespaces keeps the
// rest of its sandbox, or it is not made.
func requireNestable(spec ContainerSpec) error {
	if !spec.Security.CapDropAll {
		return refusal("a container that makes user namespaces must drop every capability")
	}
	if !numericUIDRe.MatchString(spec.user()) {
		return refusal("a container that makes user namespaces must run as a numeric uid that is not 0, not '" +
			spec.user() + "'")
	}
	if spec.HostDockerSocket {
		return refusal("a container that makes user namespaces may not bind the host's docker socket")
	}
	if spec.Security.NoNewPrivileges {
		return refusal("a container that makes user namespaces cannot run with no-new-privileges")
	}
	return nil
}

var numericUIDRe = whole(`[1-9][0-9]*`)

func (a Argv) render(leading []string, ns LabelNamespace, name string, spec ContainerSpec,
	labels map[string]string, policy LifecyclePolicy, opts CreateOptions) ([]string, error) {
	if _, err := RequireContainerName(name); err != nil {
		return nil, err
	}
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	userns := opts.UserNamespaces
	if userns != nil {
		if err := userns.Validate(); err != nil {
			return nil, err
		}
		if err := requireNestable(spec); err != nil {
			return nil, err
		}
	}
	argv := append([]string{a.Binary}, leading...)
	// tini as PID 1, only when asked: a long-lived session fills with zombies
	// without it, a one-shot pays for a process it never needed.
	if spec.Init {
		argv = append(argv, "--init")
	}
	argv = append(argv, "--name", name, "--network", spec.NetworkName())
	for _, alias := range spec.Aliases {
		argv = append(argv, "--network-alias", alias)
	}
	for _, addHost := range spec.AddHosts {
		argv = append(argv, "--add-host="+addHost)
	}
	for _, server := range spec.DNS {
		argv = append(argv, "--dns", server)
	}
	// Who the first process is, only when named: decided here because a
	// --cap-drop=ALL container cannot su later.
	if user := spec.user(); user != "" {
		if userns != nil {
			user += ":" + strconv.Itoa(userns.GID)
		}
		argv = append(argv, "--user", user)
	}
	// Devices and supplementary groups right after --user (qits-4169): a
	// device node is usable only through the group that owns it.
	for _, device := range spec.Devices {
		argv = append(argv, "--device", device)
	}
	for _, group := range spec.GroupAdd {
		argv = append(argv, "--group-add", group)
	}
	if spec.ShmSize != "" {
		argv = append(argv, "--shm-size", spec.ShmSize)
	}
	for _, t := range spec.Tmpfs {
		// docker mounts one noexec unless told otherwise
		argv = append(argv, "--tmpfs", t.ContainerPath+":rw,exec,nosuid,nodev,mode=1777,size="+t.Size)
	}
	all, err := merged(ns, labels, spec.ExtraLabels)
	if err != nil {
		return nil, err
	}
	for _, k := range sortedKeys(all) {
		argv = append(argv, "--label", k+"="+all[k])
	}
	// The sandbox: each flag only when the spec asked, so unset stays a
	// different statement from off.
	sec := spec.Security
	if sec.NoNewPrivileges {
		argv = append(argv, "--security-opt=no-new-privileges")
	}
	if sec.CapDropAll {
		argv = append(argv, "--cap-drop=ALL")
	}
	if userns != nil {
		// After the drop, so the bounding set ends with exactly these two.
		argv = append(argv, "--cap-add=SETGID", "--cap-add=SETUID",
			"--security-opt=seccomp="+userns.SeccompProfilePath)
		if userns.AppArmorProfile != "" {
			argv = append(argv, "--security-opt=apparmor="+userns.AppArmorProfile)
		}
	}
	if sec.Memory != "" {
		argv = append(argv, "--memory", sec.Memory)
	}
	if sec.MemorySwap != "" {
		argv = append(argv, "--memory-swap", sec.MemorySwap)
	}
	if sec.PidsLimit != nil {
		argv = append(argv, "--pids-limit", strconv.FormatInt(*sec.PidsLimit, 10))
	}
	if sec.Cpus != "" {
		argv = append(argv, "--cpus", sec.Cpus)
	}
	// A host-survival hint: under memory pressure the kernel reaps a workload first.
	if sec.OomScoreAdj != nil {
		argv = append(argv, "--oom-score-adj", strconv.Itoa(*sec.OomScoreAdj))
	}
	// EPHEMERAL renders nothing: see LifecyclePolicy.
	if policy.RestartsUnlessStopped() {
		argv = append(argv, "--restart", "unless-stopped")
	}
	for _, m := range spec.VolumeMounts {
		argv = append(argv, "-v", m.VolumeName+":"+m.ContainerPath)
	}
	for _, m := range spec.SharedMounts {
		argv = append(argv, "-v", m.SharedName+":"+m.ContainerPath)
	}
	// qits-3545: the long form, because -v cannot say volume-subpath.
	for _, view := range opts.Views {
		if err := view.Validate(); err != nil {
			return nil, err
		}
		argv = append(argv, "--mount", view.Spelling())
	}
	// The one bind, and the only privilege escalation this package renders:
	// here because the spec declared it, and nothing else adds a mount.
	if spec.HostDockerSocket {
		argv = append(argv, "-v", DockerSocket+":"+DockerSocket)
		// The group that makes the bind usable, beside the bind and nowhere else.
		if !isBlank(opts.SocketGroup) {
			group, err := RequireGroup(javaStrip(opts.SocketGroup))
			if err != nil {
				return nil, err
			}
			argv = append(argv, "--group-add", group)
		}
	}
	for _, k := range sortedKeys(spec.Env) {
		argv = append(argv, "-e", k+"="+spec.Env[k])
	}
	// --entrypoint takes one word; the rest lead the arguments after the image.
	if len(spec.Entrypoint) > 0 {
		argv = append(argv, "--entrypoint", spec.Entrypoint[0])
	}
	argv = append(argv, spec.Image)
	if len(spec.Entrypoint) > 1 {
		argv = append(argv, spec.Entrypoint[1:]...)
	}
	return append(argv, spec.Args...), nil
}

// merged is the embedder's labels and the owner's, the owner's re-checked
// against the namespace: the second checkpoint on a value that would forge one.
func merged(ns LabelNamespace, labels, extra map[string]string) (map[string]string, error) {
	owner, err := ns.RequireOwnerLabels(extra)
	if err != nil {
		return nil, err
	}
	all := make(map[string]string, len(labels)+len(owner))
	for k, v := range labels {
		all[k] = v
	}
	for k, v := range owner {
		all[k] = v
	}
	return all, nil
}

func (a Argv) with(words ...string) []string { return append([]string{a.Binary}, words...) }

func (a Argv) one(belt func(string) (string, error), value string, words ...string) ([]string, error) {
	if _, err := belt(value); err != nil {
		return nil, err
	}
	return append(a.with(words...), value), nil
}

// ContainerInspect is container inspect [--format <template>] <reference>:
// any container, by a reference somebody typed. Java: DockerArgv.containerInspect.
func (a Argv) ContainerInspect(reference, format string) ([]string, error) {
	argv := a.with("container", "inspect")
	if format != "" {
		argv = append(argv, "--format", format)
	}
	if _, err := RequireReference(reference); err != nil {
		return nil, err
	}
	return append(argv, reference), nil
}

// InspectTypeContainer is inspect --type container -f <template> <reference>,
// the short -f. Java: DockerArgv.inspectTypeContainer(String, String, String).
func (a Argv) InspectTypeContainer(reference, format string) ([]string, error) {
	if err := requireFormat(format); err != nil {
		return nil, err
	}
	return a.one(RequireReference, reference, "inspect", "--type", "container", "-f", format)
}

// InspectTypeContainerFormat is inspect --type container --format <template>
// <reference>, the long --format (qits-2289).
// Java: DockerArgv.inspectTypeContainerFormat.
func (a Argv) InspectTypeContainerFormat(reference, format string) ([]string, error) {
	if err := requireFormat(format); err != nil {
		return nil, err
	}
	return a.one(RequireReference, reference, "inspect", "--type", "container", "--format", format)
}

// InspectTypeContainers is inspect --type container <reference>...: the
// daemon's own documents, one JSON array, in one call. An empty list is
// refused (docker's usage error). Java: DockerArgv.inspectTypeContainer(String, List).
func (a Argv) InspectTypeContainers(references []string) ([]string, error) {
	if len(references) == 0 {
		return nil, refusal("Invalid inspect: no container named")
	}
	return a.many(RequireReference, references, "inspect", "--type", "container")
}

// Inspect is inspect -f <template> <reference>, the bare inspect.
// Java: DockerArgv.inspect(String, String, String).
func (a Argv) Inspect(reference, format string) ([]string, error) {
	if err := requireFormat(format); err != nil {
		return nil, err
	}
	return a.one(RequireReference, reference, "inspect", "-f", format)
}

// InspectDocument is inspect <reference> with no format: the daemon's whole
// document (a template refuses a key the container omits).
// Java: DockerArgv.inspect(String, String).
func (a Argv) InspectDocument(reference string) ([]string, error) {
	return a.one(RequireReference, reference, "inspect")
}

// Start starts the container already carrying this name; it takes no spec,
// because a start that could restate the sandbox would be a second place to
// write it. Java: DockerArgv.start.
func (a Argv) Start(name string) ([]string, error) {
	return a.one(RequireContainerName, name, "start")
}

// StartByReference is Start of a container by a reference off a ps.
// Java: DockerArgv.startByReference.
func (a Argv) StartByReference(reference string) ([]string, error) {
	return a.one(RequireReference, reference, "start")
}

// Stop stops it, leaving it restartable. Java: DockerArgv.stop.
func (a Argv) Stop(name string) ([]string, error) {
	return a.one(RequireContainerName, name, "stop")
}

// StopByReference is stop -t <seconds> <reference>; a negative grace is
// refused, 0 is docker's "kill at once". Java: DockerArgv.stopByReference.
func (a Argv) StopByReference(reference string, seconds int) ([]string, error) {
	if seconds < 0 {
		return nil, refusal("Invalid stop timeout: " + strconv.Itoa(seconds) + " seconds")
	}
	return a.one(RequireReference, reference, "stop", "-t", strconv.Itoa(seconds))
}

// UpdateRestartNo is update --restart=no <reference>: the retiring runner's
// step out of its successor's way (qits-2302). Java: DockerArgv.updateRestartNo.
func (a Argv) UpdateRestartNo(reference string) ([]string, error) {
	return a.one(RequireReference, reference, "update", "--restart=no")
}

// UpdateMemory is update --memory <bytes> --memory-swap <bytes> <reference>,
// a running container's cap changed in place (qits-2503). Both flags always:
// docker refuses a --memory above the current memory+swap without the swap.
// The swap is -1 (unlimited) or at least the memory. Java: DockerArgv.updateMemory.
func (a Argv) UpdateMemory(reference string, memoryBytes, memorySwapBytes int64) ([]string, error) {
	if memoryBytes <= 0 {
		return nil, refusal("Invalid memory: " + strconv.FormatInt(memoryBytes, 10) + " bytes")
	}
	if memorySwapBytes != -1 && memorySwapBytes < memoryBytes {
		return nil, refusal("Invalid memory swap: " + strconv.FormatInt(memorySwapBytes, 10) +
			" bytes, below the memory of " + strconv.FormatInt(memoryBytes, 10) + " bytes")
	}
	return a.one(RequireReference, reference, "update", "--memory", strconv.FormatInt(memoryBytes, 10),
		"--memory-swap", strconv.FormatInt(memorySwapBytes, 10))
}

// Rm removes it, running or not: every teardown ends here, never at a --rm.
// Java: DockerArgv.rm(String, String).
func (a Argv) Rm(name string) ([]string, error) {
	return a.one(RequireContainerName, name, "rm", "-f")
}

// RmReferences is rm -f <reference>... in one call, in order; an empty list
// is refused. Java: DockerArgv.rm(String, List).
func (a Argv) RmReferences(references []string) ([]string, error) {
	if len(references) == 0 {
		return nil, refusal("Invalid rm: no container named")
	}
	return a.many(RequireReference, references, "rm", "-f")
}

// LogsTail is a bounded tail of a container's output, captured before any
// removal. Java: DockerArgv.logsTail.
func (a Argv) LogsTail(name string, lines int) ([]string, error) {
	if lines <= 0 {
		return nil, refusal("Invalid log tail: " + strconv.Itoa(lines) + " lines")
	}
	return a.one(RequireContainerName, name, "logs", "--tail", strconv.Itoa(lines))
}

// LogsTailSince is logs --tail <lines> [--since <since>] <reference>; a nil
// since renders none. since is the caller's verbatim value (10m, an RFC 3339
// instant), belted as non-empty, no control character, no leading '-'
// (qits-2289). Java: DockerArgv.logsTailSince.
func (a Argv) LogsTailSince(reference string, lines int, since *string) ([]string, error) {
	if lines <= 0 {
		return nil, refusal("Invalid log tail: " + strconv.Itoa(lines) + " lines")
	}
	argv := a.with("logs", "--tail", strconv.Itoa(lines))
	if since != nil {
		if _, err := requireValue("since", *since); err != nil {
			return nil, err
		}
		argv = append(argv, "--since", *since)
	}
	if _, err := RequireReference(reference); err != nil {
		return nil, err
	}
	return append(argv, reference), nil
}

// LogsSince is logs --timestamps --since <since> <reference>, since one word.
// Java: DockerArgv.logsSince.
func (a Argv) LogsSince(reference, since string) ([]string, error) {
	if _, err := requireWord("since", since); err != nil {
		return nil, err
	}
	return a.one(RequireReference, reference, "logs", "--timestamps", "--since", since)
}

// PsByLabels is ps -aq with one label filter per entry, sorted. A listing,
// never a licence to remove. Java: DockerArgv.psByLabels.
func (a Argv) PsByLabels(filters map[string]string) []string {
	argv := a.with("ps", "-aq")
	for _, k := range sortedKeys(filters) {
		argv = append(argv, "--filter", "label="+k+"="+filters[k])
	}
	return argv
}

// PsAllQuiet is ps -aq (--filter F)*, whole filters in order (qits-2289).
// Java: DockerArgv.psAllQuiet.
func (a Argv) PsAllQuiet(filters []string) ([]string, error) {
	return a.filtered(a.with("ps", "-aq"), filters)
}

// PsAllQuietSeparate is ps -a -q [--no-trunc] (--filter F)*.
// Java: DockerArgv.psAllQuietSeparate.
func (a Argv) PsAllQuietSeparate(noTrunc bool, filters []string) ([]string, error) {
	argv := a.with("ps", "-a", "-q")
	if noTrunc {
		argv = append(argv, "--no-trunc")
	}
	return a.filtered(argv, filters)
}

// PsAncestor is ps -a -q --filter ancestor=<image>: what was created from an
// image. Java: DockerArgv.psAncestor.
func (a Argv) PsAncestor(image string) ([]string, error) {
	if _, err := RequireImage(image); err != nil {
		return nil, err
	}
	return a.PsAllQuietSeparate(false, []string{"ancestor=" + image})
}

// Ps is ps [-a] [--no-trunc] [--format <template>], for a person to read.
// Java: DockerArgv.ps(String, boolean, boolean, String).
func (a Argv) Ps(all, noTrunc bool, format string) []string {
	argv := a.with("ps")
	if all {
		argv = append(argv, "-a")
	}
	if noTrunc {
		argv = append(argv, "--no-trunc")
	}
	return withFormat(argv, format)
}

// PsFiltered is ps [-a] (--filter F)* [--format <template>].
// Java: DockerArgv.ps(String, boolean, List, String).
func (a Argv) PsFiltered(all bool, filters []string, format string) ([]string, error) {
	argv := a.with("ps")
	if all {
		argv = append(argv, "-a")
	}
	argv, err := a.filtered(argv, filters)
	if err != nil {
		return nil, err
	}
	return withFormat(argv, format), nil
}

// PsFormatFirst is ps [-a] --format <template> (--filter F)*, the template
// first and required (qits-2289). Java: DockerArgv.psFormatFirst.
func (a Argv) PsFormatFirst(all bool, format string, filters []string) ([]string, error) {
	if err := requireFormat(format); err != nil {
		return nil, err
	}
	argv := a.with("ps")
	if all {
		argv = append(argv, "-a")
	}
	return a.filtered(append(argv, "--format", format), filters)
}

var (
	eventsSinceRe = whole(`[0-9]{1,12}(\.[0-9]{1,9})?`)
	eventActionRe = whole(`[a-z][a-z_]{0,31}`)
)

// Events is events --filter type=container (--filter event=<action>)+
// [--since <unix time>] --format <template>: the node's container events as
// an open stream (qits-3206). Never --until: the caller holds the stream
// under its own deadline and resumes from the last event's time. since is
// unix seconds with an optional fraction; nil is "from now on".
// Java: DockerArgv.events.
func (a Argv) Events(actions []string, since *string, format string) ([]string, error) {
	if len(actions) == 0 {
		return nil, refusal("Invalid event actions: none")
	}
	argv := a.with("events", "--filter", "type=container")
	for _, action := range actions {
		if !eventActionRe.MatchString(action) {
			return nil, refusal("Invalid event action: " + action)
		}
		argv = append(argv, "--filter", "event="+action)
	}
	if since != nil {
		if !eventsSinceRe.MatchString(*since) {
			return nil, refusal("Invalid events since: " + *since)
		}
		argv = append(argv, "--since", *since)
	}
	if err := requireFormat(format); err != nil {
		return nil, err
	}
	if _, err := requireNoControl("format", format); err != nil {
		return nil, err
	}
	return append(argv, "--format", format), nil
}

// Pull fetches the image. Java: DockerArgv.pull(String, String).
func (a Argv) Pull(image string) ([]string, error) {
	return a.one(RequireImage, image, "pull")
}

// PullWithConfig is [--config <dir>] pull <image>: --config is docker's
// global option, before the subcommand; "" renders Pull.
// Java: DockerArgv.pull(String, String, String).
func (a Argv) PullWithConfig(configDir, image string) ([]string, error) {
	return a.withConfig(configDir, "pull", image)
}

// VolumeCreate creates the named volume, labelled (sorted); creating one that
// exists is docker's no-op. Java: DockerArgv.volumeCreate(String, LabelNamespace, VolumeSpec, Map).
func (a Argv) VolumeCreate(ns LabelNamespace, spec VolumeSpec, labels map[string]string) ([]string, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	all, err := merged(ns, labels, spec.ExtraLabels)
	if err != nil {
		return nil, err
	}
	argv := a.with("volume", "create")
	for _, k := range sortedKeys(all) {
		argv = append(argv, "--label", k+"="+all[k])
	}
	if spec.Directory != "" {
		argv = append(argv, "--driver", "local", "--opt", "type=none", "--opt", "o=bind", "--opt", "device="+spec.Directory)
	}
	return append(argv, spec.Name), nil
}

// VolumeCreateNamed is volume create <name>, unlabelled.
// Java: DockerArgv.volumeCreate(String, String).
func (a Argv) VolumeCreateNamed(name string) ([]string, error) {
	return a.one(RequireVolumeName, name, "volume", "create")
}

// VolumeRm removes the named volume. Java: DockerArgv.volumeRm.
func (a Argv) VolumeRm(name string) ([]string, error) {
	return a.one(RequireVolumeName, name, "volume", "rm")
}

// VolumeLsByLabels is volume ls -q with one label filter per entry, sorted.
// Java: DockerArgv.volumeLs(String, Map).
func (a Argv) VolumeLsByLabels(filters map[string]string) []string {
	argv := a.with("volume", "ls", "-q")
	for _, k := range sortedKeys(filters) {
		argv = append(argv, "--filter", "label="+k+"="+filters[k])
	}
	return argv
}

// VolumeLs is volume ls [--format <template>]. Java: DockerArgv.volumeLs(String, String).
func (a Argv) VolumeLs(format string) []string { return withFormat(a.with("volume", "ls"), format) }

// VolumeLsFiltered is volume ls (--filter F)* [--format <template>] (qits-2289).
// Java: DockerArgv.volumeLs(String, List, String).
func (a Argv) VolumeLsFiltered(filters []string, format string) ([]string, error) {
	argv, err := a.filtered(a.with("volume", "ls"), filters)
	if err != nil {
		return nil, err
	}
	return withFormat(argv, format), nil
}

// VolumeInspect is volume inspect <name>; exit 0 is "it exists".
// Java: DockerArgv.volumeInspect(String, String).
func (a Argv) VolumeInspect(name string) ([]string, error) {
	return a.one(RequireVolumeName, name, "volume", "inspect")
}

// VolumeInspectFormat is volume inspect --format <template> <name>.
// Java: DockerArgv.volumeInspect(String, String, String).
func (a Argv) VolumeInspectFormat(name, format string) ([]string, error) {
	if err := requireFormat(format); err != nil {
		return nil, err
	}
	return a.one(RequireVolumeName, name, "volume", "inspect", "--format", format)
}

// KeyValue is one entry of an ordered map: Java's SequencedMap.
type KeyValue struct{ Key, Value string }

// BridgeNetworkCreate is network create --driver bridge (--label K=V)*
// (--opt K=V)* <network>: a node-local bridge an embedder owns by its label
// (qits-2289). Labels then options, each in the caller's order.
// Java: DockerArgv.bridgeNetworkCreate.
func (a Argv) BridgeNetworkCreate(labels, options []KeyValue, network string) ([]string, error) {
	argv := a.with("network", "create", "--driver", "bridge")
	for _, l := range labels {
		if _, err := RequireExtraLabelKey(l.Key); err != nil {
			return nil, err
		}
		if _, err := requireNoControl("label value", l.Value); err != nil {
			return nil, err
		}
		argv = append(argv, "--label", l.Key+"="+l.Value)
	}
	for _, o := range options {
		if _, err := requireOptionKey("network option", o.Key); err != nil {
			return nil, err
		}
		if _, err := requireNoControl("network option value", o.Value); err != nil {
			return nil, err
		}
		argv = append(argv, "--opt", o.Key+"="+o.Value)
	}
	if _, err := RequireNetwork(network); err != nil {
		return nil, err
	}
	return append(argv, network), nil
}

// NetworkConnect joins an existing container onto one further network.
// Java: DockerArgv.networkConnect.
func (a Argv) NetworkConnect(network, name string) ([]string, error) {
	if _, err := RequireNetwork(network); err != nil {
		return nil, err
	}
	return a.one(RequireContainerName, name, "network", "connect", network)
}

// NetworkRm is network rm <network>, belted. Java: DockerArgv.networkRm.
func (a Argv) NetworkRm(network string) ([]string, error) {
	return a.one(RequireNetwork, network, "network", "rm")
}

// DiskUsageFormat is one line per store of docker system df:
// <type>|<count>|<active>|<size>|<reclaimable>. Java: DockerArgv.DISK_USAGE_FORMAT.
const DiskUsageFormat = "{{.Type}}|{{.TotalCount}}|{{.Active}}|{{.Size}}|{{.Reclaimable}}"

// VolumeUsageFormat is one line per local volume of system df -v:
// <name>|<links>|<size> (qits-3677); docker turns the \n into a newline.
// Java: DockerArgv.VOLUME_USAGE_FORMAT.
const VolumeUsageFormat = `{{range .Volumes}}{{.Name}}|{{.Links}}|{{.Size}}\n{{end}}`

// ImageFormat is one line per repository:tag: <id>|<repository>|<tag>|<createdAt>|<size>.
// Java: DockerArgv.IMAGE_FORMAT.
const ImageFormat = "{{.ID}}|{{.Repository}}|{{.Tag}}|{{.CreatedAt}}|{{.Size}}"

// VolumeDetailFormat is a volume's creation time, then its labels one k=v per
// line, ranged rather than indexed. Java: DockerArgv.VOLUME_DETAIL_FORMAT.
const VolumeDetailFormat = `{{.CreatedAt}}{{"\n"}}{{range $k, $v := .Labels}}{{$k}}={{$v}}{{"\n"}}{{end}}`

// SystemDf is what the host's four stores hold. Java: DockerArgv.systemDf(String).
func (a Argv) SystemDf() []string { return a.with("system", "df", "--format", DiskUsageFormat) }

// SystemDfVolumes is system df -v --format VolumeUsageFormat: every volume's
// size and links. Slow; give it TimeoutVolumeUsage and the listing bound.
// Java: DockerArgv.systemDfVolumes.
func (a Argv) SystemDfVolumes() []string {
	return a.with("system", "df", "-v", "--format", VolumeUsageFormat)
}

// SystemDfFormat is system df [--format <template>]. Java: DockerArgv.systemDf(String, String).
func (a Argv) SystemDfFormat(format string) []string {
	return withFormat(a.with("system", "df"), format)
}

// Info is info [--format <template>]. Java: DockerArgv.info.
func (a Argv) Info(format string) []string { return withFormat(a.with("info"), format) }

// Version is version [--format <template>], the cheapest question a daemon
// answers. Java: DockerArgv.version.
func (a Argv) Version(format string) []string { return withFormat(a.with("version"), format) }

// ImageLs is every image, --all (on the containerd store a plain ls hides the
// dangling ones), with ImageFormat. Java: DockerArgv.imageLs(String).
func (a Argv) ImageLs() []string {
	return a.with("image", "ls", "--all", "--no-trunc", "--format", ImageFormat)
}

// ImageLsFormat is image ls --no-trunc [--format <template>], without --all.
// Java: DockerArgv.imageLs(String, String).
func (a Argv) ImageLsFormat(format string) []string {
	return withFormat(a.with("image", "ls", "--no-trunc"), format)
}

// ImageInspect is image inspect -f <template> <image>, the short -f.
// Java: DockerArgv.imageInspect(String, String, String).
func (a Argv) ImageInspect(image, format string) ([]string, error) {
	if err := requireFormat(format); err != nil {
		return nil, err
	}
	return a.one(RequireImage, image, "image", "inspect", "-f", format)
}

// ImageInspectDocument is image inspect <image>, the daemon's whole document.
// Java: DockerArgv.imageInspect(String, String).
func (a Argv) ImageInspectDocument(image string) ([]string, error) {
	return a.one(RequireImage, image, "image", "inspect")
}

// ImageInspectFormat is image inspect --format <template> <image> (qits-2289).
// Java: DockerArgv.imageInspectFormat.
func (a Argv) ImageInspectFormat(image, format string) ([]string, error) {
	if err := requireFormat(format); err != nil {
		return nil, err
	}
	return a.one(RequireImage, image, "image", "inspect", "--format", format)
}

// PsImageReferences is what every container was created from: .Image, a
// reference or a bare id (.ImageID is no ps field). Java: DockerArgv.psImageReferences.
func (a Argv) PsImageReferences() []string {
	return a.with("ps", "-a", "--no-trunc", "--format", "{{.Image}}")
}

// ImageRm removes one untagged image by id, never forced.
// Java: DockerArgv.imageRm.
func (a Argv) ImageRm(id string) ([]string, error) {
	return a.one(RequireImageID, id, "image", "rm")
}

// ImageRmRefs removes a tagged image by every reference naming it, in one
// call, never forced. Java: DockerArgv.imageRmRefs.
func (a Argv) ImageRmRefs(references []string) ([]string, error) {
	if len(references) == 0 {
		return nil, refusal("Invalid image references: none")
	}
	return a.many(RequireImage, references, "image", "rm")
}

// ImagePruneDangling is image prune -f: dangling only, never -a, the runner
// toolkit's own pass (qits-2302). Java: DockerArgv.imagePruneDangling.
func (a Argv) ImagePruneDangling() []string { return a.with("image", "prune", "-f") }

// VolumeInspectDetail is a volume's creation time and labels, VolumeDetailFormat.
// Java: DockerArgv.volumeInspectDetail.
func (a Argv) VolumeInspectDetail(name string) ([]string, error) {
	return a.one(RequireVolumeName, name, "volume", "inspect", "--format", VolumeDetailFormat)
}

// PsBuildxBuilders is the builder containers on this host.
// Java: DockerArgv.psBuildxBuilders.
func (a Argv) PsBuildxBuilders() []string {
	return a.with("ps", "-a", "--filter", "name="+BuilderPrefix, "--format", "{{.Names}}")
}

// BuilderPrune prunes the host builder's cache down to keepStorageBytes,
// --all (otherwise only dangling records) and in BYTES (the deprecated
// --keep-storage alias every docker understands). Java: DockerArgv.builderPrune.
func (a Argv) BuilderPrune(keepStorageBytes int64) ([]string, error) {
	if _, err := RequireKeepStorageBytes(keepStorageBytes); err != nil {
		return nil, err
	}
	return a.with("builder", "prune", "--all", "--force", "--keep-storage",
		strconv.FormatInt(keepStorageBytes, 10)), nil
}

// BuildxDu is what the host builder's cache holds. Java: DockerArgv.buildxDu.
func (a Argv) BuildxDu() []string { return a.with("buildx", "du") }

// BuildxConfigDir is where the buildx plugin keeps its state: $DOCKER_CONFIG
// may be read-only. Java: DockerArgv.BUILDX_CONFIG_DIR.
const BuildxConfigDir = "/tmp/qits-buildx"

// BuildxEnvironment is the environment the host build-cache calls run with.
// Java: DockerArgv.buildxEnvironment.
func BuildxEnvironment() map[string]string {
	return map[string]string{"BUILDX_CONFIG": BuildxConfigDir}
}

// BuildctlPrune prunes one builder container's cache from inside it; the
// container and the command are constants, buildctl's --keep-storage is in
// MEGABYTES, rounded up. Java: DockerArgv.buildctlPrune.
func (a Argv) BuildctlPrune(container string, keepStorageBytes int64) ([]string, error) {
	mb, err := keepStorageMegabytes(keepStorageBytes)
	if err != nil {
		return nil, err
	}
	if _, err := RequireBuilderContainer(container); err != nil {
		return nil, err
	}
	return a.with("exec", container, "buildctl", "prune", "--keep-storage", strconv.FormatInt(mb, 10)), nil
}

// BuildctlDu is what one builder container's cache holds. Java: DockerArgv.buildctlDu.
func (a Argv) BuildctlDu(container string) ([]string, error) {
	if _, err := RequireBuilderContainer(container); err != nil {
		return nil, err
	}
	return a.with("exec", container, "buildctl", "du"), nil
}

// megabyte is buildctl's, the decimal one.
const megabyte int64 = 1_000_000

// keepStorageMegabytes rounds up, so a rounding error keeps cache.
// Java: DockerArgv.keepStorageMegabytes.
func keepStorageMegabytes(keepStorageBytes int64) (int64, error) {
	bytes, err := RequireKeepStorageBytes(keepStorageBytes)
	if err != nil {
		return 0, err
	}
	return (bytes + megabyte - 1) / megabyte, nil
}

// withFormat is head, then --format <format> unless format is "".
func withFormat(head []string, format string) []string {
	if format == "" {
		return head
	}
	return append(head, "--format", format)
}

// requireFormat is Java's Objects.requireNonNull(format, "format"): a
// template the builder cannot do without.
func requireFormat(format string) error {
	if format == "" {
		return refusal("Invalid format: none")
	}
	return nil
}

// filtered appends (--filter F)*, each belted free of control characters.
func (a Argv) filtered(argv, filters []string) ([]string, error) {
	for _, f := range filters {
		if _, err := requireNoControl("filter", f); err != nil {
			return nil, err
		}
		argv = append(argv, "--filter", f)
	}
	return argv, nil
}

func (a Argv) many(belt func(string) (string, error), values []string, words ...string) ([]string, error) {
	argv := a.with(words...)
	for _, v := range values {
		if _, err := belt(v); err != nil {
			return nil, err
		}
		argv = append(argv, v)
	}
	return argv, nil
}
