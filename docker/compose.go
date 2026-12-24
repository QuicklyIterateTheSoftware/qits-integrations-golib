package docker

// The docker compose plugin, as pure functions — DockerArgv's discipline. Two
// commands, both qits-bootstrap-cli's (qits-2212): whether the plugin is
// there at all, and the teardown of a project an older bootstrap brought up
// with compose before the seed moved onto a swarm stack. Nothing on the
// platform brings anything UP with compose any more, so there is no up here.
// Java: docker.ComposeArgv.

// ComposeVersion is compose version: the plugin answers, or the CLI says it
// has no such command. Java: ComposeArgv.version.
func (a Argv) ComposeVersion() []string { return a.with("compose", "version") }

// ComposeDown is compose -p <project> -f <file> down. The project is belted
// as a reference (compose names its containers and networks after it), the
// file as a host path. Java: ComposeArgv.down.
func (a Argv) ComposeDown(project, composeFile string) ([]string, error) {
	if _, err := RequireReferenceOf("compose project", project); err != nil {
		return nil, err
	}
	if _, err := requireHostPath("compose file", composeFile); err != nil {
		return nil, err
	}
	return a.with("compose", "-p", project, "-f", composeFile, "down"), nil
}
