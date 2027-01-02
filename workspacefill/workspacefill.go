// Package workspacefill is the command that fills a workspace's directory or a release's bare git store
// from the git mirror of its node (qits-5400, qits-5999, qits-5405). qits-workspaces runs Command in a
// container on a node (as the workspace user, non-root, 1000:1000), the qits CLI on a person's machine,
// with only Root mounted at Root, and in an image with bash, git and flock, such as the workspace image.
// qits-release-service runs BareScript / BareCommand in its keeper container (with /bin/sh and git) to
// hardlink one bare repository for a release request.
package workspacefill

import (
	_ "embed"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const (
	// Root is the dedicated local sub-root for the node's git mirror, workspace checkouts, and release stores.
	Root = "/srv/qits/qits-workspaces/node-work"
	// Mirror holds the mirror's repositories, <project id>/<name>.git.
	Mirror = Root + "/mirror/githost"
	// Workspaces holds one directory per workspace, <workspace id>.
	Workspaces = Root + "/workspaces"
	// Releases holds one directory per release request, <work key>.
	Releases = Root + "/releases"
	// NotInMirror is the exit code when the mirror does not hold a usable repository: another node may have it,
	// or a release can fall back to githost.
	NotInMirror = 3
	// Busy is the exit code when other workspaces were being filled for minutes: nothing is wrong, try again.
	Busy = 4
)

//go:embed fill.sh
var script string

//go:embed bare.sh
var bareScript string

// Project is one wrapper to link, at base/<Slug> of the workspace.
type Project struct{ ID, Slug, Wrapper string }

var (
	plain     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	ownerRule = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*(:[A-Za-z0-9_][A-Za-z0-9_.-]*)?$`)
)

// Command is the container's command. gitBase is what origins begin with, such as https://<githost>/git.
func Command(workspace, gitBase string, projects []Project) ([]string, error) {
	if !plain.MatchString(workspace) {
		return nil, fmt.Errorf("not a workspace id: %q", workspace)
	}
	if !strings.HasPrefix(gitBase, "https://") && !strings.HasPrefix(gitBase, "http://") {
		return nil, fmt.Errorf("not a git base: %q", gitBase)
	}
	if len(projects) == 0 {
		return nil, errors.New("no project to fill the workspace with")
	}
	out := []string{"bash", "-c", script, "qits-workspace-fill", workspace, gitBase}
	slugs := map[string]bool{}
	for _, p := range projects {
		for _, v := range []string{p.ID, p.Slug, p.Wrapper} {
			if !plain.MatchString(v) {
				return nil, fmt.Errorf("not a plain name in project %+v: %q", p, v)
			}
		}
		if slugs[p.Slug] {
			return nil, fmt.Errorf("two projects are called %s", p.Slug)
		}
		slugs[p.Slug] = true
		out = append(out, p.ID, p.Slug, p.Wrapper)
	}
	return out, nil
}

// Directory is the host directory of a workspace.
func Directory(workspace string) string { return Workspaces + "/" + workspace }

// ReleaseDirectory is the host directory of a release request.
func ReleaseDirectory(workKey string) string { return Releases + "/" + workKey }

// BareScript is the embedded POSIX /bin/sh script that hardlinks one bare repository from the node's
// git mirror into a destination directory:
//
//	sh -c "$script" qits-bare-link <project id> <repository> <destination> [owner]
//
// It resolves the mirror at ${QITS_FILL_MIRROR:-${QITS_FILL_ROOT:-Root}/mirror/githost} and exits
// NotInMirror (3) when the mirror does not hold a usable repository.
func BareScript() string { return bareScript }

// BareCommand is the POSIX /bin/sh command that hardlinks one bare repository from the node's git mirror
// into dest. When owner is non-empty (for example "1001:1001"), only directories, symlinks, and
// non-hardlinked files (link count 1) are chowned so mirror packfile inodes are never modified.
func BareCommand(project, repo, dest, owner string) ([]string, error) {
	if !validPlainName(project) {
		return nil, fmt.Errorf("not a project id: %q", project)
	}
	if !validPlainName(repo) {
		return nil, fmt.Errorf("not a repository name: %q", repo)
	}
	if !validDest(dest) {
		return nil, fmt.Errorf("not a destination path: %q", dest)
	}
	if owner != "" && !ownerRule.MatchString(owner) {
		return nil, fmt.Errorf("not an owner: %q", owner)
	}
	out := []string{"sh", "-c", bareScript, "qits-bare-link", project, repo, dest}
	if owner != "" {
		out = append(out, owner)
	}
	return out, nil
}

func validPlainName(s string) bool {
	return plain.MatchString(s) && !strings.Contains(s, "..")
}

func validDest(dest string) bool {
	if dest == "" || strings.HasPrefix(dest, "-") || strings.ContainsAny(dest, "\x00\r\n") {
		return false
	}
	trimmed := strings.TrimRight(dest, "/")
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		return false
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}
