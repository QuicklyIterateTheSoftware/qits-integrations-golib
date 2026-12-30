// Package workspacefill is the command that fills a workspace's directory from the git mirror of its node
// (qits-5400, qits-5999). qits-workspaces runs it in a container on a node, the qits CLI on a person's machine:
// as the workspace user (non-root, 1000:1000), with only Root mounted at Root, and in an image with bash, git
// and flock, such as the workspace image.
package workspacefill

import (
	_ "embed"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const (
	// Root is the dedicated local sub-root for the node's git mirror and workspace checkouts.
	Root = "/srv/qits/qits-workspaces/node-work"
	// Mirror holds the mirror's repositories, <project id>/<name>.git.
	Mirror = Root + "/mirror/githost"
	// Workspaces holds one directory per workspace, <workspace id>.
	Workspaces = Root + "/workspaces"
	// NotInMirror is the exit code for a wrapper that the mirror does not hold: another node may have it.
	NotInMirror = 3
	// Busy is the exit code when other workspaces were being filled for minutes: nothing is wrong, try again.
	Busy = 4
)

//go:embed fill.sh
var script string

// Project is one wrapper to link, at base/<Slug> of the workspace.
type Project struct{ ID, Slug, Wrapper string }

var plain = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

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
