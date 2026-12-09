// branchrule_test.go — T164 (docs/design/branch-protection.md §4, §5): the
// unified judgement at its enforcement points, over real git and the JSON
// API. The stack carries no deployment-level branch list, so the branch
// rules are the only protection and each rank shows on its own: the
// repository owner, a developer, and a service administrator.
//
// T166 (§3) adds the chain: a directory's timeline is judged by its own rule
// composed with every ancestor anchor's, each field at its strictest.
package authz

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// newRuleServer is newAuthServer's stack without the subtree access list
// and with the projection refs advertised: the rule tests push a
// directory's /lib and read refs/banyan/tree/<dir>.
func newRuleServer(t *testing.T) (*support.Server, *meta.MemoryMetaStore) {
	t.Helper()
	return newRuleServerMode(t, false)
}

// newRuleServerMode is newRuleServer with the directory workflow's mode
// chosen: converging pushes queue on the per-timeline train instead of
// running the adopt path inline.
func newRuleServerMode(t *testing.T, converge bool) (*support.Server, *meta.MemoryMetaStore) {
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
	gw.Convergence = converge
	gw.Auth = policy
	gw.Register(mux)
	api := support.NewAPI(ms, objects)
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

// TestBranchRuleDirectoryTimelines — T166 (docs/design/branch-protection.md
// §3, §5): a directory's timeline is judged by its chain — the rule on its
// own anchor composed with every ancestor's, each field at its strictest —
// and every write to it asks the chain: the subtree clone's push, the
// projection ref, the commit API and the sync API. The two-level API writes
// root rules only; the store takes the anchor.
func TestBranchRuleDirectoryTimelines(t *testing.T) {
	support.NeedGit(t)
	s, ms := newRuleServer(t)
	const repo = "dirs"
	const lib = model.AnchorPath("/lib")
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

	// A door is one way to write a timeline as a user: "" when the write
	// went through, the refusal as the client read it when it did not.
	type door func(user, pass string) string
	answer := func(out string, err error) string {
		if err != nil {
			return out
		}
		return ""
	}
	// Each door's write is a change of its own: a write that lands leaves
	// the next one, by the same user through the same door, something to
	// commit.
	turn := 0
	pushTree := func(user, pass string) string {
		t.Helper()
		turn++
		dir := support.CloneRepo(t, s, tree(user, pass))
		support.Write(t, filepath.Join(dir, "a.txt"), fmt.Sprintf("by %s, %d\n", user, turn))
		support.Git(t, dir, "add", "-A")
		support.Git(t, dir, "commit", "-qam", fmt.Sprintf("by %s, %d", user, turn))
		return answer(support.GitTry(dir, "push", "-q", "origin", "main"))
	}
	pushProjection := func(user, pass string) string {
		t.Helper()
		turn++
		dir := support.CloneRepo(t, s, url(user, pass))
		support.Git(t, dir, "fetch", "-q", "origin", "refs/banyan/tree/lib:refs/heads/lib")
		support.Git(t, dir, "checkout", "-q", "lib")
		support.Write(t, filepath.Join(dir, "a.txt"), fmt.Sprintf("by %s, %d, by the projection\n", user, turn))
		support.Git(t, dir, "commit", "-qam", fmt.Sprintf("by %s, %d", user, turn))
		return answer(support.GitTry(dir, "push", "-q", "origin", "HEAD:refs/banyan/tree/lib"))
	}
	// apiAnswer reads an API door's answer: "" when the write went through,
	// the server's message when it did not.
	apiAnswer := func(code int, res map[string]any) string {
		if code == http.StatusOK {
			return ""
		}
		return errmsg(res)
	}
	commitAPI := func(user, pass string) string {
		t.Helper()
		turn++
		head := strings.Fields(support.Git(t, "", "ls-remote", tree(user, pass), "refs/heads/main"))[0]
		code, res := api(user, pass, http.MethodPost, "/api/v1/commit",
			map[string]any{"repo": repo, "sub": "/lib", "branch": "main", "base": head,
				"message": fmt.Sprintf("by %s, %d, by the API", user, turn), "changes": []map[string]any{}})
		return apiAnswer(code, res)
	}
	syncAPI := func(user, pass string) string {
		t.Helper()
		// The rule answers before the sync reads a commit, so a refusal is
		// the rule's sentence; what an admitted sync then makes of the
		// content — up to date, rebased, a conflict of its own — is not this
		// test's question, and reads as "".
		code, res := api(user, pass, http.MethodPost, "/api/v1/sync",
			map[string]any{"repo": repo, "sub": "/lib", "branch": "main"})
		if code == http.StatusForbidden {
			return errmsg(res)
		}
		return ""
	}
	pushRoot := func(user, pass string) string {
		t.Helper()
		turn++
		dir := support.CloneRepo(t, s, url(user, pass))
		support.Write(t, filepath.Join(dir, "README.md"), fmt.Sprintf("by %s, %d\n", user, turn))
		support.Git(t, dir, "add", "-A")
		support.Git(t, dir, "commit", "-qam", fmt.Sprintf("by %s, %d", user, turn))
		return answer(support.GitTry(dir, "push", "-q", "origin", "main"))
	}
	doors := []door{pushTree, pushProjection, commitAPI, syncAPI}
	// everyDoor sends a user through every door onto the directory's
	// timeline: the write lands (want is "") or is refused with that
	// sentence in what the client read.
	everyDoor := func(user, pass, want, why string) {
		t.Helper()
		for _, d := range doors {
			got := d(user, pass)
			if want == "" {
				assert.Equal(t, "", got, "%s, %s", why, user)
				continue
			}
			assert.Contains(t, got, want, "%s, %s", why, user)
		}
	}
	const askMR = "protected branch: open a merge request"

	// A rule on the directory's own anchor alone: every door onto the
	// directory's main closes to a developer and opens to the owner and to
	// an administrator; the root's main — the same name, another timeline —
	// stays open.
	require.NoError(t, ms.PutBranchRule(t.Context(), meta.BranchRule{
		Repo: repo, Anchor: lib, Branch: "main", Level: meta.RuleProtected, Approvals: 1}))
	everyDoor("bob", "b", askMR, "the directory's rule")
	everyDoor("alice", "a", "", "the owner")
	everyDoor("admin", "x", "", "the administrator")
	assert.Equal(t, "", pushRoot("bob", "b"), "the root's main carries no rule")

	// A rule on the root reaches down. The directory's rule gone and the
	// root's main closed, every door onto the directory's main is closed too
	// — for the owner as much as for a developer, since nobody may push the
	// root's main directly.
	require.NoError(t, ms.DeleteBranchRule(t.Context(), repo, lib, "main"))
	code, res := api("admin", "x", http.MethodPut, "/api/v1/repos/dirs/branch-rules/main",
		map[string]any{"level": "merge-request-only", "approvals": 1})
	require.Equal(t, 200, code, "%v", res)
	everyDoor("bob", "b", askMR, "the root's rule, reaching down")
	everyDoor("alice", "a", askMR, "the root's rule, reaching down")
	assert.Contains(t, pushRoot("bob", "b"), askMR, "the root's rule fences the root")
	everyDoor("admin", "x", "", "the administrator")

	// Both anchors rule the branch, each field at its strictest. The root
	// leaves its main to the owner and the directory opens its own to
	// developers: the chain stays the owner's — a directory's rule cannot
	// loosen what the root set.
	rootRule := meta.BranchRule{Repo: repo, Anchor: model.RootAnchor, Branch: "main",
		DirectPush: meta.RuleOwner, Delete: meta.RuleNone, Approvals: 1}
	dirRule := meta.BranchRule{Repo: repo, Anchor: lib, Branch: "main",
		DirectPush: meta.RuleDeveloper, Delete: meta.RuleDeveloper, Approvals: 1}
	require.NoError(t, ms.PutBranchRule(t.Context(), dirRule))
	require.NoError(t, ms.PutBranchRule(t.Context(), rootRule))
	everyDoor("bob", "b", askMR, "the root's circle is the narrower one")
	assert.Contains(t, pushRoot("bob", "b"), askMR, "the root's own rule fences the root")
	everyDoor("alice", "a", "", "the owner")

	// ...and the other way round: the root opens its main to developers and
	// the directory narrows it to the owner. The root stays open; every
	// door onto the directory does not.
	dirRule.DirectPush = meta.RuleOwner
	rootRule.DirectPush = meta.RuleDeveloper
	require.NoError(t, ms.PutBranchRule(t.Context(), dirRule))
	require.NoError(t, ms.PutBranchRule(t.Context(), rootRule))
	assert.Equal(t, "", pushRoot("bob", "b"), "the root's own rule is the developers'")
	everyDoor("bob", "b", askMR, "the directory's circle is the narrower one")
	everyDoor("alice", "a", "", "the owner")
}

// TestADeveloperDoesNotDeleteWhatTheyCouldRebuild — T220
// (docs/design/branch-protection.md §4): a branch once deleted is created
// again from any history, so a deletion and a push together are a rewind in
// two steps. Where the rule allows no rewind, a developer who may delete
// the branch and push it directly may not delete it — over git and over the
// ref API, which ask the same table. The owner and an administrator delete
// as the rule says, so does a developer who could not rebuild the branch,
// and with the rewind allowed the deletion is the smaller of what the rule
// already permits.
func TestADeveloperDoesNotDeleteWhatTheyCouldRebuild(t *testing.T) {
	support.NeedGit(t)
	s, _ := newRuleServer(t)
	const repo = "rebuild"
	url := func(user, pass string) string { return credURL(s, user, pass, "/r/rebuild.git") }
	owner, dev := url("alice", "a"), url("bob", "b")
	api := func(user, pass, method, path string, body any) (int, map[string]any) {
		t.Helper()
		return mergeRequestAPI(t, s, user, pass, method, path, body)
	}
	rule := func(directPush, del string, force bool) (int, map[string]any) {
		t.Helper()
		return api("alice", "a", http.MethodPut, "/api/v1/repos/rebuild/branch-rules/shared",
			map[string]any{"direct_push": directPush, "delete": del, "force_push": force, "approvals": 1})
	}
	tip := func() string {
		t.Helper()
		return strings.Fields(support.Git(t, "", "ls-remote", owner, "refs/heads/shared"))[0]
	}

	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "note.txt"), "seed\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", owner, "main")
	support.Git(t, src, "checkout", "-q", "-b", "shared")
	support.Write(t, filepath.Join(src, "note.txt"), "first\n")
	support.Git(t, src, "commit", "-qam", "first")
	support.Git(t, src, "push", "-q", owner, "shared")
	// Another history from the seed: pushed at shared, it replaces what the
	// branch held.
	support.Git(t, src, "checkout", "-q", "-b", "rewritten", "main")
	support.Write(t, filepath.Join(src, "note.txt"), "another\n")
	support.Git(t, src, "commit", "-qam", "another")
	first := tip()

	// Developers push and delete; nobody rewinds.
	code, res := rule(meta.RuleDeveloper, meta.RuleDeveloper, false)
	require.Equal(t, 200, code, "%v", res)
	out, err := support.GitTry(src, "push", "-q", "--force", dev, "rewritten:shared")
	require.Error(t, err, "the rewind itself is refused: %s", out)
	require.Contains(t, out, "non-fast-forward: update would rewind the timeline")
	// ...and so is its first step, in two pushes. Without this the delete
	// lands and the next push opens the name again from the other history.
	const explain = "protected branch: deleting it would let its history be replaced"
	out, err = support.GitTry(src, "push", "-q", dev, ":shared")
	require.Error(t, err, "the developer must not delete what they could rebuild: %s", out)
	require.Contains(t, out, explain)
	require.Equal(t, first, tip(), "the branch stands")
	out, err = support.GitTry(src, "push", "-q", "--force", dev, "rewritten:refs/heads/shared")
	require.Error(t, err, "and the other history does not land in its place: %s", out)
	require.Equal(t, first, tip())

	// The ref API asks the same table. The force it takes is a guard against
	// a slip, so it is no leave from the rule.
	erase := func(user, pass string, force bool) (int, map[string]any) {
		t.Helper()
		return api(user, pass, http.MethodPost, "/api/v1/refs",
			map[string]any{"repo": repo, "name": "refs/heads/shared", "old": tip(), "new": "", "force": force})
	}
	for _, force := range []bool{false, true} {
		code, res = erase("bob", "b", force)
		require.Equal(t, http.StatusForbidden, code, "developer, force %v: %v", force, res)
		require.Contains(t, errmsg(res), explain)
		require.Equal(t, "delete-rewrites", res["error"].(map[string]any)["data"].(map[string]any)["reason"], "%v", res)
	}
	require.Equal(t, first, tip(), "the branch stands")

	// The owner and the administrator delete as the rule says: the rule is
	// the owner's to change, and the administrator stands above it.
	code, res = erase("alice", "a", false)
	require.Equal(t, http.StatusBadRequest, code, "the owner is still asked for the force: %v", res)
	code, res = erase("alice", "a", true)
	require.Equal(t, 200, code, "the owner deletes: %v", res)
	support.Git(t, src, "push", "-q", dev, "rewritten:shared")
	// The name is open again, by the developer's own push rank: the owner's
	// deletion ended the branch, and nothing of it is held against the name.
	// What the advertisement then shows for a name rebuilt after a deletion
	// is the weave's question, not the rule's, so this reads presence alone.
	assert.Contains(t, support.Git(t, "", "ls-remote", owner, "refs/heads/shared"), "refs/heads/shared")
	code, res = rule(meta.RuleDeveloper, meta.RuleDeveloper, false)
	require.Equal(t, 200, code, "%v", res)
	support.Git(t, src, "push", "-q", url("admin", "x"), ":shared")
	support.Git(t, src, "push", "-q", owner, "shared")

	// With the rewind allowed, the deletion is the smaller of what the rule
	// already permits.
	code, res = rule(meta.RuleDeveloper, meta.RuleDeveloper, true)
	require.Equal(t, 200, code, "%v", res)
	support.Git(t, src, "push", "-q", dev, ":shared")
	support.Git(t, src, "push", "-q", dev, "rewritten:shared")

	// A developer who could not rebuild the branch deletes as the rule says:
	// only the owner pushes here, so the name cannot come back by that hand.
	code, res = rule(meta.RuleOwner, meta.RuleDeveloper, false)
	require.Equal(t, 200, code, "%v", res)
	support.Git(t, src, "push", "-q", dev, ":shared")
	out, err = support.GitTry(src, "push", "-q", dev, "rewritten:shared")
	require.Error(t, err, "the developer opens the name under an owner-only push: %s", out)
	require.Contains(t, out, "protected branch: open a merge request")
	support.Git(t, src, "push", "-q", owner, "shared")
}
