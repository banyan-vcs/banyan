package subtree

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/model"
)

// A directory deletes the branches that are its own and refuses the
// repository's, and a root branch's deletion takes every directory's
// timeline of that name with it (docs/design/subtree-parity.md §2).
// Deletion in a subtree used to be refused outright, and a root deletion
// left the directory's timeline behind — from then on a branch of the
// directory's own, which the root had just deleted.
func TestASubtreeDeletesOnlyItsOwnBranches(t *testing.T) {
	support.NeedGit(t)
	s, ms, _ := support.NewServerPlane(t)
	ctx := context.Background()
	const repo = "deletes"
	seedBranches(t, s, repo)
	rootURL, libURL := s.RepoURL(repo), s.TreeURL(repo, "lib")
	root := support.CloneRepo(t, s, rootURL)
	lib := support.CloneRepo(t, s, libURL)
	hasTimeline := func(anchor model.AnchorPath, name string) bool {
		_, err := ms.Timeline(ctx, model.Timeline{Repo: repo, Anchor: anchor, Name: name})
		return err == nil
	}

	// A branch of the directory's own goes when the directory deletes it,
	// and the name is free for a branch born again — a chain with nothing
	// of the old one in it.
	support.Git(t, lib, "checkout", "-qb", "topic")
	support.AppendLine(t, filepath.Join(lib, "a.txt"), "born here\n")
	support.Git(t, lib, "commit", "-qam", "born in lib")
	support.Git(t, lib, "push", "-q", "origin", "topic")
	support.Git(t, lib, "push", "-q", "origin", "--delete", "topic")
	assert.NotContains(t, lsRemoteNames(t, libURL), "refs/heads/topic")
	assert.False(t, hasTimeline("/lib", "topic"), "the timeline is gone")
	again := support.CloneRepo(t, s, libURL)
	support.Git(t, again, "checkout", "-qb", "topic", "origin/main")
	support.Write(t, filepath.Join(again, "a.txt"), "a second take\n")
	support.Git(t, again, "commit", "-qam", "born again")
	support.Git(t, again, "push", "-q", "origin", "topic")
	fresh := support.CloneRepo(t, s, libURL)
	assert.Equal(t, "a second take\n", support.Git(t, fresh, "show", "origin/topic:a.txt"))
	assert.NotContains(t, support.Git(t, fresh, "log", "--oneline", "origin/topic"), "born in lib", "the deleted history stays deleted")

	// A branch of the whole repository is not the directory's to delete.
	support.Git(t, root, "checkout", "-qb", "feature", "origin/main")
	support.AppendLine(t, filepath.Join(root, "lib", "a.txt"), "from the root\n")
	support.Git(t, root, "commit", "-qam", "feature changes lib")
	support.Git(t, root, "push", "-q", "origin", "feature")
	out, err := support.GitTry(lib, "push", "-q", "origin", "--delete", "feature")
	require.Error(t, err, "the directory must not delete a branch of the whole repository:\n%s", out)
	assert.Contains(t, out, "shared branch")
	assert.Contains(t, lsRemoteNames(t, libURL), "refs/heads/feature")

	// The directory works on a branch of the repository, then the root
	// deletes it: the directory's timeline goes with it, on either face, and
	// a branch born again under the name is the root's view alone.
	doors := []struct {
		name   string
		branch string
		del    func(t *testing.T, branch string)
	}{
		{"git face", "feature", func(t *testing.T, branch string) {
			support.Git(t, root, "push", "-q", "origin", "--delete", branch)
		}},
		{"JSON face", "second", func(t *testing.T, branch string) {
			body := fmt.Sprintf(`{"repo":%q,"name":"refs/heads/%s","old":%q,"new":""}`, repo, branch, lsRemoteRef(t, rootURL, "refs/heads/"+branch))
			resp, err := http.Post(s.URL+"/api/v1/refs", "application/json", strings.NewReader(body))
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode, "the JSON delete: %s", body)
		}},
	}
	for _, door := range doors {
		t.Run(door.name, func(t *testing.T) {
			if door.branch != "feature" {
				support.Git(t, root, "checkout", "-qb", door.branch, "origin/main")
				support.AppendLine(t, filepath.Join(root, "lib", "a.txt"), "from the root on "+door.branch+"\n")
				support.Git(t, root, "commit", "-qam", door.branch+" changes lib")
				support.Git(t, root, "push", "-q", "origin", door.branch)
			}
			support.Git(t, lib, "fetch", "-q", "origin")
			support.Git(t, lib, "checkout", "-q", "-b", door.branch, "origin/"+door.branch)
			support.AppendLine(t, filepath.Join(lib, "a.txt"), "in the directory\n")
			support.Git(t, lib, "commit", "-qam", "in the directory on "+door.branch)
			support.Git(t, lib, "push", "-q", "origin", door.branch)
			local := lsRemoteRef(t, libURL, "refs/heads/"+door.branch)
			require.True(t, hasTimeline("/lib", door.branch), "precondition: the branch has a timeline of the directory's")
			require.NotEqual(t, lsRemoteRef(t, libURL, "refs/heads/main"), local)

			door.del(t, door.branch)
			assert.NotContains(t, lsRemoteNames(t, libURL), "refs/heads/"+door.branch, "gone from the directory with the root")
			assert.False(t, hasTimeline("/lib", door.branch), "the directory's timeline went with it")

			support.Git(t, root, "fetch", "-q", "origin")
			support.Git(t, root, "push", "-q", "origin", "origin/main:refs/heads/"+door.branch)
			assert.Equal(t, lsRemoteRef(t, libURL, "refs/heads/main"), lsRemoteRef(t, libURL, "refs/heads/"+door.branch),
				"born again at the root: the directory's view is main's, nothing of the deleted timeline")
		})
	}
}
