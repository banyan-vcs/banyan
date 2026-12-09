// rulecontract_test.go — T167 (docs/design/branch-protection.md §5, §6,
// §8): the rules and the repository owner as the contract spells them on
// the JSON face. A PUT is the whole rule and what it leaves out is the
// rule's default; a PATCH changes what it names; sub picks the timeline. A
// refusal has its own code and names the repository, the ref, the anchor
// and the row. The owner is a resource of its own: read by any member,
// transferred by the owner or an administrator, first named by an
// administrator alone.
package authz

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/model"
)

func TestBranchRuleContract(t *testing.T) {
	support.NeedGit(t)
	s, ms := newRuleServer(t)
	const repo = "contract"
	url := func(user, pass string) string { return credURL(s, user, pass, "/r/contract.git") }
	api := func(user, pass, method, path string, body any) (int, map[string]any) {
		t.Helper()
		return mergeRequestAPI(t, s, user, pass, method, path, body)
	}
	put := func(branch, sub string, body map[string]any) (int, map[string]any) {
		t.Helper()
		return api("alice", "a", http.MethodPut, "/api/v1/repos/contract/branch-rules/"+branch+sub, body)
	}
	patch := func(user, pass, branch, sub string, body map[string]any) (int, map[string]any) {
		t.Helper()
		return api(user, pass, http.MethodPatch, "/api/v1/repos/contract/branch-rules/"+branch+sub, body)
	}
	// ruleOf reads a rule's settings off an answer.
	ruleOf := func(res map[string]any) map[string]any {
		out := map[string]any{}
		for _, k := range []string{"branch", "level", "anchor", "direct_push", "delete", "force_push", "approvals"} {
			out[k] = res[k]
		}
		return out
	}

	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "contract\n")
	support.Write(t, filepath.Join(src, "lib", "a.txt"), "a\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", url("alice", "a"), "main")
	support.Git(t, src, "branch", "-q", "open")
	support.Git(t, src, "push", "-q", url("alice", "a"), "open")

	// A PUT is the whole rule, and the answer is the rule as it was kept.
	code, res := put("release/v2", "", map[string]any{
		"direct_push": "developer", "delete": "owner", "force_push": true, "approvals": 2})
	require.Equal(t, 200, code, "%v", res)
	assert.Equal(t, map[string]any{"repo": repo, "branch": "release/v2", "level": "protected", "approvals": float64(2),
		"anchor": "/", "direct_push": "developer", "delete": "owner", "force_push": true}, res)

	// What a PUT leaves out takes the rule's default: the owner pushes,
	// nobody deletes, no rewind, one approval.
	code, res = put("main", "", map[string]any{})
	require.Equal(t, 200, code, "%v", res)
	defaults := map[string]any{"branch": "main", "level": "protected", "anchor": "/",
		"direct_push": "owner", "delete": "none", "force_push": false, "approvals": float64(1)}
	assert.Equal(t, defaults, ruleOf(res))

	// The two-level shorthand still stands in for direct_push, and a stated
	// 0 approvals is a rule without an approval gate.
	code, res = put("main", "", map[string]any{"level": "merge-request-only"})
	require.Equal(t, 200, code, "%v", res)
	assert.Equal(t, map[string]any{"branch": "main", "level": "merge-request-only", "anchor": "/",
		"direct_push": "none", "delete": "none", "force_push": false, "approvals": float64(1)}, ruleOf(res))
	code, res = put("main", "", map[string]any{"level": "protected", "approvals": 0})
	require.Equal(t, 200, code, "%v", res)
	assert.Equal(t, "owner", res["direct_push"], "%v", res)
	assert.Equal(t, float64(0), res["approvals"], "%v", res)

	// What does not hold together is refused before anything is stored.
	for _, bad := range []struct {
		body map[string]any
		want string
	}{
		{map[string]any{"level": "protected", "direct_push": "none"}, "contradicts"},
		{map[string]any{"level": "loose"}, "level must be"},
		{map[string]any{"direct_push": "everybody"}, "direct_push must be"},
		{map[string]any{"delete": "root"}, "delete must be"},
		{map[string]any{"direct_push": "none", "approvals": 0}, "at least one approval"},
		{map[string]any{"approvals": 10}, "approvals must be"},
	} {
		code, res = put("main", "", bad.body)
		require.Equal(t, http.StatusBadRequest, code, "%v: %v", bad.body, res)
		require.Equal(t, "INVALID_ARG", res["error"].(map[string]any)["code"], "%v", bad.body)
		assert.Contains(t, errmsg(res), bad.want, "%v", bad.body)
	}
	code, res = api("alice", "a", http.MethodGet, "/api/v1/repos/contract/branch-rules?sub=/", nil)
	require.Equal(t, 200, code, "%v", res)
	assert.Equal(t, "owner", res["rules"].([]any)[0].(map[string]any)["direct_push"], "a refused write changes nothing")

	// A PATCH changes what it names and leaves the rest.
	code, res = put("release/v2", "", map[string]any{"direct_push": "developer", "approvals": 3})
	require.Equal(t, 200, code, "%v", res)
	code, res = patch("alice", "a", "release/v2", "", map[string]any{"delete": "developer"})
	require.Equal(t, 200, code, "%v", res)
	assert.Equal(t, map[string]any{"branch": "release/v2", "level": "protected", "anchor": "/",
		"direct_push": "developer", "delete": "developer", "force_push": false, "approvals": float64(3)}, ruleOf(res))
	code, res = patch("alice", "a", "release/v2", "", map[string]any{"force_push": true, "approvals": 0})
	require.Equal(t, 200, code, "%v", res)
	assert.Equal(t, map[string]any{"branch": "release/v2", "level": "protected", "anchor": "/",
		"direct_push": "developer", "delete": "developer", "force_push": true, "approvals": float64(0)}, ruleOf(res))

	// The label is not PATCH's to change — it is read off direct_push — an
	// empty PATCH names nothing, a rule that is not there is 404, and the
	// write is the owner's.
	code, res = patch("alice", "a", "release/v2", "", map[string]any{"level": "protected"})
	require.Equal(t, http.StatusBadRequest, code, "%v", res)
	assert.Contains(t, errmsg(res), "level")
	code, res = patch("alice", "a", "release/v2", "", map[string]any{})
	require.Equal(t, http.StatusBadRequest, code, "%v", res)
	assert.Contains(t, errmsg(res), "name a setting")
	code, res = patch("alice", "a", "nope", "", map[string]any{"delete": "owner"})
	require.Equal(t, http.StatusNotFound, code, "%v", res)
	assert.Equal(t, "NOT_FOUND", res["error"].(map[string]any)["code"], "%v", res)
	code, res = patch("bob", "b", "release/v2", "", map[string]any{"delete": "owner"})
	require.Equal(t, http.StatusForbidden, code, "%v", res)
	assert.Equal(t, "FORBIDDEN", res["error"].(map[string]any)["code"], "%v", res)

	// sub picks the timeline: the same branch name is another rule on
	// another anchor. A directory's rule names a circle — the gate, nobody
	// pushes, is the root's alone (T215): a directory timeline has no merge
	// request for a way in.
	code, res = put("main", "?sub=/lib", map[string]any{"direct_push": "developer"})
	require.Equal(t, 200, code, "%v", res)
	assert.Equal(t, "/lib", res["anchor"], "%v", res)
	assert.Equal(t, "protected", res["level"], "%v", res)
	assert.Equal(t, "developer", res["direct_push"], "%v", res)
	for _, body := range []map[string]any{
		{"direct_push": "none", "approvals": 1},
		{"level": "merge-request-only"},
	} {
		code, res = put("gate", "?sub=/lib", body)
		require.Equal(t, http.StatusBadRequest, code, "%v: %v", body, res)
		assert.Equal(t, "INVALID_ARG", res["error"].(map[string]any)["code"], "%v", body)
		assert.Contains(t, errmsg(res), "belongs at the root", "%v", body)
	}
	code, res = api("alice", "a", http.MethodGet, "/api/v1/repos/contract/branch-rules", nil)
	require.Equal(t, 200, code, "%v", res)
	rules := res["rules"].([]any)
	require.Len(t, rules, 3, "%v", res)
	// Anchor first, then branch: the root's rules come first.
	assert.Equal(t, "main", rules[0].(map[string]any)["branch"])
	assert.Equal(t, "release/v2", rules[1].(map[string]any)["branch"])
	assert.Equal(t, "/lib", rules[2].(map[string]any)["anchor"])
	code, res = api("alice", "a", http.MethodGet, "/api/v1/repos/contract/branch-rules?sub=/lib", nil)
	require.Equal(t, 200, code, "%v", res)
	require.Len(t, res["rules"], 1, "%v", res)
	assert.Equal(t, "main", res["rules"].([]any)[0].(map[string]any)["branch"])
	code, res = api("alice", "a", http.MethodGet, "/api/v1/repos/contract/branch-rules?sub=/docs", nil)
	require.Equal(t, 200, code, "%v", res)
	assert.Empty(t, res["rules"], "%v", res)
	code, res = api("alice", "a", http.MethodGet, "/api/v1/repos/contract/branch-rules?sub=lib", nil)
	require.Equal(t, http.StatusBadRequest, code, "an anchor is an absolute path: %v", res)
	// Deleting on one timeline leaves the others alone.
	code, res = api("alice", "a", http.MethodDelete, "/api/v1/repos/contract/branch-rules/main?sub=/lib", nil)
	require.Equal(t, 200, code, "%v", res)
	code, res = api("alice", "a", http.MethodGet, "/api/v1/repos/contract/branch-rules", nil)
	require.Equal(t, 200, code, "%v", res)
	require.Len(t, res["rules"], 2, "%v", res)
	// An unknown repository is 404, on a read as on a write.
	code, _ = api("alice", "a", http.MethodGet, "/api/v1/repos/nowhere/branch-rules", nil)
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = api("admin", "x", http.MethodPut, "/api/v1/repos/nowhere/branch-rules/main", map[string]any{})
	assert.Equal(t, http.StatusNotFound, code)

	// --- the refusal: its own code, and the place and the row it names ---
	code, res = put("open", "", map[string]any{})
	require.Equal(t, 200, code, "%v", res)
	code, res = put("main", "?sub=/lib", map[string]any{})
	require.Equal(t, 200, code, "%v", res)
	refused := func(code int, res map[string]any, ref, anchor, reason, text string) {
		t.Helper()
		require.Equal(t, http.StatusForbidden, code, "%v", res)
		e := res["error"].(map[string]any)
		assert.Equal(t, "BRANCH_PROTECTED", e["code"], "%v", res)
		assert.Equal(t, text, e["message"], "%v", res)
		assert.Equal(t, map[string]any{"repo": repo, "ref": ref, "anchor": anchor, "reason": reason}, e["data"], "%v", res)
	}
	tip := rootTip(t, url("alice", "a"), "main")
	code, res = api("bob", "b", http.MethodPost, "/api/v1/commit",
		map[string]any{"repo": repo, "branch": "main", "base": tip, "message": "direct", "changes": []map[string]any{}})
	refused(code, res, "refs/heads/main", "/", "merge-request-required", "main: protected branch: open a merge request")
	code, res = api("bob", "b", http.MethodPost, "/api/v1/sync", map[string]any{"repo": repo, "sub": "/lib", "branch": "main"})
	refused(code, res, "refs/heads/main", "/lib", "merge-request-required", "main: protected branch: open a merge request")
	code, res = api("alice", "a", http.MethodPost, "/api/v1/commit",
		map[string]any{"repo": repo, "branch": "main", "base": tip, "message": "ahead", "changes": []map[string]any{}})
	require.Equal(t, 200, code, "%v", res)
	ahead, _ := res["head"].(string)
	require.NotEmpty(t, ahead)
	move := func(user, pass, name, old, newHead string, force bool) (int, map[string]any) {
		t.Helper()
		body := map[string]any{"repo": repo, "name": name, "old": old, "new": newHead, "force": force}
		return api(user, pass, http.MethodPost, "/api/v1/refs", body)
	}
	code, res = move("alice", "a", "refs/heads/main", ahead, tip, true)
	refused(code, res, "refs/heads/main", "/", "force-push-blocked", "main: non-fast-forward: update would rewind the timeline")
	openTip := rootTip(t, url("alice", "a"), "open")
	code, res = move("alice", "a", "refs/heads/open", openTip, "", true)
	refused(code, res, "refs/heads/open", "/", "delete-blocked", "open: protected branch: deletion is blocked")

	// --- the owner ---
	code, res = api("alice", "a", http.MethodGet, "/api/v1/repos/contract/owner", nil)
	require.Equal(t, 200, code, "%v", res)
	assert.Equal(t, map[string]any{"repo": repo, "owner": "alice", "viewer_rank": "owner"}, res)
	code, res = api("bob", "b", http.MethodGet, "/api/v1/repos/contract/owner", nil)
	require.Equal(t, 200, code, "%v", res)
	assert.Equal(t, "developer", res["viewer_rank"], "%v", res)
	code, res = api("admin", "x", http.MethodGet, "/api/v1/repos/contract/owner", nil)
	require.Equal(t, 200, code, "%v", res)
	assert.Equal(t, "admin", res["viewer_rank"], "%v", res)
	// The list carries the owner too.
	code, res = api("alice", "a", http.MethodGet, "/api/v1/repos", nil)
	require.Equal(t, 200, code, "%v", res)
	assert.Equal(t, "alice", res["repos"].([]any)[0].(map[string]any)["owner"], "%v", res)

	// The owner hands the repository on, and stands as a developer from
	// there: not theirs to take back. The new owner's is.
	code, res = api("alice", "a", http.MethodPut, "/api/v1/repos/contract/owner", map[string]any{"owner": "bob"})
	require.Equal(t, 200, code, "%v", res)
	assert.Equal(t, map[string]any{"repo": repo, "owner": "bob", "viewer_rank": "developer"}, res)
	code, res = api("alice", "a", http.MethodPut, "/api/v1/repos/contract/owner", map[string]any{"owner": "alice"})
	require.Equal(t, http.StatusForbidden, code, "%v", res)
	code, res = api("bob", "b", http.MethodPut, "/api/v1/repos/contract/owner", map[string]any{"owner": "alice"})
	require.Equal(t, 200, code, "%v", res)
	assert.Equal(t, map[string]any{"repo": repo, "owner": "alice", "viewer_rank": "developer"}, res)
	// An administrator may put anybody there; a name with a space in it is
	// no name.
	code, res = api("admin", "x", http.MethodPut, "/api/v1/repos/contract/owner", map[string]any{"owner": "alice"})
	require.Equal(t, 200, code, "%v", res)
	code, res = api("alice", "a", http.MethodPut, "/api/v1/repos/contract/owner", map[string]any{"owner": "two words"})
	require.Equal(t, http.StatusBadRequest, code, "%v", res)
	code, _ = api("alice", "a", http.MethodGet, "/api/v1/repos/nowhere/owner", nil)
	assert.Equal(t, http.StatusNotFound, code)

	// A repository that names no owner takes its first one from an
	// administrator alone.
	require.NoError(t, ms.CreateRepo(t.Context(), "orphan", model.SHA1))
	code, res = api("bob", "b", http.MethodPut, "/api/v1/repos/orphan/owner", map[string]any{"owner": "bob"})
	require.Equal(t, http.StatusForbidden, code, "%v", res)
	assert.Contains(t, errmsg(res), "administrator")
	code, res = api("admin", "x", http.MethodPut, "/api/v1/repos/orphan/owner", map[string]any{"owner": "bob"})
	require.Equal(t, 200, code, "%v", res)
	assert.Equal(t, map[string]any{"repo": "orphan", "owner": "bob", "viewer_rank": "admin"}, res)

	// --- a merge request carries the target's rule as its settings ---
	support.Git(t, src, "checkout", "-q", "-b", "feat")
	support.Write(t, filepath.Join(src, "feat.txt"), "feat\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "feat")
	support.Git(t, src, "push", "-q", url("alice", "a"), "feat")
	code, res = api("alice", "a", http.MethodPost, "/api/v1/repos/contract/merge-requests",
		map[string]any{"source": "feat", "target": "main", "title": "feat into main"})
	require.Equal(t, http.StatusCreated, code, "%v", res)
	code, res = api("alice", "a", http.MethodGet, "/api/v1/repos/contract/merge-requests/1", nil)
	require.Equal(t, 200, code, "%v", res)
	assert.Equal(t, "protected", res["rule_level"], "%v", res)
	assert.Equal(t, "owner", res["rule_direct_push"], "%v", res)
	assert.Equal(t, "none", res["rule_delete"], "%v", res)
	_, onWire := res["rule_force_push"]
	assert.False(t, onWire, "a rule that keeps force push closed leaves the flag out: %v", res)
	code, res = patch("alice", "a", "main", "", map[string]any{"force_push": true, "delete": "developer"})
	require.Equal(t, 200, code, "%v", res)
	code, res = api("alice", "a", http.MethodGet, "/api/v1/repos/contract/merge-requests/1", nil)
	require.Equal(t, 200, code, "%v", res)
	assert.Equal(t, true, res["rule_force_push"], "%v", res)
	assert.Equal(t, "developer", res["rule_delete"], "%v", res)
}
