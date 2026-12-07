// branchrule_test.go — T164 (docs/design/branch-protection.md §4, §5): the
// unified judgement at its enforcement points, over real git and the JSON
// API. The stack carries no deployment-level branch list, so the branch
// rules are the only protection and each rank shows on its own: the
// repository owner, a developer, and a service administrator.
package authz

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/rpc"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// newRuleServer is newAuthServer without the protected-branch list.
func newRuleServer(t *testing.T) (*support.Server, *meta.MemoryMetaStore) {
	t.Helper()
	ms := meta.NewMemoryMetaStore()
	policy := &auth.StaticPolicy{
		Users:     map[string]string{"alice": "a", "bob": "b", "admin": "x"},
		Admins:    []string{"admin"},
		RepoState: ms,
	}
	local := storage.NewLocalShardStore(support.TempDirQuiet(t))
	objects := storage.NewObjectService(ms, local, []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	mux := http.NewServeMux()
	gw := gitwire.NewServer(ms, objects, model.SHA1)
	gw.AdvertiseProjections = true // the projection refs are one of the doors under test
	gw.Auth = policy
	gw.Register(mux)
	api := rpc.NewServer(ms, objects, model.SHA1)
	api.Auth = policy
	api.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &support.Server{Server: srv}, ms
}

// treeCred is the subtree face's clone URL with the user's credentials in it.
func treeCred(s *support.Server, user, pass, repo, sub string) string {
	return strings.Replace(s.TreeURL(repo, sub), "http://", "http://"+user+":"+pass+"@", 1)
}

func TestBranchRuleRootTimelines(t *testing.T) {
	support.NeedGit(t)
	s, _ := newRuleServer(t)
	const repo = "ranks"
	url := func(user, pass string) string { return credURL(s, user, pass, "/r/ranks.git") }
	owner, dev, admin := url("alice", "a"), url("bob", "b"), url("admin", "x")
	api := func(user, pass, method, path string, body any) (int, map[string]any) {
		t.Helper()
		return mergeRequestAPI(t, s, user, pass, method, path, body)
	}
	protect := func(user, pass, branch string, approvals int) (int, map[string]any) {
		t.Helper()
		return api(user, pass, http.MethodPut, "/api/v1/repos/ranks/branch-rules/"+branch,
			map[string]any{"level": "protected", "approvals": approvals})
	}
	// advance clones the branch as it stands and pushes one commit onto it,
	// so every writer starts from the tip the last one left.
	advance := func(cloneURL, branch, text string) (string, error) {
		t.Helper()
		dir := support.CloneRepo(t, s, cloneURL)
		support.Git(t, dir, "checkout", "-q", branch)
		support.Write(t, filepath.Join(dir, "note.txt"), text+"\n")
		support.Git(t, dir, "add", "-A")
		support.Git(t, dir, "commit", "-qm", text)
		return support.GitTry(dir, "push", "-q", "origin", branch)
	}

	// Alice's first push opens the repository: she is its owner on the
	// record. The branches hang off the one seed commit.
	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "note.txt"), "seed\n")
	support.Write(t, filepath.Join(src, "lib", "a.txt"), "a\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", owner, "main")
	for _, b := range []string{"topic", "open", "loose"} {
		support.Git(t, src, "branch", b)
		support.Git(t, src, "push", "-q", owner, b)
	}

	// Rules are the owner's to set, and the administrator's — nobody else's.
	code, res := protect("alice", "a", "main", 1)
	require.Equal(t, 200, code, "%v", res)
	code, res = protect("alice", "a", "open", 1)
	require.Equal(t, 200, code, "%v", res)
	code, res = protect("bob", "b", "loose", 1)
	require.Equal(t, 403, code, "a developer who is not the owner writes no rule")
	require.Contains(t, errmsg(res), "branch rules")
	code, res = protect("admin", "x", "loose", 1)
	require.Equal(t, 200, code, "%v", res)

	// The default rule on main — the owner pushes, nobody deletes, one
	// approval to merge — against each rank over git.
	out, err := advance(owner, "main", "the owner pushes")
	require.NoError(t, err, "%s", out)
	out, err = advance(dev, "main", "the developer pushes")
	require.Error(t, err, "the developer's push must bounce: %s", out)
	require.Contains(t, out, "protected branch: open a merge request")
	out, err = advance(admin, "main", "the administrator pushes")
	require.NoError(t, err, "the administrator stands above the rule: %s", out)

	// The JSON ref CAS and the commit API ask the same question.
	head := strings.Fields(support.Git(t, "", "ls-remote", owner, "refs/heads/main"))[0]
	code, res = api("bob", "b", http.MethodPost, "/api/v1/refs",
		map[string]any{"repo": repo, "name": "refs/heads/main", "old": head, "new": head})
	require.Equal(t, 403, code, "%v", res)
	require.Contains(t, errmsg(res), "protected branch: open a merge request")
	code, res = api("bob", "b", http.MethodPost, "/api/v1/commit",
		map[string]any{"repo": repo, "branch": "main", "base": head, "message": "api", "changes": []map[string]any{}})
	require.Equal(t, 403, code, "%v", res)
	require.Contains(t, errmsg(res), "protected branch: open a merge request")
	code, res = api("alice", "a", http.MethodPost, "/api/v1/refs",
		map[string]any{"repo": repo, "name": "refs/heads/main", "old": head, "new": head})
	require.Equal(t, 200, code, "the owner clears the ref CAS: %v", res)
	code, res = api("alice", "a", http.MethodPost, "/api/v1/commit",
		map[string]any{"repo": repo, "branch": "main", "base": head, "message": "api", "changes": []map[string]any{}})
	require.Equal(t, 200, code, "the owner clears the commit API: %v", res)

	// Deletion is its own row: under the default rule nobody deletes, the
	// owner included; the administrator goes through.
	for _, who := range []string{dev, owner} {
		out, err = support.GitTry(src, "push", "-q", who, ":open")
		require.Error(t, err, "%s must not delete a protected branch: %s", who, out)
		require.Contains(t, out, "protected branch: deletion is blocked")
	}
	support.Git(t, src, "push", "-q", admin, ":open")

	// A merge request is the way in under any rule: the rank is any
	// developer's, and the rule's approvals are the bar.
	code, mergeRequest := api("alice", "a", http.MethodPost, "/api/v1/repos/ranks/merge-requests",
		map[string]string{"source": "topic", "target": "main", "title": "topic into main"})
	require.Equal(t, 201, code, "%v", mergeRequest)
	code, res = api("bob", "b", http.MethodPost, "/api/v1/repos/ranks/merge-requests/1/merge", nil)
	require.Equal(t, 409, code, "%v", res)
	require.Contains(t, errmsg(res), "1 approval(s) required, 0 recorded")
	code, res = api("bob", "b", http.MethodPost, "/api/v1/repos/ranks/merge-requests/1/approve", nil)
	require.Equal(t, 200, code, "%v", res)
	code, merged := api("bob", "b", http.MethodPost, "/api/v1/repos/ranks/merge-requests/1/merge", nil)
	require.Equal(t, 200, code, "%v", merged)
	require.Equal(t, "merged", merged["state"])

	// The level that once carried no bar carries its own: two approvals on
	// a rule the owner pushes through directly.
	code, res = protect("alice", "a", "topic", 2)
	require.Equal(t, 200, code, "%v", res)
	out, err = advance(owner, "loose", "loose moves")
	require.NoError(t, err, "%s", out)
	code, mergeRequest = api("bob", "b", http.MethodPost, "/api/v1/repos/ranks/merge-requests",
		map[string]string{"source": "loose", "target": "topic", "title": "loose into topic"})
	require.Equal(t, 201, code, "%v", mergeRequest)
	code, res = api("alice", "a", http.MethodPost, "/api/v1/repos/ranks/merge-requests/2/merge", nil)
	require.Equal(t, 409, code, "%v", res)
	require.Contains(t, errmsg(res), "2 approval(s) required, 0 recorded")
	code, res = api("admin", "x", http.MethodPost, "/api/v1/repos/ranks/merge-requests/2/approve", nil)
	require.Equal(t, 200, code, "%v", res)
	code, res = api("bob", "b", http.MethodPost, "/api/v1/repos/ranks/merge-requests/2/merge", nil)
	require.Equal(t, 409, code, "one of two is not two: %v", res)
	code, res = api("alice", "a", http.MethodPost, "/api/v1/repos/ranks/merge-requests/2/approve", nil)
	require.Equal(t, 200, code, "%v", res)
	code, merged = api("bob", "b", http.MethodPost, "/api/v1/repos/ranks/merge-requests/2/merge", nil)
	require.Equal(t, 200, code, "%v", merged)
	require.Equal(t, "merged", merged["state"])

	// The default branch is not deleted over git by anyone, whatever its
	// rule says; on the API the deletion is an explicit call that needs the
	// force, and the rule on top of it asks the administrator.
	head = strings.Fields(support.Git(t, "", "ls-remote", owner, "refs/heads/main"))[0]
	for _, who := range []string{dev, owner, admin} {
		out, err = support.GitTry(src, "push", "-q", who, ":main")
		require.Error(t, err, "%s must not delete the default branch over git: %s", who, out)
		require.Contains(t, out, "the default branch is not deleted over git: use banyan branch delete --force")
	}
	erase := func(user, pass string, force bool) (int, map[string]any) {
		t.Helper()
		body := map[string]any{"repo": repo, "name": "refs/heads/main", "old": head, "new": ""}
		if force {
			body["force"] = true
		}
		return api(user, pass, http.MethodPost, "/api/v1/refs", body)
	}
	code, res = erase("alice", "a", false)
	require.Equal(t, 403, code, "the rule refuses the owner's deletion: %v", res)
	require.Contains(t, errmsg(res), "protected branch: deletion is blocked")
	code, res = erase("admin", "x", false)
	require.Equal(t, http.StatusBadRequest, code, "the administrator is above the rule, not above the force: %v", res)
	// The rule answers first — it asks the force of an administrator for
	// any rewrite or deletion on the branch (T165); the default branch's own
	// guard asks the same thing under the same code.
	require.Equal(t, "FORCE_REQUIRED", res["error"].(map[string]any)["code"], "%v", res)

	// With the rule gone the branch is anybody's again — over git the
	// default branch still keeps its guard.
	code, res = api("alice", "a", http.MethodDelete, "/api/v1/repos/ranks/branch-rules/main", nil)
	require.Equal(t, 200, code, "%v", res)
	out, err = advance(dev, "main", "the developer pushes again")
	require.NoError(t, err, "no rule, no refusal: %s", out)
	out, err = support.GitTry(src, "push", "-q", dev, ":main")
	require.Error(t, err, "%s", out)
	require.Contains(t, out, "the default branch is not deleted over git")
}

// TestBranchRuleDirectoryTimelines: a directory's timeline is its own. The
// root's rule does not reach it — the composition along the anchor chain
// is a later slice — and a rule on the directory judges every write to it:
// the subtree clone's push, the projection ref, the commit API and the sync
// API.
func TestBranchRuleDirectoryTimelines(t *testing.T) {
	support.NeedGit(t)
	s, ms := newRuleServer(t)
	const repo = "dirs"
	url := func(user, pass string) string { return credURL(s, user, pass, "/r/dirs.git") }
	tree := func(user, pass string) string { return treeCred(s, user, pass, repo, "lib") }
	api := func(user, pass, method, path string, body any) (int, map[string]any) {
		t.Helper()
		return mergeRequestAPI(t, s, user, pass, method, path, body)
	}

	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "dirs\n")
	support.Write(t, filepath.Join(src, "lib", "a.txt"), "a\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", url("alice", "a"), "main")

	// The root's main closes to direct pushes...
	code, res := api("admin", "x", http.MethodPut, "/api/v1/repos/dirs/branch-rules/main",
		map[string]any{"level": "merge-request-only", "approvals": 1})
	require.Equal(t, 200, code, "%v", res)
	support.Write(t, filepath.Join(src, "README.md"), "bob on the root\n")
	support.Git(t, src, "commit", "-qam", "bob on the root")
	out, err := support.GitTry(src, "push", "-q", url("bob", "b"), "main")
	require.Error(t, err, "the root's rule fences the root: %s", out)
	require.Contains(t, out, "protected branch: open a merge request")

	// ...and leaves the directory's main alone.
	pushTree := func(user, pass, text string) (string, error) {
		t.Helper()
		dir := support.CloneRepo(t, s, tree(user, pass))
		support.Write(t, filepath.Join(dir, "a.txt"), text+"\n")
		support.Git(t, dir, "add", "-A")
		support.Git(t, dir, "commit", "-qam", text)
		return support.GitTry(dir, "push", "-q", "origin", "main")
	}
	out, err = pushTree("bob", "b", "bob in the directory")
	require.NoError(t, err, "the root's rule does not reach the directory's timeline: %s", out)

	// A rule on the directory's own timeline. The two-level API writes root
	// rules only; the store takes the anchor.
	require.NoError(t, ms.PutBranchRule(t.Context(), meta.BranchRule{
		Repo: repo, Anchor: model.AnchorPath("/lib"), Branch: "main", Level: meta.RuleProtected, Approvals: 1}))
	out, err = pushTree("bob", "b", "bob again")
	require.Error(t, err, "the directory's rule fences its timeline: %s", out)
	require.Contains(t, out, "protected branch: open a merge request")
	out, err = pushTree("alice", "a", "alice in the directory")
	require.NoError(t, err, "the owner: %s", out)
	out, err = pushTree("admin", "x", "admin in the directory")
	require.NoError(t, err, "the administrator: %s", out)

	// The projection ref is the same write by another door.
	root := support.CloneRepo(t, s, url("bob", "b"))
	support.Git(t, root, "fetch", "-q", "origin", "refs/banyan/tree/lib:refs/heads/lib")
	support.Git(t, root, "checkout", "-q", "lib")
	support.Write(t, filepath.Join(root, "a.txt"), "bob via the projection\n")
	support.Git(t, root, "commit", "-qam", "bob via the projection")
	out, err = support.GitTry(root, "push", "-q", "origin", "HEAD:refs/banyan/tree/lib")
	require.Error(t, err, "the projection ref is fenced too: %s", out)
	require.Contains(t, out, "protected branch: open a merge request")

	// So are the commit API and the sync API, which land on the same timeline.
	code, res = api("bob", "b", http.MethodPost, "/api/v1/commit",
		map[string]any{"repo": repo, "sub": "/lib", "branch": "main", "message": "api", "changes": []map[string]any{}})
	require.Equal(t, 403, code, "%v", res)
	require.Contains(t, errmsg(res), "protected branch: open a merge request")
	code, res = api("bob", "b", http.MethodPost, "/api/v1/sync",
		map[string]any{"repo": repo, "sub": "/lib", "branch": "main"})
	require.Equal(t, 403, code, "%v", res)
	require.Contains(t, errmsg(res), "protected branch: open a merge request")
	head := strings.Fields(support.Git(t, "", "ls-remote", tree("alice", "a"), "refs/heads/main"))[0]
	code, res = api("alice", "a", http.MethodPost, "/api/v1/commit",
		map[string]any{"repo": repo, "sub": "/lib", "branch": "main", "base": head, "message": "api", "changes": []map[string]any{}})
	require.Equal(t, 200, code, "the owner commits through the API: %v", res)
	code, res = api("alice", "a", http.MethodPost, "/api/v1/sync",
		map[string]any{"repo": repo, "sub": "/lib", "branch": "main"})
	require.Equal(t, 200, code, "the owner syncs: %v", res)
}
