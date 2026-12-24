package docker

import (
	"strconv"
	"strings"
)

// The swarm command lines the runner and qits-bootstrap-cli make. Their
// element order is qits-deployments-service's, which SwarmArgvTest copied;
// the references are configured or read off the daemon, so (as in Java) they
// are not belted — except where the Java builder belts them: the bootstrap's
// own commands (qits-2212) run requireReference on a service, stack or
// secret, and requireHostPath on a stack file. Go templates (--format) and
// filters (--filter) are the caller's, rendered as given. Java: docker.SwarmArgv
// (labelFilter, networkInspect, serviceInspect, serviceLsQuiet,
// containerInspect, and the bootstrap's: serviceForceUpdate, serviceEnvAdd,
// serviceLogsTail, serviceLs, serviceRmReferences, swarmInit, stackDeploy,
// stackRm, secretInspect, secretCreateFromStdin, overlayNetworkCreate,
// networkLs).

// LabelFilter is label=<key>=<value>, the filter for one label's value.
// Java: SwarmArgv.labelFilter(String, String).
func LabelFilter(key, value string) string { return "label=" + key + "=" + value }

// LabelPresent is label=<key>, the filter for a label's presence.
// Java: SwarmArgv.labelFilter(String).
func LabelPresent(key string) string { return "label=" + key }

// SwarmNetworkInspect is network inspect [--format <template>] <network>,
// the name as given. Java: SwarmArgv.networkInspect.
func (a Argv) SwarmNetworkInspect(network, format string) []string {
	return append(withFormat(a.with("network", "inspect"), format), network)
}

// ServiceInspect is service inspect [--format <template>] <service>.
// Java: SwarmArgv.serviceInspect(String, String, String).
func (a Argv) ServiceInspect(service, format string) []string {
	return append(withFormat(a.with("service", "inspect"), format), service)
}

// ServiceLsQuiet is service ls -q (--filter F)*: the ids of the matching
// services. Java: SwarmArgv.serviceLsQuiet.
func (a Argv) ServiceLsQuiet(filters []string) []string {
	argv := a.with("service", "ls", "-q")
	for _, f := range filters {
		argv = append(argv, "--filter", f)
	}
	return argv
}

// SwarmContainerInspect is inspect --format <template> <container>: a task
// container, typically this process's own. Java: SwarmArgv.containerInspect.
func (a Argv) SwarmContainerInspect(container, format string) []string {
	return a.with("inspect", "--format", format, container)
}

// ServiceForceUpdate is service update --detach --force <service>: swarm's
// bounce — same spec, new tasks. Java: SwarmArgv.serviceForceUpdate.
func (a Argv) ServiceForceUpdate(service string) []string {
	return a.with("service", "update", "--detach", "--force", service)
}

// ServiceEnvAdd is service update (--env-add K=V)* <service>: only the
// environment, and without --detach: the CLI waits for the service to
// converge, which is the caller's whole question (qits-bootstrap-cli releasing
// a seed service's self-seed, qits-2212). Not a serviceUpdate, which restates
// a spec; this states one change. The service is a belted reference; each
// entry is K=V with a POSIX-shaped key. An empty list is refused.
// Java: SwarmArgv.serviceEnvAdd.
func (a Argv) ServiceEnvAdd(service string, env []string) ([]string, error) {
	if len(env) == 0 {
		return nil, refusal("Invalid service env-add: no variable")
	}
	argv := a.with("service", "update")
	for _, entry := range env {
		split := strings.IndexByte(entry, '=')
		if split <= 0 {
			return nil, refusal("Invalid environment entry: " + Safely(entry))
		}
		if _, err := RequireEnvKey(entry[:split]); err != nil {
			return nil, err
		}
		argv = append(argv, "--env-add", entry)
	}
	if _, err := RequireReferenceOf("service", service); err != nil {
		return nil, err
	}
	return append(argv, service), nil
}

// ServiceLogsTail is service logs --tail N <service-or-task>: a service's
// output, or one task's. Java: SwarmArgv.serviceLogsTail.
func (a Argv) ServiceLogsTail(serviceOrTask string, lines int) ([]string, error) {
	if lines <= 0 {
		return nil, refusal("Invalid log tail: " + strconv.Itoa(lines) + " lines")
	}
	return a.with("service", "logs", "--tail", strconv.Itoa(lines), serviceOrTask), nil
}

// ServiceLs is service ls (--filter F)* [--format <template>]: the services,
// for a person to read. Java: SwarmArgv.serviceLs.
func (a Argv) ServiceLs(filters []string, format string) []string {
	return withFormat(swarmFilters(a.with("service", "ls"), filters), format)
}

// ServiceRmReferences is service rm <service>..., in the order given, with
// every name belted as a reference — for names an embedder read off a
// listing and must not hand on unchecked (qits-bootstrap-cli's unwrap,
// qits-2212). An empty list is refused. Java: SwarmArgv.serviceRmReferences.
func (a Argv) ServiceRmReferences(services []string) ([]string, error) {
	if len(services) == 0 {
		return nil, refusal("Invalid service rm: no service named")
	}
	return a.many(func(v string) (string, error) { return RequireReferenceOf("service", v) },
		services, "service", "rm")
}

// SwarmInit is swarm init: this daemon becomes a single-node swarm's
// manager. Java: SwarmArgv.swarmInit.
func (a Argv) SwarmInit() []string { return a.with("swarm", "init") }

// StackDeploy is stack deploy --resolve-image never -c <file> <stack>.
// never because the images a bootstrap deploys are on this daemon and
// nowhere a registry could be asked about yet; no --prune, because what the
// file leaves out is somebody else's to remove. Java: SwarmArgv.stackDeploy.
func (a Argv) StackDeploy(composeFile, stack string) ([]string, error) {
	if _, err := requireHostPath("stack file", composeFile); err != nil {
		return nil, err
	}
	if _, err := RequireReferenceOf("stack", stack); err != nil {
		return nil, err
	}
	return a.with("stack", "deploy", "--resolve-image", "never", "-c", composeFile, stack), nil
}

// StackRm is stack rm <stack>. Java: SwarmArgv.stackRm.
func (a Argv) StackRm(stack string) ([]string, error) {
	if _, err := RequireReferenceOf("stack", stack); err != nil {
		return nil, err
	}
	return a.with("stack", "rm", stack), nil
}

// SecretInspect is secret inspect <name>: whether a secret exists (exit
// zero); its document carries no value. The name is a belted reference.
// Java: SwarmArgv.secretInspect(String, String).
func (a Argv) SecretInspect(name string) ([]string, error) {
	if _, err := RequireReferenceOf("secret", name); err != nil {
		return nil, err
	}
	return a.with("secret", "inspect", name), nil
}

// SecretCreateFromStdin is secret create <name> -: the value read from
// STDIN, so it is on no command line. The caller feeds it (Stream takes a
// stdin text) and masks it. Java: SwarmArgv.secretCreateFromStdin.
func (a Argv) SecretCreateFromStdin(name string) ([]string, error) {
	if _, err := RequireReferenceOf("secret", name); err != nil {
		return nil, err
	}
	return a.with("secret", "create", name, "-"), nil
}

// OverlayNetworkCreate is network create -d overlay [--attachable]
// [--opt encrypted] [--subnet S] (--label L)* N. --attachable is what lets
// plain docker run containers join a network services live on. Labels are
// key=value, as given. subnet is a CIDR, or "" to let docker pick one.
// Java: SwarmArgv.overlayNetworkCreate.
func (a Argv) OverlayNetworkCreate(network string, attachable, encrypted bool, subnet string,
	labels []string) []string {
	argv := a.with("network", "create", "-d", "overlay")
	if attachable {
		argv = append(argv, "--attachable")
	}
	if encrypted {
		argv = append(argv, "--opt", "encrypted")
	}
	if subnet != "" {
		argv = append(argv, "--subnet", subnet)
	}
	for _, label := range labels {
		argv = append(argv, "--label", label)
	}
	return append(argv, network)
}

// NetworkLs is network ls (--filter F)* [--format <template>].
// Java: SwarmArgv.networkLs.
func (a Argv) NetworkLs(filters []string, format string) []string {
	return withFormat(swarmFilters(a.with("network", "ls"), filters), format)
}

// swarmFilters is SwarmArgv.filters: (--filter F)*, as given (unlike
// DockerArgv's, which refuses a control character).
func swarmFilters(argv, filters []string) []string {
	for _, f := range filters {
		argv = append(argv, "--filter", f)
	}
	return argv
}
