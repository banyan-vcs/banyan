// forcerule_test.go — T165 (docs/design/branch-protection.md §4, the
// force_push row): a rewind of a root branch is pure ancestry — the
// advertised tip is not an ancestor of the new head — and the rule on the
// timeline judges it. Without the rule's leave the rewind is refused with a
// message that says so; with it — or above it, for a service administrator
// — the rewind lands and the woven view follows the new history instead of
// keeping the commits it dropped. A branch without a rule takes the rewind
// as it always did. On the API a rewrite or a deletion of a ruled branch
// asks the force of an administrator too.
//
// T166 (§3) is here as well: on a directory's timeline the rewind goes to
// the rule on the timeline's chain.
package authz

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// rootTip answers the tip a fresh client sees for the branch.
func rootTip(t *testing.T, cloneURL, branch string) string {
	t.Helper()
	return strings.Fields(support.Git(t, "", "ls-remote", cloneURL, "refs/heads/"+branch))[0]
}

// rewindTo force-pushes the clone's branch back to commit, the way a client
// that reset --hard and pushed --force does: the wire carries old=advertised
// tip either way.
func rewindTo(t *testing.T, dir, commit string) (string, error) {
	t.Helper()
	support.Git(t, dir, "fetch", "-q", "origin")
	support.Git(t, dir, "checkout", "-q", "-B", "main", "origin/main")
	support.Git(t, dir, "reset", "-q", "--hard", commit)
	return support.GitTry(dir, "push", "--force", "origin", "main")
}

func TestForcePushUnderARuleOnGit(t *testing.T) {
	support.NeedGit(t)
	s, ms := newRuleServer(t)
	const repo = "rewind"
	url := func(user, pass string) string { return credURL(s, user, pass, "/r/rewind.git") }
	owner, dev, admin := url("alice", "a"), url("bob", "b"), url("admin", "x")
	api := func(user, pass, method, path string, body any) (int, map[string]any) {
		t.Helper()
		return mergeRequestAPI(t, s, user, pass, method, path, body)
	}
	rootReads := func(label string, want string) {
		t.Helper()
		fresh := support.CloneRepo(t, s, url("alice", "a"))
		assert.Equal(t, want, support.ReadFile(t, filepath.Join(fresh, "README.md")), label)
		assert.Equal(t, "a\nlib moves", support.ReadFile(t, filepath.Join(fresh, "lib", "a.txt")),
			label+": the directory timeline is not the root's to rewind")
		support.FsckClean(t, fresh)
	}
	pushReadme := func(cloneURL, text string) string {
		t.Helper()
		dir := support.CloneRepo(t, s, cloneURL)
		support.Write(t, filepath.Join(dir, "README.md"), text+"\n")
		support.Git(t, dir, "add", "-A")
		support.Git(t, dir, "commit", "-qm", text)
		support.Git(t, dir, "push", "-q", "origin", "main")
		return rootTip(t, cloneURL, "main")
	}

	// The repository: a seed, a directory commit of its own, then two root
	// commits. Alice's first push opened it; she is its owner.
	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "v1\n")
	support.Write(t, filepath.Join(src, "lib", "a.txt"), "a\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", owner, "main")
	lib := support.CloneRepo(t, s, treeCred(s, "alice", "a", repo, "lib"))
	support.AppendLine(t, filepath.Join(lib, "a.txt"), "lib moves")
	support.Git(t, lib, "commit", "-qam", "lib moves")
	support.Git(t, lib, "push", "-q", "origin", "main")
	tipV1 := rootTip(t, owner, "main")
	pushReadme(owner, "v2")
	pushReadme(owner, "v3")

	// The default rule leaves force push closed: not even the owner rewinds.
	code, res := api("alice", "a", http.MethodPut, "/api/v1/repos/rewind/branch-rules/main",
		map[string]any{"level": "protected", "approvals": 1})
	require.Equal(t, 200, code, "%v", res)
	for _, who := range []string{dev, owner} {
		out, err := rewindTo(t, support.CloneRepo(t, s, who), tipV1)
		require.Error(t, err, "%s must not rewind a branch whose rule keeps force push closed: %s", who, out)
		if who == owner {
			require.Contains(t, out, "non-fast-forward: update would rewind the timeline", out)
		}
	}
	rootReads("refused", "v3\n")

	// A service administrator stands above the rule: the rewind lands, and
	// the view follows it — the dropped commits leave the history, the
	// directory timeline stays.
	out, err := rewindTo(t, support.CloneRepo(t, s, admin), tipV1)
	require.NoError(t, err, "the administrator's rewind lands: %s", out)
	rootReads("rewound by the administrator", "v1\n")
	log := support.Git(t, support.CloneRepo(t, s, owner), "log", "--format=%s")
	assert.NotContains(t, log, "v2", "the dropped commits leave the view")
	assert.NotContains(t, log, "v3", "the dropped commits leave the view")

	// Collaboration continues on the rebuilt history.
	tipV4 := pushReadme(owner, "v4")

	// The rule's own leave: with force_push on, the owner rewinds and the
	// view follows; a developer still cannot push the branch at all.
	require.NoError(t, ms.PutBranchRule(t.Context(), meta.BranchRule{
		Repo: repo, Branch: "main", DirectPush: meta.RuleOwner, Delete: meta.RuleNone, ForcePush: true, Approvals: 1}))
	pushReadme(owner, "v5")
	out, err = rewindTo(t, support.CloneRepo(t, s, dev), tipV4)
	require.Error(t, err, "a developer pushes a protected branch not at all: %s", out)
	require.Contains(t, out, "protected branch: open a merge request")
	out, err = rewindTo(t, support.CloneRepo(t, s, owner), tipV4)
	require.NoError(t, err, "the rule allows the owner's rewind: %s", out)
	rootReads("rewound under the rule's leave", "v4\n")

	// Without a rule the rewind lands as it always did. Whether the view
	// follows is then the weave's own affair — T43 pinned the plain
	// sequence as monotonic, and this one has rebuilt views behind it — so
	// the landing and the directory timeline are what is asserted.
	code, res = api("alice", "a", http.MethodDelete, "/api/v1/repos/rewind/branch-rules/main", nil)
	require.Equal(t, 200, code, "%v", res)
	pushReadme(owner, "v6")
	out, err = rewindTo(t, support.CloneRepo(t, s, owner), tipV4)
	require.NoError(t, err, "a branch without a rule takes a force push: %s", out)
	fresh := support.CloneRepo(t, s, url("alice", "a"))
	assert.Equal(t, "a\nlib moves", support.ReadFile(t, filepath.Join(fresh, "lib", "a.txt")))
	support.FsckClean(t, fresh)
}

func TestForcePushUnderARuleOnTheAPI(t *testing.T) {
	support.NeedGit(t)
	s, ms := newRuleServer(t)
	const repo = "api"
	url := func(user, pass string) string { return credURL(s, user, pass, "/r/api.git") }
	owner := url("alice", "a")
	api := func(user, pass, method, path string, body any) (int, map[string]any) {
		t.Helper()
		return mergeRequestAPI(t, s, user, pass, method, path, body)
	}
	move := func(user, pass, name, old, newHead string, force bool) (int, map[string]any) {
		t.Helper()
		body := map[string]any{"repo": repo, "name": name, "old": old, "new": newHead}
		if force {
			body["force"] = true
		}
		return api(user, pass, http.MethodPost, "/api/v1/refs", body)
	}

	// The same shape as over git: a seed, a directory commit, two root
	// commits; the advertised tips are what a client would name.
	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "v1\n")
	support.Write(t, filepath.Join(src, "lib", "a.txt"), "a\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", owner, "main")
	lib := support.CloneRepo(t, s, treeCred(s, "alice", "a", repo, "lib"))
	support.AppendLine(t, filepath.Join(lib, "a.txt"), "lib moves")
	support.Git(t, lib, "commit", "-qam", "lib moves")
	support.Git(t, lib, "push", "-q", "origin", "main")
	root := support.CloneRepo(t, s, owner)
	tip := func() string { return rootTip(t, owner, "main") }
	tip()
	support.Write(t, filepath.Join(root, "README.md"), "v2\n")
	support.Git(t, root, "commit", "-qam", "v2")
	support.Git(t, root, "push", "-q", "origin", "main")
	tipV2 := tip()
	support.Write(t, filepath.Join(root, "README.md"), "v3\n")
	support.Git(t, root, "commit", "-qam", "v3")
	support.Git(t, root, "push", "-q", "origin", "main")
	tipV3 := tip()

	// The default rule: nobody rewinds — a developer cannot push the branch
	// at all, and the owner, who can, cannot rewind it.
	code, res := api("alice", "a", http.MethodPut, "/api/v1/repos/api/branch-rules/main",
		map[string]any{"level": "protected", "approvals": 1})
	require.Equal(t, 200, code, "%v", res)
	code, res = move("bob", "b", "refs/heads/main", tipV3, tipV2, true)
	require.Equal(t, 403, code, "a developer: %v", res)
	require.Contains(t, errmsg(res), "protected branch: open a merge request")
	code, res = move("alice", "a", "refs/heads/main", tipV3, tipV2, true)
	require.Equal(t, 403, code, "the owner: %v", res)
	require.Contains(t, errmsg(res), "non-fast-forward: update would rewind the timeline")

	// An administrator is above the rule and still asked to say force; said,
	// the rewind lands and the view follows it.
	code, res = move("admin", "x", "refs/heads/main", tipV3, tipV2, false)
	require.Equal(t, http.StatusBadRequest, code, "%v", res)
	require.Equal(t, "FORCE_REQUIRED", res["error"].(map[string]any)["code"], "%v", res)
	require.Contains(t, errmsg(res), "branch rule")
	code, res = move("admin", "x", "refs/heads/main", tipV3, tipV2, true)
	require.Equal(t, 200, code, "%v", res)
	fresh := support.CloneRepo(t, s, owner)
	assert.Equal(t, "v2\n", support.ReadFile(t, filepath.Join(fresh, "README.md")), "the view followed the rewind")
	log := support.Git(t, fresh, "log", "--format=%s")
	assert.NotContains(t, log, "v3", "the dropped commit left the view")
	assert.Equal(t, "a\nlib moves", support.ReadFile(t, filepath.Join(fresh, "lib", "a.txt")))
	support.FsckClean(t, fresh)

	// A deletion of a ruled branch asks the force the same way.
	code, res = move("bob", "b", "refs/heads/open", "", tipV2, false)
	require.Equal(t, 200, code, "a developer opens an ordinary branch: %v", res)
	code, res = api("alice", "a", http.MethodPut, "/api/v1/repos/api/branch-rules/open",
		map[string]any{"level": "protected", "approvals": 1})
	require.Equal(t, 200, code, "%v", res)
	code, res = move("admin", "x", "refs/heads/open", tipV2, "", false)
	require.Equal(t, http.StatusBadRequest, code, "%v", res)
	require.Equal(t, "FORCE_REQUIRED", res["error"].(map[string]any)["code"], "%v", res)
	code, res = move("admin", "x", "refs/heads/open", tipV2, "", true)
	require.Equal(t, 200, code, "%v", res)

	// A branch without a rule asks nothing extra.
	code, res = move("bob", "b", "refs/heads/free", "", tipV2, false)
	require.Equal(t, 200, code, "%v", res)
	code, res = move("bob", "b", "refs/heads/free", tipV2, tipV3, false)
	require.Equal(t, 200, code, "an advance: %v", res)
	code, res = move("admin", "x", "refs/heads/free", tipV3, tipV2, false)
	require.Equal(t, 200, code, "a rewind of an unruled branch needs no force: %v", res)

	// The rule's own leave still names the operation: the owner may rewrite
	// under force_push, and says force like everybody.
	code, res = move("bob", "b", "refs/heads/permissive", "", tipV2, false)
	require.Equal(t, 200, code, "%v", res)
	code, res = move("bob", "b", "refs/heads/permissive", tipV2, tipV3, false)
	require.Equal(t, 200, code, "%v", res)
	require.NoError(t, ms.PutBranchRule(t.Context(), meta.BranchRule{
		Repo: repo, Branch: "permissive", DirectPush: meta.RuleOwner, Delete: meta.RuleNone, ForcePush: true, Approvals: 1}))
	code, res = move("alice", "a", "refs/heads/permissive", tipV3, tipV2, false)
	require.Equal(t, http.StatusBadRequest, code, "the owner says force too: %v", res)
	require.Equal(t, "FORCE_REQUIRED", res["error"].(map[string]any)["code"], "%v", res)
	code, res = move("alice", "a", "refs/heads/permissive", tipV3, tipV2, true)
	require.Equal(t, 200, code, "%v", res)
}

// TestSubtreeRewindUnderARule — T166: on a directory's timeline the rewind
// guard stays the content-forward one, but who gets past it goes to the rule
// on the timeline's chain. Without a rule the repository's force-push switch
// decides as it always did (T44); with one the rule decides alone — its
// force_push, or an administrator's standing — and the switch is not asked,
// open or closed. Both directory workflow modes end in the same write, so
// the test runs on each; the root's rule reaches down the chain and is not
// loosened from below.
func TestSubtreeRewindUnderARule(t *testing.T) {
	support.NeedGit(t)
	for _, converge := range []bool{false, true} {
		t.Run(fmt.Sprintf("converge=%v", converge), func(t *testing.T) {
			s, ms := newRuleServerMode(t, converge)
			const repo = "treewind"
			const lib = model.AnchorPath("/lib")
			url := func(user, pass string) string { return credURL(s, user, pass, "/r/treewind.git") }
			tree := func(user, pass string) string { return treeCred(s, user, pass, repo, "lib") }
			api := func(user, pass, method, path string, body any) (int, map[string]any) {
				t.Helper()
				return mergeRequestAPI(t, s, user, pass, method, path, body)
			}

			// A seed with a directory in it; Alice's push opened the
			// repository, she is its owner. Three commits land on the
			// directory's own timeline.
			src := t.TempDir()
			support.Git(t, src, "init", "-q", "-b", "main", ".")
			support.Write(t, filepath.Join(src, "README.md"), "treewind\n")
			support.Write(t, filepath.Join(src, "lib", "a.txt"), "a\n")
			support.Git(t, src, "add", "-A")
			support.Git(t, src, "commit", "-qm", "seed")
			support.Git(t, src, "push", "-q", url("alice", "a"), "main")
			tip := func() string { return rootTip(t, tree("alice", "a"), "main") }
			work := support.CloneRepo(t, s, tree("alice", "a"))
			advance := func(text string) string {
				t.Helper()
				support.Git(t, work, "fetch", "-q", "origin")
				support.Git(t, work, "checkout", "-q", "-B", "main", "origin/main")
				support.Write(t, filepath.Join(work, "a.txt"), text+"\n")
				support.Git(t, work, "add", "-A")
				support.Git(t, work, "commit", "-qam", text)
				support.Git(t, work, "push", "-q", "origin", "main")
				return tip()
			}
			v1 := advance("v1")
			advance("v2")
			advance("v3")

			// rewind resets a fresh clone to commit and force-pushes: the
			// wire carries old=advertised tip either way (T43).
			rewind := func(user, pass, commit string) (string, error) {
				t.Helper()
				dir := support.CloneRepo(t, s, tree(user, pass))
				support.Git(t, dir, "reset", "-q", "--hard", commit)
				return support.GitTry(dir, "push", "--force", "origin", "main")
			}
			// reads checks what a fresh clone sees on both faces: the
			// directory's, and the root's that is woven from it.
			reads := func(label, want string) {
				t.Helper()
				fresh := support.CloneRepo(t, s, tree("alice", "a"))
				assert.Equal(t, want, support.ReadFile(t, filepath.Join(fresh, "a.txt")), label)
				support.FsckClean(t, fresh)
				root := support.CloneRepo(t, s, url("alice", "a"))
				assert.Equal(t, want, support.ReadFile(t, filepath.Join(root, "lib", "a.txt")), label+", in the root's view")
				support.FsckClean(t, root)
			}
			setSwitch := func(on bool) {
				t.Helper()
				code, res := api("admin", "x", http.MethodPut, "/api/v1/repos/treewind/force-push",
					map[string]any{"enabled": on})
				require.Equal(t, 200, code, "%v", res)
			}
			// rule sets the directory's rule from the owner's circle, with
			// force push as asked. The store takes the anchor.
			rule := func(force bool) {
				t.Helper()
				require.NoError(t, ms.PutBranchRule(t.Context(), meta.BranchRule{
					Repo: repo, Anchor: lib, Branch: "main", DirectPush: meta.RuleOwner, Delete: meta.RuleNone,
					ForcePush: force, Approvals: 1}))
			}
			const blocked = "non-fast-forward: update would rewind the timeline"

			// No rule: the switch is the whole question, and it is off.
			out, err := rewind("alice", "a", v1)
			require.Error(t, err, "the content guard: %s", out)
			require.Contains(t, out, blocked)
			reads("refused", "v3\n")

			// A rule takes the question away from the switch: open, the
			// switch no longer lets the owner past a rule that keeps force
			// push closed.
			setSwitch(true)
			rule(false)
			out, err = rewind("alice", "a", v1)
			require.Error(t, err, "a rule that keeps force push closed is not the switch's to open: %s", out)
			require.Contains(t, out, blocked)
			reads("refused under the rule", "v3\n")

			// The rule's own leave needs no switch: with force push on the
			// owner rewinds, and both views follow — the directory's and the
			// root's woven from it.
			setSwitch(false)
			rule(true)
			out, err = rewind("alice", "a", v1)
			require.NoError(t, err, "the rule allows the owner's rewind: %s", out)
			reads("rewound under the rule's leave", "v1\n")

			// A developer is outside the push row altogether, rewind or
			// not.
			advance("v4")
			out, err = rewind("bob", "b", v1)
			require.Error(t, err, "a developer pushes a protected branch not at all: %s", out)
			require.Contains(t, out, "protected branch: open a merge request")

			// An administrator stands above the rule — with force push
			// closed on it, and the switch closed with it.
			rule(false)
			out, err = rewind("admin", "x", v1)
			require.NoError(t, err, "the administrator's rewind lands: %s", out)
			reads("rewound by the administrator", "v1\n")

			// The root's rule reaches down and is not loosened from below:
			// the root keeps force push closed on its main, the directory
			// opens it on its own, and the chain keeps the root's no.
			advance("v5")
			code, res := api("admin", "x", http.MethodPut, "/api/v1/repos/treewind/branch-rules/main",
				map[string]any{"level": "protected", "approvals": 1})
			require.Equal(t, 200, code, "%v", res)
			rule(true)
			out, err = rewind("alice", "a", v1)
			require.Error(t, err, "the root's no outranks the directory's yes: %s", out)
			require.Contains(t, out, blocked)
			reads("refused by the chain", "v5\n")
			code, res = api("admin", "x", http.MethodDelete, "/api/v1/repos/treewind/branch-rules/main", nil)
			require.Equal(t, 200, code, "%v", res)

			// With the rules gone the switch is the question again.
			require.NoError(t, ms.DeleteBranchRule(t.Context(), repo, lib, "main"))
			out, err = rewind("alice", "a", v1)
			require.Error(t, err, "no rule and the switch off: %s", out)
			require.Contains(t, out, blocked)
			setSwitch(true)
			out, err = rewind("alice", "a", v1)
			require.NoError(t, err, "no rule and the switch on: %s", out)
			reads("rewound under the switch", "v1\n")
		})
	}
}
