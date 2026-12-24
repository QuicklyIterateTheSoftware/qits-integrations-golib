package docker

import "strconv"

// The DockerArgv builders only qits-bootstrap-cli calls (qits-2212, ported
// for the Go CLI in qits-4295): the images it builds, tags, loads, pushes and
// pulls, the containers it creates, fills, starts attached and removes, and
// the networks, volumes and buildx builders an unwrap takes away. Element
// order is the Java library's, element for element.

// StartAttached is start -a <reference>: start a created container and stay
// attached to its output until it exits; the exit code is the container's.
// qits-bootstrap-cli's seed builds (qits-2212), run through Stream so every
// line arrives as it is printed. Java: DockerArgv.startAttached.
func (a Argv) StartAttached(reference string) ([]string, error) {
	return a.one(RequireReference, reference, "start", "-a")
}

// RmStopped is rm <reference>, without -f: a container that has exited, a
// created one after its StartAttached returned. Docker refuses a running one,
// which is the point of leaving the force out. Java: DockerArgv.rmStopped.
func (a Argv) RmStopped(reference string) ([]string, error) {
	return a.one(RequireReference, reference, "rm")
}

// LogsTailByReference is LogsTail of any container on the host by a
// reference rather than a name this library gave it. The count is two
// elements, never --tail=N, and bounding it is the caller's.
// Java: DockerArgv.logsTailByReference.
func (a Argv) LogsTailByReference(reference string, lines int) ([]string, error) {
	if lines <= 0 {
		return nil, refusal("Invalid log tail: " + strconv.Itoa(lines) + " lines")
	}
	return a.one(RequireReference, reference, "logs", "--tail", strconv.Itoa(lines))
}

// Push is [--config <dir>] push <image>, as PullWithConfig: the docker CLI
// pointed at a config directory of the caller's, where the registry
// credential is a file and never an argument; "" states none.
// Java: DockerArgv.push.
func (a Argv) Push(configDir, image string) ([]string, error) {
	return a.withConfig(configDir, "push", image)
}

// withConfig is [--config <dir>] <verb> <image>: --config is docker's GLOBAL
// option, so it comes before the subcommand. Java: DockerArgv.withConfig.
func (a Argv) withConfig(configDir, verb, image string) ([]string, error) {
	argv := a.with()
	if configDir != "" {
		if _, err := requireHostPath("docker config directory", configDir); err != nil {
			return nil, err
		}
		argv = append(argv, "--config", configDir)
	}
	if _, err := RequireImage(image); err != nil {
		return nil, err
	}
	return append(argv, verb, image), nil
}

// Tag is tag <source> <target>: a second local name for an image. Both are
// belted refs. Java: DockerArgv.tag.
func (a Argv) Tag(source, target string) ([]string, error) {
	if _, err := RequireImage(source); err != nil {
		return nil, err
	}
	return a.one(RequireImage, target, "tag", source)
}

// Load is load -i <archive>: an image tarball on the host into the daemon.
// Java: DockerArgv.load.
func (a Argv) Load(archive string) ([]string, error) {
	if _, err := requireHostPath("image archive", archive); err != nil {
		return nil, err
	}
	return a.with("load", "-i", archive), nil
}

// Build is build -f <dockerfile> -t <tag> <context>: a build on the host
// daemon's own builder. The paths are the docker CLI's to read, so they are
// this process's paths. Java: DockerArgv.build.
func (a Argv) Build(dockerfile, tag, context string) ([]string, error) {
	if _, err := requireHostPath("dockerfile", dockerfile); err != nil {
		return nil, err
	}
	if _, err := RequireImage(tag); err != nil {
		return nil, err
	}
	if _, err := requireHostPath("build context", context); err != nil {
		return nil, err
	}
	return a.with("build", "-f", dockerfile, "-t", tag, context), nil
}

// CpIn is cp <host path> <container>:<path>: into a container, typically a
// created one before its StartAttached. The host path is read by the docker
// CLI, so it is this process's; the container path is absolute and carries no
// ':'. Java: DockerArgv.cpIn.
func (a Argv) CpIn(hostPath, container, containerPath string) ([]string, error) {
	if _, err := requireHostPath("host path", hostPath); err != nil {
		return nil, err
	}
	in, err := containerAt(container, containerPath)
	if err != nil {
		return nil, err
	}
	return a.with("cp", hostPath, in), nil
}

// CpOut is cp <container>:<path> <host path>: out of a container; CpIn
// reversed. Java: DockerArgv.cpOut.
func (a Argv) CpOut(container, containerPath, hostPath string) ([]string, error) {
	out, err := containerAt(container, containerPath)
	if err != nil {
		return nil, err
	}
	if _, err := requireHostPath("host path", hostPath); err != nil {
		return nil, err
	}
	return a.with("cp", out, hostPath), nil
}

// containerAt is <reference>:<container path>, both belted.
func containerAt(container, containerPath string) (string, error) {
	if _, err := RequireReference(container); err != nil {
		return "", err
	}
	if _, err := RequireContainerPath(containerPath); err != nil {
		return "", err
	}
	return container + ":" + containerPath, nil
}

// NetworkInspect is network inspect -f <template> <network>: the short -f,
// qits-bootstrap-cli's (qits-2212); SwarmNetworkInspect spells --format and
// leaves the name unbelted. This one belts it.
// Java: DockerArgv.networkInspect(String, String, String).
func (a Argv) NetworkInspect(network, format string) ([]string, error) {
	if err := requireFormat(format); err != nil {
		return nil, err
	}
	return a.one(RequireNetwork, network, "network", "inspect", "-f", format)
}

// NetworkDisconnect is network disconnect <network> <container>: the one
// network disconnect, and it is an embedder's own (qits-bootstrap-cli's
// unwrap, qits-2212): taking its own containers off a network it is about to
// remove. Nothing a ContainerSpec describes is ever disconnected.
// Java: DockerArgv.networkDisconnect.
func (a Argv) NetworkDisconnect(network, container string) ([]string, error) {
	if _, err := RequireNetwork(network); err != nil {
		return nil, err
	}
	return a.one(RequireReference, container, "network", "disconnect", network)
}

// Images is images [--format <template>]: the plain listing, with neither
// --all nor --no-trunc: qits-bootstrap-cli's unwrap (qits-2212) reads
// repository:tag off it. Java: DockerArgv.images.
func (a Argv) Images(format string) []string { return withFormat(a.with("images"), format) }

// RmiForce is rmi -f <image>...: FORCED, and so not a collection: everything
// else refuses -f because a garbage collection must lose to a reference
// somebody else holds. This is a teardown that means to win —
// qits-bootstrap-cli's unwrap (qits-2212), removing the images of a platform
// it is taking off the machine. Each reference is belted; an empty list is
// refused. Java: DockerArgv.rmiForce.
func (a Argv) RmiForce(references []string) ([]string, error) {
	if len(references) == 0 {
		return nil, refusal("Invalid image references: none")
	}
	return a.many(RequireImage, references, "rmi", "-f")
}

// VolumeLsDanglingShort is volume ls -q -f dangling=true, the filter spelled
// -f — qits-bootstrap-cli's (qits-2212), element for element.
// Java: DockerArgv.volumeLsDanglingShort.
func (a Argv) VolumeLsDanglingShort() []string {
	return a.with("volume", "ls", "-q", "-f", "dangling=true")
}

// BuildxLs is buildx ls: the host's buildx builders, one table. A read.
// Java: DockerArgv.buildxLs.
func (a Argv) BuildxLs() []string { return a.with("buildx", "ls") }

// BuildxRm is buildx rm <builder>: one builder by name; qits-bootstrap-cli
// (qits-2212) retires its legacy docker-container builders with it. The name
// is belted as a reference. Java: DockerArgv.buildxRm.
func (a Argv) BuildxRm(builder string) ([]string, error) {
	return a.one(func(v string) (string, error) { return RequireReferenceOf("builder", v) },
		builder, "buildx", "rm")
}
