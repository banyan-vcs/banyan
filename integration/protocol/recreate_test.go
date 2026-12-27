// T248: a deleted branch takes its woven family with it
// (docs/design/subtree-parity.md §3). Deletion used to drop the timeline
// row and leave the /.woven anchors; a branch born again under the same
// name was advertised by the git face at the chain that was deleted, while
// the JSON face answered the new head — one repository, two answers.
package protocol

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/view"
)

func TestADeletedBranchLeavesItsWovenFamily(t *testing.T) {
	support.NeedGit(t)
	s, ms, _ := support.NewServerPlane(t)
	ctx := context.Background()

	doors := []struct {
		name string
		del  func(t *testing.T, repo, root string)
	}{
		{"git face", func(t *testing.T, _, root string) {
			support.Git(t, root, "push", "-q", "origin", "--delete", "b1")
		}},
		{"JSON face", func(t *testing.T, repo, _ string) {
			body := fmt.Sprintf(`{"repo":%q,"name":"refs/heads/b1","old":%q,"new":""}`, repo, apiTip(t, s, repo, "b1"))
			resp, err := http.Post(s.URL+"/api/v1/refs", "application/json", strings.NewReader(body))
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode, "the JSON delete: %s", body)
		}},
	}
	for _, door := range doors {
		t.Run(door.name, func(t *testing.T) {
			repo := "recreate-" + strings.ReplaceAll(door.name, " ", "-")
			support.SeedRepo(t, s, repo)
			root := support.CloneRepo(t, s, s.RepoURL(repo))
			lib := support.CloneRepo(t, s, s.TreeURL(repo, "lib"))

			// b1 forks from main with a commit of its own, then the directory
			// moves: b1's view appends the directory's commit, and reading it
			// (the advertisement) persists b1's woven family.
			support.Git(t, root, "checkout", "-q", "-b", "b1", "origin/main")
			support.Write(t, filepath.Join(root, "b1.txt"), "on b1\n")
			support.Git(t, root, "add", "-A")
			support.Git(t, root, "commit", "-qm", "on b1")
			support.Git(t, root, "push", "-q", "origin", "b1")
			support.AppendLine(t, filepath.Join(lib, "a.txt"), "lib moves\n")
			support.Git(t, lib, "commit", "-qam", "lib moves")
			support.Git(t, lib, "push", "-q", "origin", "main")
			gitTip := func(ref string) string {
				return strings.Fields(support.Git(t, root, "ls-remote", "origin", ref))[0]
			}
			gitTip("refs/heads/b1")
			family := func() int {
				all, err := ms.ListAllTimelines(ctx, repo)
				require.NoError(t, err)
				n := 0
				for _, tl := range all {
					st, err := ms.Timeline(ctx, tl)
					if err == nil && tl.Name == "b1" && view.IsWovenFamily(tl.Anchor) && !st.Head.IsZero() {
						n++
					}
				}
				return n
			}
			require.NotZero(t, family(), "precondition: b1 has a woven family once its view is read")

			door.del(t, repo, root)
			assert.Zero(t, family(), "the family went with the branch")

			// Born again at main: the same name, a chain that has nothing to
			// do with the deleted one.
			support.Git(t, root, "fetch", "-q", "origin")
			support.Git(t, root, "push", "-q", "origin", "origin/main:refs/heads/b1")
			mainTip := gitTip("refs/heads/main")
			assert.Equal(t, mainTip, gitTip("refs/heads/b1"), "the git face advertises b1 at main's head")
			assert.Equal(t, apiTip(t, s, repo, "b1"), gitTip("refs/heads/b1"), "the JSON face answers the same")
			log := support.Git(t, root, "log", "--oneline", "origin/b1")
			assert.NotContains(t, log, "on b1", "the deleted history stays deleted")
		})
	}
}

// apiTip is the head the JSON ref listing advertises for a branch.
func apiTip(t *testing.T, s *support.Server, repo, branch string) string {
	t.Helper()
	resp, err := http.Get(s.URL + "/api/v1/refs?repo=" + repo)
	require.NoError(t, err)
	defer resp.Body.Close()
	var listed struct {
		Refs []struct {
			Name string `json:"name"`
			Head string `json:"head"`
		} `json:"refs"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&listed))
	for _, r := range listed.Refs {
		if r.Name == "refs/heads/"+branch {
			return r.Head
		}
	}
	return ""
}
