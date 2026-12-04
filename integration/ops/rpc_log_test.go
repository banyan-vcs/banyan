// Goal: RPC surface — /api/v1/log path filtering with X-view normalization
// and the hash-consistent view (T11).
package ops

import (
	"github.com/banyan-vcs/banyan/integration/support"

	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- T11 /api/v1/log path filter (X-view normalization + hash-consistent view) ---
func TestFilteredLogRPC(t *testing.T) {
	support.NeedGit(t)
	s := support.NewServer(t)
	support.SeedRepo(t, s, "t11")

	// Root commit touches README only (not lib).
	root := support.CloneRepo(t, s, s.RepoURL("t11"))
	support.Write(t, filepath.Join(root, "README.md"), "readme-v2\n")
	support.Git(t, root, "commit", "-qam", "t11: readme only")
	support.Git(t, root, "push", "-q", "origin", "main")

	// Subtree commit touches lib/nested/SHARED.txt.
	sub := support.CloneRepo(t, s, s.TreeURL("t11", "lib/nested"))
	support.AppendLine(t, filepath.Join(sub, "SHARED.txt"), "x\n")
	support.Git(t, sub, "commit", "-qam", "t11: sub touches shared")
	support.Git(t, sub, "push", "-q", "origin", "main")

	q := url.Values{"repo": {"t11"}, "path": {"/lib/nested"}, "limit": {"50"}}
	resp, err := http.Get(s.URL + "/api/v1/log?" + q.Encode())
	require.NoError(t, err)
	defer resp.Body.Close()
	var body struct {
		Entries []struct {
			OID     string `json:"oid"`
			Subject string `json:"subject"`
		} `json:"entries"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	var sawSeed, sawSub, sawReadmeOnly bool
	for _, e := range body.Entries {
		switch {
		case strings.HasPrefix(e.Subject, "seed: initial"):
			sawSeed = true
		case strings.HasPrefix(e.Subject, "t11: sub touches shared"):
			sawSub = true
		case strings.HasPrefix(e.Subject, "t11: readme only"):
			sawReadmeOnly = true // must not appear: this commit never touched the path
		}
	}
	assert.True(t, sawSeed, "过滤 log 缺 seed 提交 (entries=%d)", len(body.Entries))
	assert.True(t, sawSub, "过滤 log 缺子树提交 (entries=%d)", len(body.Entries))
	assert.False(t, sawReadmeOnly, "过滤 log 不应包含未触碰该路径的提交（t11: readme only）")
}

// --- T138 /api/v1/log with a file path (docs/operations/testing.md) ---
// The filter's contract is "only the commits that touched this path", for
// a file as much as for a directory. A file path used to go down the
// directory branch: every commit holding the file read as absent and every
// commit before it as changed — the inverse of the answer.
func TestFilteredLogFollowsAFile(t *testing.T) {
	support.NeedGit(t)
	s := support.NewServer(t)
	support.SeedRepo(t, s, "t138")

	g := support.CloneRepo(t, s, s.RepoURL("t138"))
	commit := func(subject string, files map[string]string) {
		for name, content := range files {
			support.Write(t, filepath.Join(g, name), content)
		}
		support.Git(t, g, "add", "-A")
		support.Git(t, g, "commit", "-qm", subject)
	}
	commit("t138: readme only", map[string]string{"README.md": "readme 2\n"})
	commit("t138: lib only", map[string]string{"lib/a.txt": "a 2\n"})
	commit("t138: readme again", map[string]string{"README.md": "readme 3\n"})
	support.Git(t, g, "push", "-q", "origin", "main")

	subjects := func(path, from string) []string {
		q := url.Values{"repo": {"t138"}, "path": {path}, "limit": {"50"}}
		if from != "" {
			q.Set("from", from)
		}
		resp, err := http.Get(s.URL + "/api/v1/log?" + q.Encode())
		require.NoError(t, err)
		defer resp.Body.Close()
		var body struct {
			Entries []struct {
				Subject string `json:"subject"`
			} `json:"entries"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
		out := []string{}
		for _, e := range body.Entries {
			out = append(out, e.Subject)
		}
		return out
	}
	prefix := func(lines []string, n int) []string { return lines[:n] }

	// A file at the root: the commits that wrote it, newest first, and the
	// seed that created it. The lib-only commit is not among them.
	readme := subjects("/README.md", "")
	require.GreaterOrEqual(t, len(readme), 3)
	assert.Equal(t, []string{"t138: readme again", "t138: readme only"}, prefix(readme, 2))
	assert.NotContains(t, readme, "t138: lib only")

	// A file below a directory.
	a := subjects("/lib/a.txt", "")
	require.GreaterOrEqual(t, len(a), 2)
	assert.Equal(t, "t138: lib only", a[0])
	assert.NotContains(t, a, "t138: readme again")
	assert.NotContains(t, a, "t138: readme only")

	// The directory itself keeps its own semantics (T11).
	lib := subjects("/lib", "")
	assert.Equal(t, []string{"t138: lib only"}, prefix(lib, 1))
	assert.NotContains(t, lib, "t138: readme only")

	// A path that is not there answers an empty page, not everything.
	assert.Empty(t, subjects("/no/such/file.txt", ""))

	// A walk that starts at a subtree view's head holds no whole-repository
	// tree: every tree in it is rooted at the directory. Telling a file
	// from a directory off the walk alone sent /lib down the file branch
	// and answered nothing; the branch's tip settles it instead.
	sub := support.CloneRepo(t, s, s.TreeURL("t138", "lib"))
	support.Write(t, filepath.Join(sub, "b.txt"), "b\n")
	support.Git(t, sub, "add", "-A")
	support.Git(t, sub, "commit", "-qm", "t138: sub adds b")
	support.Git(t, sub, "push", "-q", "origin", "main")
	resp, err := http.Post(s.URL+"/api/v1/fetch-trees", "application/json",
		strings.NewReader(`{"repo":"t138","sub":"/lib","rev":"main"}`))
	require.NoError(t, err)
	defer resp.Body.Close()
	var view struct {
		Head string `json:"head"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&view))
	require.NotEmpty(t, view.Head)

	// The directory: the view's own commits, and none of the root's that
	// never touched it.
	fromView := subjects("/lib", view.Head)
	assert.Contains(t, fromView, "t138: sub adds b")
	assert.Contains(t, fromView, "t138: lib only")
	assert.NotContains(t, fromView, "t138: readme only")
	assert.NotContains(t, fromView, "t138: readme again")
	// A file under the directory: only the commit that wrote it.
	assert.Equal(t, []string{"t138: sub adds b"}, subjects("/lib/b.txt", view.Head))
	// A file the view never held.
	assert.Empty(t, subjects("/README.md", view.Head))
}
