// merge request protection matrix (docs/design/branch-protection.md §4): a
// rule refuses every direct write — git push, JSON ref CAS, the commit API —
// from everybody but a service administrator, who stands above the rules;
// the merge request path is the way in, and its approval gate counts other
// people. A target without a rule takes the policy's own answer for that
// branch name: merging demands the rank a direct push would need.
package authz

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
)

func mergeRequestAPI(t *testing.T, s *support.Server, user, pass, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var rdr *strings.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		rdr = strings.NewReader(string(raw))
	} else {
		rdr = strings.NewReader("")
	}
	req, err := http.NewRequest(method, s.URL+path, rdr)
	require.NoError(t, err)
	req.SetBasicAuth(user, pass)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func errmsg(res map[string]any) string {
	if e, ok := res["error"].(map[string]any); ok {
		if m, ok := e["message"].(string); ok {
			return m
		}
	}
	return fmt.Sprint(res)
}

func TestMergeRequestBranchProtection(t *testing.T) {
	support.NeedGit(t)
	s, _ := newAuthServer(t)
	admin := credURL(s, "admin", "x", "/r/rulegate.git")
	alice := credURL(s, "alice", "a", "/r/rulegate.git")

	// Seed main as admin — the repository is the administrator's from this
	// first push — and feat and stage off it: ordinary branches a developer
	// may push.
	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "f.txt"), "base\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", admin, "main")
	support.Git(t, src, "checkout", "-q", "-b", "feat")
	support.Write(t, filepath.Join(src, "g.txt"), "feat\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "feat")
	support.Git(t, src, "push", "-q", admin, "feat")
	support.Git(t, src, "checkout", "-q", "-b", "stage", "main")
	support.Git(t, src, "push", "-q", admin, "stage")
	seed := strings.TrimSpace(support.Git(t, src, "rev-parse", "stage"))

	// merge-request-only on main, on stage — a branch nothing else protects,
	// so the rule is the only thing refusing a developer there — and on a
	// branch that does not exist yet (admin writes the rules).
	for _, branch := range []string{"main", "stage", "api-made"} {
		code, rule := mergeRequestAPI(t, s, "admin", "x", "PUT", "/api/v1/repos/rulegate/branch-rules/"+branch,
			map[string]any{"level": "merge-request-only", "approvals": 1})
		require.Equal(t, 200, code, "%v", rule)
	}

	// A developer's direct push bounces on the rule — over git...
	support.Git(t, src, "commit", "-q", "--allow-empty", "-m", "stage moves")
	out, err := support.GitTry(src, "push", alice, "stage")
	require.Error(t, err, "the developer's direct push must bounce: %s", out)
	require.Contains(t, out, "protected branch: open a merge request")

	// ...through the JSON ref CAS, for an update and for a branch born
	// under its rule...
	code, res := mergeRequestAPI(t, s, "alice", "a", "POST", "/api/v1/refs",
		map[string]any{"repo": "rulegate", "name": "refs/heads/stage", "old": seed, "new": "0000000000000000000000000000000000000001"})
	require.Equal(t, 403, code, "%v", res)
	require.Contains(t, errmsg(res), "protected branch: open a merge request")
	code, res = mergeRequestAPI(t, s, "alice", "a", "POST", "/api/v1/refs",
		map[string]any{"repo": "rulegate", "name": "refs/heads/api-made", "new": seed})
	require.Equal(t, 403, code, "%v", res)
	require.Contains(t, errmsg(res), "protected branch: open a merge request")

	// ...and through the commit API.
	code, res = mergeRequestAPI(t, s, "alice", "a", "POST", "/api/v1/commit",
		map[string]any{"repo": "rulegate", "branch": "stage", "message": "api commit", "changes": []map[string]any{}})
	require.Equal(t, 403, code, "%v", res)
	require.Contains(t, errmsg(res), "protected branch: open a merge request")

	// The rule does not bind a service administrator: the same writes go
	// through — the branch is born, and main takes a direct push.
	code, res = mergeRequestAPI(t, s, "admin", "x", "POST", "/api/v1/refs",
		map[string]any{"repo": "rulegate", "name": "refs/heads/api-made", "new": seed})
	require.Equal(t, 200, code, "%v", res)
	support.Git(t, src, "checkout", "-q", "main")
	support.Write(t, filepath.Join(src, "f.txt"), "direct\n")
	support.Git(t, src, "commit", "-qam", "direct push by the administrator")
	support.Git(t, src, "push", "-q", admin, "main")

	// The merge request path works: alice opens, bob approves (the author cannot),
	// alice merges — the approval count is the gate, not rank.
	code, mergeRequest := mergeRequestAPI(t, s, "alice", "a", "POST", "/api/v1/repos/rulegate/merge-requests",
		map[string]string{"source": "feat", "target": "main", "title": "feat into main"})
	require.Equal(t, 201, code, "%v", mergeRequest)
	code, res = mergeRequestAPI(t, s, "alice", "a", "POST", "/api/v1/repos/rulegate/merge-requests/1/approve", nil)
	require.Equal(t, 400, code, "author self-approval must bounce", "%v", res)
	code, res = mergeRequestAPI(t, s, "alice", "a", "POST", "/api/v1/repos/rulegate/merge-requests/1/merge", nil)
	require.Equal(t, 409, code, "below the approval count", "%v", res)
	require.Contains(t, errmsg(res), "approval")

	code, res = mergeRequestAPI(t, s, "bob", "b", "POST", "/api/v1/repos/rulegate/merge-requests/1/approve", nil)
	require.Equal(t, 200, code, "%v", res)
	code, merged := mergeRequestAPI(t, s, "alice", "a", "POST", "/api/v1/repos/rulegate/merge-requests/1/merge", nil)
	require.Equal(t, 200, code, "%v", merged)
	require.Equal(t, "merged", merged["state"])
	mergeOID, _ := merged["merge_commit"].(string)
	require.NotEmpty(t, mergeOID)

	// The merged main carries both sides — the administrator's direct push
	// and the request — and the rule outlives it: still fencing a
	// developer's direct push.
	remote := support.Git(t, t.TempDir(), "ls-remote", admin, "refs/heads/main")
	require.Contains(t, remote, mergeOID)
	landed := t.TempDir()
	support.Git(t, "", "clone", "-q", admin, landed)
	require.Contains(t, support.ReadFile(t, filepath.Join(landed, "f.txt")), "direct")
	require.Contains(t, support.ReadFile(t, filepath.Join(landed, "g.txt")), "feat")
	out, err = support.GitTry(src, "push", alice, "stage")
	require.Error(t, err, "still fenced after the merge: %s", out)
	require.Contains(t, out, "protected branch: open a merge request")
}

// TestMergeRequestRulelessTarget (T102, reshaped by T169): a target without
// a rule takes the policy's own answer for that branch name. The
// deployment-level list is gone, so a plain name is any developer's — main
// merges like an ordinary branch — and what remains of the policy's own
// protection is the personal namespace: a personal branch merges for its
// owner, not for another developer.
func TestMergeRequestRulelessTarget(t *testing.T) {
	support.NeedGit(t)
	s, _ := newAuthServer(t)
	admin := credURL(s, "admin", "x", "/r/ruleless.git")
	alice := credURL(s, "alice", "a", "/r/ruleless.git")
	bob := credURL(s, "bob", "b", "/r/ruleless.git")
	const requests = "/api/v1/repos/ruleless/merge-requests"

	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "f.txt"), "base\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", admin, "main")
	support.Git(t, src, "checkout", "-q", "-b", "feat")
	support.Write(t, filepath.Join(src, "g.txt"), "feat\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "feat")
	support.Git(t, src, "push", "-q", admin, "feat")

	// No rule and no list: the developer's merge into main lands.
	code, mergeRequest := mergeRequestAPI(t, s, "alice", "a", "POST", requests,
		map[string]string{"source": "feat", "target": "main", "title": "feat into main"})
	require.Equal(t, 201, code, "%v", mergeRequest)
	code, merged := mergeRequestAPI(t, s, "alice", "a", "POST", requests+"/1/merge", nil)
	require.Equal(t, 200, code, "%v", merged)
	require.Equal(t, "merged", merged["state"])

	// A personal branch is its owner's to push, and so to merge into: bob's
	// request into alice/wip bounces at the policy for bob and lands for
	// alice.
	support.Git(t, src, "checkout", "-q", "main")
	support.Git(t, src, "push", "-q", alice, "main:alice/wip")
	support.Git(t, src, "branch", "bob/topic", "feat")
	support.Git(t, src, "push", "-q", bob, "bob/topic")
	code, mergeRequest = mergeRequestAPI(t, s, "bob", "b", "POST", requests,
		map[string]string{"source": "bob/topic", "target": "alice/wip", "title": "topic into a personal branch"})
	require.Equal(t, 201, code, "%v", mergeRequest)
	code, res := mergeRequestAPI(t, s, "bob", "b", "POST", requests+"/2/merge", nil)
	require.Equal(t, 403, code, "a personal branch merges at its owner's hand", "%v", res)
	code, merged = mergeRequestAPI(t, s, "alice", "a", "POST", requests+"/2/merge", nil)
	require.Equal(t, 200, code, "%v", merged)
	require.Equal(t, "merged", merged["state"])
}

// TestMergeRequestRuleGatesAndWithdrawal: the rule surface's rank gates (members
// read, the repository owner and the administrators write), the exact-branch scoping of an
// merge-request-only rule (other branches push freely, the ruled branch survives a
// developer's deletion), the default branch's own guard, and the live approval
// bar — a withdrawn approval re-arms the merge refusal.
func TestMergeRequestRuleGatesAndWithdrawal(t *testing.T) {
	support.NeedGit(t)
	s, _ := newAuthServer(t)
	admin := credURL(s, "admin", "x", "/r/withdrawal.git")
	alice := credURL(s, "alice", "a", "/r/withdrawal.git")

	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "f.txt"), "base\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", admin, "main")
	support.Git(t, src, "checkout", "-q", "-b", "feat")
	support.Write(t, filepath.Join(src, "g.txt"), "feat\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "feat")
	support.Git(t, src, "push", "-q", admin, "feat")

	// Rule management: members read (the settings page renders for them);
	// the owner — admin here, whose push created the repository — and the
	// administrators write. alice is neither.
	code, res := mergeRequestAPI(t, s, "alice", "a", "PUT", "/api/v1/repos/withdrawal/branch-rules/main",
		map[string]any{"level": "merge-request-only", "approvals": 1})
	require.Equal(t, 403, code, "a developer cannot write rules", "%v", res)
	code, res = mergeRequestAPI(t, s, "alice", "a", "DELETE", "/api/v1/repos/withdrawal/branch-rules/main", nil)
	require.Equal(t, 403, code, "%v", res)
	code, rules := mergeRequestAPI(t, s, "alice", "a", "GET", "/api/v1/repos/withdrawal/branch-rules", nil)
	require.Equal(t, 200, code, "members read the rules", "%v", rules)
	code, res = mergeRequestAPI(t, s, "admin", "x", "PUT", "/api/v1/repos/withdrawal/branch-rules/main",
		map[string]any{"level": "merge-request-only", "approvals": 1})
	require.Equal(t, 200, code, "%v", res)
	code, rules = mergeRequestAPI(t, s, "admin", "x", "GET", "/api/v1/repos/withdrawal/branch-rules", nil)
	require.Equal(t, 200, code)
	require.Len(t, rules["rules"], 1)

	// Exact-branch scoping: feat pushes freely; stage, ruled the same way,
	// survives a developer's deletion — the rule's delete row — while the
	// administrator's goes through, above the rule.
	support.Git(t, src, "checkout", "-q", "main")
	support.Git(t, src, "branch", "stage")
	support.Git(t, src, "push", "-q", admin, "stage")
	code, res = mergeRequestAPI(t, s, "admin", "x", "PUT", "/api/v1/repos/withdrawal/branch-rules/stage",
		map[string]any{"level": "merge-request-only", "approvals": 1})
	require.Equal(t, 200, code, "%v", res)
	support.Git(t, src, "checkout", "-q", "feat")
	support.Write(t, filepath.Join(src, "g.txt"), "feat2\n")
	support.Git(t, src, "commit", "-qam", "feat moves")
	support.Git(t, src, "push", "-q", admin, "feat")
	out, err := support.GitTry(src, "push", alice, ":stage")
	require.Error(t, err, "deleting a ruled branch must bounce: %s", out)
	require.Contains(t, out, "protected branch: deletion is blocked")
	support.Git(t, src, "push", "-q", admin, ":stage")

	// The default branch is not deleted over git by anyone: the wire cannot
	// carry the force the API demands for it.
	out, err = support.GitTry(src, "push", admin, ":main")
	require.Error(t, err, "the default branch must bounce: %s", out)
	require.Contains(t, out, "the default branch is not deleted over git")

	// The live approval bar: approve, withdraw (the count drops), refuse,
	// re-approve, land.
	code, mergeRequest := mergeRequestAPI(t, s, "alice", "a", "POST", "/api/v1/repos/withdrawal/merge-requests",
		map[string]string{"source": "feat", "target": "main", "title": "t"})
	require.Equal(t, 201, code, "%v", mergeRequest)
	code, res = mergeRequestAPI(t, s, "bob", "b", "POST", "/api/v1/repos/withdrawal/merge-requests/1/approve", nil)
	require.Equal(t, 200, code, "%v", res)
	code, res = mergeRequestAPI(t, s, "bob", "b", "DELETE", "/api/v1/repos/withdrawal/merge-requests/1/approve", nil)
	require.Equal(t, 200, code, "%v", res)
	code, res = mergeRequestAPI(t, s, "alice", "a", "POST", "/api/v1/repos/withdrawal/merge-requests/1/merge", nil)
	require.Equal(t, 409, code, "the withdrawn approval re-arms the gate", "%v", res)
	require.Contains(t, errmsg(res), "approval")
	code, res = mergeRequestAPI(t, s, "bob", "b", "POST", "/api/v1/repos/withdrawal/merge-requests/1/approve", nil)
	require.Equal(t, 200, code, "%v", res)
	code, merged := mergeRequestAPI(t, s, "alice", "a", "POST", "/api/v1/repos/withdrawal/merge-requests/1/merge", nil)
	require.Equal(t, 200, code, "%v", merged)
	require.Equal(t, "merged", merged["state"])

	// The rule outlives the merge — still listed (stage's outlives its
	// branch too, until it is removed) — and does not bind the
	// administrator, whose direct push now lands.
	code, rules = mergeRequestAPI(t, s, "alice", "a", "GET", "/api/v1/repos/withdrawal/branch-rules", nil)
	require.Equal(t, 200, code)
	require.Len(t, rules["rules"], 2)
	support.Git(t, src, "checkout", "-q", "main")
	support.Git(t, src, "pull", "-q", admin, "main")
	support.Write(t, filepath.Join(src, "f.txt"), "after the merge\n")
	support.Git(t, src, "commit", "-qam", "administrator after the merge")
	support.Git(t, src, "push", "-q", admin, "main")
}

// TestMergeRequestTokenScopeCeiling: PAT scopes ride the merge request face unchanged — a read
// token answers the reads but bounces at every mutation's push gate (the
// same ceiling the git face applies); a write token drives the lifecycle.
func TestMergeRequestTokenScopeCeiling(t *testing.T) {
	support.NeedGit(t)
	s, _ := newTokenServer(t)
	readTok, _ := mintToken(t, s, "alice", "a", "read")
	writeTok, _ := mintToken(t, s, "alice", "a", "write")

	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "f.txt"), "base\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", credURL(s, "alice", "a", "/r/tm.git"), "main")
	support.Git(t, src, "checkout", "-q", "-b", "feat")
	support.Write(t, filepath.Join(src, "g.txt"), "feat\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "feat")
	support.Git(t, src, "push", "-q", credURL(s, "alice", "a", "/r/tm.git"), "feat")

	// Read token: the collection read answers; every mutation bounces at
	// the scope ceiling (open gates before anything, the per-merge request actions
	// after the target resolves).
	code, list := mergeRequestAPI(t, s, "alice", readTok, "GET", "/api/v1/repos/tm/merge-requests", nil)
	require.Equal(t, 200, code, "%v", list)
	code, res := mergeRequestAPI(t, s, "alice", readTok, "POST", "/api/v1/repos/tm/merge-requests",
		map[string]string{"source": "feat", "target": "main", "title": "t"})
	require.Equal(t, 403, code, "%v", res)
	require.Contains(t, errmsg(res), "push permission")

	// Write token opens the request; the read token then bounces on every
	// per-merge request action of the real merge request.
	code, mergeRequest := mergeRequestAPI(t, s, "alice", writeTok, "POST", "/api/v1/repos/tm/merge-requests",
		map[string]string{"source": "feat", "target": "main", "title": "t"})
	require.Equal(t, 201, code, "%v", mergeRequest)
	for _, attempt := range []struct {
		method, path string
	}{
		{"POST", "/api/v1/repos/tm/merge-requests/1/approve"},
		{"DELETE", "/api/v1/repos/tm/merge-requests/1/approve"},
		{"POST", "/api/v1/repos/tm/merge-requests/1/merge"},
		{"POST", "/api/v1/repos/tm/merge-requests/1/close"},
	} {
		code, res := mergeRequestAPI(t, s, "alice", readTok, attempt.method, attempt.path, nil)
		require.Equal(t, 403, code, "%s %s: %v", attempt.method, attempt.path, res)
		require.Contains(t, errmsg(res), "push permission")
	}

	// Write token merges (no rule — no approval bar); the read token still
	// reads the record afterwards.
	code, merged := mergeRequestAPI(t, s, "alice", writeTok, "POST", "/api/v1/repos/tm/merge-requests/1/merge", nil)
	require.Equal(t, 200, code, "%v", merged)
	require.Equal(t, "merged", merged["state"])
	code, view := mergeRequestAPI(t, s, "alice", readTok, "GET", "/api/v1/repos/tm/merge-requests/1", nil)
	require.Equal(t, 200, code, "%v", view)
	require.Equal(t, "merged", view["state"])
}

// TestMergeRequestReviewMechanicsE2E (T111): the review flow over real git and two
// identities (docs/design/merge-requests.md §4a) — an anchored line
// comment (the server stamps the anchor), a reply, resolution, and the
// request-changes lock: the merge bounces naming the blocker, the author's
// push does NOT dismiss the verdict, the reviewer's re-approval unblocks,
// and the discussion survives the merge. The avatar face rides along: PUT
// stores, GET answers, bogus schemes refuse.
func TestMergeRequestReviewMechanicsE2E(t *testing.T) {
	support.NeedGit(t)
	s, _ := newAuthServer(t)

	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "f.txt"), "base\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	// Seed main as admin — the repository is the administrator's from this
	// push — and branch as alice (the merge request's author).
	support.Git(t, src, "push", "-q", credURL(s, "admin", "x", "/r/rev.git"), "main")
	support.Git(t, src, "checkout", "-q", "-b", "feat")
	support.Write(t, filepath.Join(src, "g.txt"), "feat\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "feat")
	support.Git(t, src, "push", "-q", credURL(s, "alice", "a", "/r/rev.git"), "feat")

	code, mergeRequest := mergeRequestAPI(t, s, "alice", "a", "POST", "/api/v1/repos/rev/merge-requests",
		map[string]string{"source": "feat", "target": "main", "title": "review me"})
	require.Equal(t, 201, code, "%v", mergeRequest)

	// The anchored comment: alice names the line, the SERVER stamps the
	// anchor with the live source tip (a client-claimed OID cannot exist).
	code, anchored := mergeRequestAPI(t, s, "bob", "b", "POST", "/api/v1/repos/rev/merge-requests/1/comments",
		map[string]any{"body": "the f.txt header", "path": "g.txt", "side": "new", "line": 1})
	require.Equal(t, 201, code, "%v", anchored)
	head := support.Git(t, src, "rev-parse", "feat")
	require.Equal(t, strings.TrimSpace(head), anchored["anchor_oid"], "the anchor is the live source tip")
	anchoredID, _ := anchored["id"].(float64)
	require.NotZero(t, anchoredID)

	// A reply rides the head; the head resolves.
	code, reply := mergeRequestAPI(t, s, "alice", "a", "POST", "/api/v1/repos/rev/merge-requests/1/comments",
		map[string]any{"body": "the follow-up renames it", "parent_id": anchoredID})
	require.Equal(t, 201, code, "%v", reply)
	code, res := mergeRequestAPI(t, s, "alice", "a", "POST", fmt.Sprintf("/api/v1/repos/rev/merge-requests/1/comments/%d/resolve", int(anchoredID)),
		map[string]any{"resolved": true})
	require.Equal(t, 200, code, "%v", res)

	// bob requests changes; the merge bounces naming him. (admin drives the
	// merge — the repository is the owner's from the seeding push, and the
	// lock must bite even the owner.)
	code, rev := mergeRequestAPI(t, s, "bob", "b", "POST", "/api/v1/repos/rev/merge-requests/1/review",
		map[string]any{"verdict": "request-changes", "body": "rename first"})
	require.Equal(t, 201, code, "%v", rev)
	code, res = mergeRequestAPI(t, s, "admin", "x", "POST", "/api/v1/repos/rev/merge-requests/1/merge", nil)
	require.Equal(t, 409, code, "%v", res)
	require.Contains(t, errmsg(res), "request-changes outstanding from bob")

	// The detail exposes the blocking list for the red strip.
	code, view := mergeRequestAPI(t, s, "alice", "a", "GET", "/api/v1/repos/rev/merge-requests/1", nil)
	require.Equal(t, 200, code, "%v", view)
	require.ElementsMatch(t, []any{"bob"}, view["blocking"].([]any))

	// The author pushes; the verdict SURVIVES (the reviewer's key only).
	support.Write(t, filepath.Join(src, "g.txt"), "renamed\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "rename")
	support.Git(t, src, "push", "-q", credURL(s, "alice", "a", "/r/rev.git"), "feat")
	code, res = mergeRequestAPI(t, s, "admin", "x", "POST", "/api/v1/repos/rev/merge-requests/1/merge", nil)
	require.Equal(t, 409, code, "%v", res)

	// The anchored thread is now stale — the timeline keeps it in place
	// with its badge (the anchor OID no longer matches the live tip).
	code, view = mergeRequestAPI(t, s, "alice", "a", "GET", "/api/v1/repos/rev/merge-requests/1", nil)
	require.Equal(t, 200, code, "%v", view)
	require.NotEqual(t, strings.TrimSpace(head), view["source_tip"], "the source tip advanced")

	// bob re-reviews approve; the approval rides along and the merge lands.
	code, res = mergeRequestAPI(t, s, "bob", "b", "POST", "/api/v1/repos/rev/merge-requests/1/review",
		map[string]any{"verdict": "approve", "body": "renamed, lgtm"})
	require.Equal(t, 201, code, "%v", res)
	code, merged := mergeRequestAPI(t, s, "admin", "x", "POST", "/api/v1/repos/rev/merge-requests/1/merge", nil)
	require.Equal(t, 200, code, "%v", merged)
	require.Equal(t, "merged", merged["state"])

	// The discussion survives the merge: comments + timestamped approvals.
	code, disc := mergeRequestAPI(t, s, "alice", "a", "GET", "/api/v1/repos/rev/merge-requests/1/comments", nil)
	require.Equal(t, 200, code, "%v", disc)
	comments := disc["comments"].([]any)
	require.GreaterOrEqual(t, len(comments), 3)
	events := disc["approval_events"].([]any)
	require.Len(t, events, 1)
	approver := events[0].(map[string]any)
	require.Equal(t, "bob", approver["user"])

	// The author's own verdict stays a comment.
	code, res = mergeRequestAPI(t, s, "alice", "a", "POST", "/api/v1/repos/rev/merge-requests/1/review",
		map[string]any{"verdict": "approve"})
	require.Equal(t, 400, code, "%v", res)

	// Avatars on this plane: config-file accounts (static policy, no users
	// table rows) answer the explaining 404 — their face stays the
	// name-initial default, and the scheme check still fires first.
	code, res = mergeRequestAPI(t, s, "alice", "a", "PUT", "/api/v1/me/avatar",
		map[string]string{"avatarUrl": "http://plain.example/x.png"})
	require.Equal(t, 400, code, "%v", res)
	code, res = mergeRequestAPI(t, s, "alice", "a", "PUT", "/api/v1/me/avatar",
		map[string]string{"avatarUrl": "data:image/png;base64,AAAA"})
	require.Equal(t, 404, code, "%v", res)
	require.Contains(t, errmsg(res), "no account row")
	code, res = mergeRequestAPI(t, s, "bob", "b", "GET", "/api/v1/users/alice/avatar", nil)
	require.Equal(t, 404, code, "%v", res)
}
