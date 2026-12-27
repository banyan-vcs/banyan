package subtree

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/meta"
)

// apiCall makes one JSON API call and answers the status with the decoded
// body.
func apiCall(t *testing.T, method, url string, body map[string]any) (int, map[string]any) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, url, reader)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	var out map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out), "status %d", resp.StatusCode)
	return resp.StatusCode, out
}

// A subtree has merge requests (docs/design/subtree-parity.md §4). A REAL
// git client pushes a branch of the directory's own; the API opens the
// request at the directory, an approval is recorded, and the merge lands.
// A clone of the directory shows the merge commit as it is, with two
// parents; a clone of the repository shows the change folded into the root's
// linear history. The root's requests are not the directory's.
func TestASubtreeHasMergeRequests(t *testing.T) {
	support.NeedGit(t)
	s, ms, _ := support.NewServerPlane(t)
	ctx := context.Background()
	const repo = "mr"
	seedBranches(t, s, repo)
	rootURL, libURL := s.RepoURL(repo), s.TreeURL(repo, "lib")
	mrs := s.URL + "/api/v1/repos/" + repo + "/merge-requests"

	lib := support.CloneRepo(t, s, libURL)
	support.Git(t, lib, "checkout", "-qb", "topic")
	support.Write(t, filepath.Join(lib, "a.txt"), "the topic's take\n")
	support.Git(t, lib, "commit", "-qam", "topic in lib")
	support.Git(t, lib, "push", "-q", "origin", "topic")
	topicHead := lsRemoteRef(t, libURL, "refs/heads/topic")
	// The root moves on outside the directory meanwhile.
	root := support.CloneRepo(t, s, rootURL)
	support.Write(t, filepath.Join(root, "app", "y.go"), "package app\n")
	support.Git(t, root, "add", "-A")
	support.Git(t, root, "commit", "-qam", "root moves on")
	support.Git(t, root, "push", "-q", "origin", "main")

	// Opened at the directory: the record carries it, and its source head is
	// the branch of the directory's own.
	status, mr := apiCall(t, http.MethodPost, mrs+"?sub=/lib", map[string]any{"source": "topic", "target": "main", "title": "lib: the topic"})
	require.Equal(t, http.StatusCreated, status, "%v", mr)
	assert.Equal(t, "/lib", mr["anchor"])
	assert.Equal(t, topicHead, mr["source_head"])
	iid := int64(mr["iid"].(float64))
	// A source that stands nowhere is missing, and at the root the
	// directory's own branch is.
	status, out := apiCall(t, http.MethodPost, mrs+"?sub=/lib", map[string]any{"source": "never", "target": "main", "title": "t"})
	require.Equal(t, http.StatusNotFound, status, "%v", out)
	status, out = apiCall(t, http.MethodPost, mrs, map[string]any{"source": "topic", "target": "main", "title": "t"})
	require.Equal(t, http.StatusNotFound, status, "%v", out)

	// Listed at the directory and in the whole, with its anchor; not among
	// the root's alone.
	status, list := apiCall(t, http.MethodGet, mrs+"?sub=/lib", nil)
	require.Equal(t, http.StatusOK, status, "%v", list)
	require.Len(t, list["merge_requests"], 1)
	assert.Equal(t, "/lib", list["merge_requests"].([]any)[0].(map[string]any)["anchor"])
	status, list = apiCall(t, http.MethodGet, mrs, nil)
	require.Len(t, list["merge_requests"], 1, "the whole repository's list has it")
	status, list = apiCall(t, http.MethodGet, mrs+"?sub=/", nil)
	assert.Empty(t, list["merge_requests"], "the root's list alone does not")
	status, list = apiCall(t, http.MethodGet, mrs+"?sub=/app", nil)
	assert.Empty(t, list["merge_requests"])
	// The detail reads both branches at the directory.
	status, view := apiCall(t, http.MethodGet, fmt.Sprintf("%s/%d", mrs, iid), nil)
	require.Equal(t, http.StatusOK, status, "%v", view)
	assert.Equal(t, "/lib", view["anchor"])
	assert.Equal(t, true, view["mergeable"])
	assert.Equal(t, topicHead, view["source_tip"])

	// An approval is recorded — by the store, the server runs with one actor
	// — and the merge lands through the API.
	require.NoError(t, ms.(meta.MergeRequestStore).AddApproval(ctx, repo, iid, "reviewer", time.Now().Unix()))
	status, merged := apiCall(t, http.MethodPost, fmt.Sprintf("%s/%d/merge", mrs, iid), map[string]any{"message": "Merge the topic into main, in lib"})
	require.Equal(t, http.StatusOK, status, "%v", merged)
	assert.Equal(t, "merged", merged["state"])
	assert.Equal(t, "/lib", merged["anchor"])
	assert.Equal(t, lsRemoteRef(t, libURL, "refs/heads/main"), merged["merge_commit"], "the record names the directory's advertised head")

	// A clone of the directory: the merge as it is — two parents, the
	// topic's file, the topic's commit in its history.
	g := support.CloneRepo(t, s, libURL)
	assert.Equal(t, "the topic's take\n", support.Git(t, g, "show", "origin/main:a.txt"))
	assert.Len(t, strings.Fields(support.Git(t, g, "log", "-1", "--format=%P", "origin/main")), 2, "the merge commit keeps both parents in the directory's history")
	assert.Contains(t, support.Git(t, g, "log", "--format=%s", "origin/main"), "topic in lib")
	assert.Contains(t, support.Git(t, g, "log", "--format=%s", "origin/main"), "Merge the topic into main, in lib")
	// A clone of the repository: the change is in lib/, the root's own
	// commit is there, and the history stays linear.
	r := support.CloneRepo(t, s, rootURL)
	assert.Equal(t, "the topic's take\n", support.Git(t, r, "show", "origin/main:lib/a.txt"))
	assert.Equal(t, "package app\n", support.Git(t, r, "show", "origin/main:app/y.go"))
	assert.Equal(t, "0", strings.TrimSpace(support.Git(t, r, "rev-list", "--merges", "--count", "origin/main")), "the root's view folds the merge into one parent")
	assert.Contains(t, support.Git(t, r, "log", "--format=%s", "origin/main"), "topic in lib")
}
