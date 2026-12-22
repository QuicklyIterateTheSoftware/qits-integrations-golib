//go:build !unix

package docker

// groupOf has no unix gid to read here: no group. Java: DockerSocketGroup.groupOf.
func groupOf(string) string { return "" }
