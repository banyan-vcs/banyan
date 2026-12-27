package subtree

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/model"
)

// refWrite posts one ref write to the JSON API and answers the status with
// the decoded body.
func refWrite(t *testing.T, s *support.Server, body map[string]any) (int, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	resp, err := http.Post(s.URL+"/api/v1/refs", "application/json", bytes.NewReader(raw))
	require.NoError(t, err)
	defer resp.Body.Close()
	var out map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out), "status %d", resp.StatusCode)
	return resp.StatusCode, out
}

// refListing reads the JSON listing with sub: ref name to head.
func refListing(t *testing.T, s *support.Server, repo, sub string) map[string]string {
	t.Helper()
	resp, err := http.Get(s.URL + "/api/v1/refs?repo=" + repo + "&sub=" + sub)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out struct {
		Refs []struct {
			Name string `json:"name"`
			Head string `json:"head"`
		} `json:"refs"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	heads := map[string]string{}
	for _, r := range out.Refs {
		heads[r.Name] = r.Head
	}
	return heads
}

// A directory's branches are on the ref API as they are on the git wire
// (docs/design/subtree-parity.md §5). The listing with sub answers every
// branch's view at the path — it answered HEAD and the default branch alone —
// and the write creates and deletes the ones the root does not have. What
// the API writes, git advertises.
func TestASubtreesBranchesAreWrittenOverTheRefAPI(t *testing.T) {
	support.NeedGit(t)
	s, ms, _ := support.NewServerPlane(t)
	ctx := context.Background()
	const repo = "api"
	seedBranches(t, s, repo)
	rootURL, libURL := s.RepoURL(repo), s.TreeURL(repo, "lib")
	root := support.CloneRepo(t, s, rootURL)
	support.Git(t, root, "checkout", "-qb", "feature", "origin/main")
	support.AppendLine(t, filepath.Join(root, "lib", "a.txt"), "from the root\n")
	support.Git(t, root, "commit", "-qam", "feature changes lib")
	support.Git(t, root, "push", "-q", "origin", "feature")

	// The listing is the advertisement.
	listed := refListing(t, s, repo, "/lib")
	for _, ref := range []string{"HEAD", "refs/heads/main", "refs/heads/feature"} {
		assert.Equal(t, lsRemoteRef(t, libURL, ref), listed[ref], "%s is listed as advertised", ref)
	}
	_, has := listed["refs/heads/topic"]
	assert.False(t, has, "nothing of that name stands")

	// A branch of the directory's own is created at the head the listing
	// showed; git advertises it, a clone carries it, and the root does not
	// have it.
	status, out := refWrite(t, s, map[string]any{"repo": repo, "sub": "/lib", "name": "refs/heads/topic", "old": "", "new": listed["refs/heads/main"]})
	require.Equal(t, http.StatusOK, status, "%v", out)
	assert.Equal(t, listed["refs/heads/main"], lsRemoteRef(t, libURL, "refs/heads/topic"))
	assert.Equal(t, listed["refs/heads/main"], refListing(t, s, repo, "/lib")["refs/heads/topic"])
	st, err := ms.Timeline(ctx, model.Timeline{Repo: repo, Anchor: "/lib", Name: "topic"})
	require.NoError(t, err)
	assert.Equal(t, lsRemoteRef(t, rootURL, "refs/heads/main"), string(st.Base), "forked from the default branch's root-local head")
	assert.NotContains(t, lsRemoteNames(t, rootURL), "refs/heads/topic")
	lib := support.CloneRepo(t, s, libURL)
	assert.Equal(t, "a-v1\n", support.Git(t, lib, "show", "origin/topic:a.txt"))

	// The same name again is a conflict that names the head standing there.
	status, out = refWrite(t, s, map[string]any{"repo": repo, "sub": "/lib", "name": "refs/heads/topic", "old": "", "new": listed["refs/heads/feature"]})
	require.Equal(t, http.StatusConflict, status, "%v", out)
	assert.Equal(t, "CONFLICT_REF_CAS", out["error"].(map[string]any)["code"])
	assert.Equal(t, listed["refs/heads/main"], out["error"].(map[string]any)["data"].(map[string]any)["head"])

	// A branch of the whole repository is not the directory's to write.
	status, out = refWrite(t, s, map[string]any{"repo": repo, "sub": "/lib", "name": "refs/heads/feature", "old": listed["refs/heads/feature"], "new": ""})
	require.Equal(t, http.StatusConflict, status, "%v", out)
	envelope := out["error"].(map[string]any)
	assert.Equal(t, "SHARED_BRANCH", envelope["code"])
	assert.Contains(t, envelope["message"], "whole repository")
	assert.Equal(t, map[string]any{"repo": repo, "sub": "/lib", "ref": "refs/heads/feature"}, envelope["data"])
	assert.Contains(t, lsRemoteNames(t, libURL), "refs/heads/feature")

	// A subtree has branches only.
	status, out = refWrite(t, s, map[string]any{"repo": repo, "sub": "/lib", "name": "refs/tags/v1", "old": "", "new": listed["refs/heads/main"]})
	require.Equal(t, http.StatusBadRequest, status, "%v", out)
	assert.Equal(t, "INVALID_ARG", out["error"].(map[string]any)["code"])

	// Deletion is by the advertised head: a stale one is refused and the
	// branch stands; the right one takes it from the API and from git alike.
	status, out = refWrite(t, s, map[string]any{"repo": repo, "sub": "/lib", "name": "refs/heads/topic", "old": listed["refs/heads/feature"], "new": ""})
	require.Equal(t, http.StatusConflict, status, "%v", out)
	assert.Equal(t, "CONFLICT_REF_CAS", out["error"].(map[string]any)["code"])
	assert.Contains(t, lsRemoteNames(t, libURL), "refs/heads/topic")
	status, out = refWrite(t, s, map[string]any{"repo": repo, "sub": "/lib", "name": "refs/heads/topic", "old": listed["refs/heads/main"], "new": ""})
	require.Equal(t, http.StatusOK, status, "%v", out)
	assert.NotContains(t, lsRemoteNames(t, libURL), "refs/heads/topic")
	_, has = refListing(t, s, repo, "/lib")["refs/heads/topic"]
	assert.False(t, has, "gone from the listing")
	_, err = ms.Timeline(ctx, model.Timeline{Repo: repo, Anchor: "/lib", Name: "topic"})
	assert.Error(t, err, "the timeline is gone")
}
