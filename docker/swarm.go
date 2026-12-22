package docker

// The swarm-side reads the runner makes. Their element order is
// qits-deployments-service's, which SwarmArgvTest copied; the references
// are configured or read off the daemon, so (as in Java) they are not belted.
// Java: docker.SwarmArgv (labelFilter, networkInspect, serviceInspect,
// serviceLsQuiet, containerInspect).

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
