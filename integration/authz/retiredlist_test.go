// Goal: the deployment-level protected-branch list is retired
// (docs/design/branch-protection.md §7) end to end. No branch name protects
// anything at the policy layer, so an empty repository takes its first
// commit from any admitted writer and the same writer's next commit lands
// too — over the git wire, over the commit API and through the first-push
// auto-create alike; a branch is protected by its rule alone (T169).
package authz

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/model"
)

// apiCommit uploads one blob and commits it to the repository's default
// branch on top of base, answering the commit endpoint's status code.
func apiCommit(t *testing.T, s *support.Server, user, pass, repo, base, path, content, message string) int {
	t.Helper()
	blob := string(model.ObjectOID(model.BlobType, []byte(content), model.SHA1))
	code, res := mergeRequestAPI(t, s, user, pass, "POST", "/api/v1/objects/content",
		map[string]any{"repo": repo, "objects": []map[string]any{{"oid": blob, "type": "blob", "data": []byte(content)}}})
	require.Equal(t, http.StatusOK, code, "blob upload: %v", res)
	code, res = mergeRequestAPI(t, s, user, pass, "POST", "/api/v1/commit",
		map[string]any{"repo": repo, "base": base, "message": message,
			"changes": []map[string]any{{"path": path, "blob": blob}}})
	return code
}

func TestNoBranchNameIsProtected(t *testing.T) {
	support.NeedGit(t)
	s, _, ms := newAuthServerMeta(t)
	alice := func(p string) string { return credURL(s, "alice", "a", p) }
	bob := func(p string) string { return credURL(s, "bob", "b", p) }
	admin := func(p string) string { return credURL(s, "admin", "x", p) }

	// A developer creates a repository and pushes to main twice: the name
	// closes nothing, before the first commit or after it.
	code, res := mergeRequestAPI(t, s, "alice", "a", "POST", "/api/v1/repos", map[string]string{"name": "t169"})
	require.Equal(t, http.StatusOK, code, "%v", res)
	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "first\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "first")
	support.Git(t, src, "push", "-q", alice("/r/t169.git"), "main")
	support.AppendLine(t, filepath.Join(src, "README.md"), "second\n")
	support.Git(t, src, "commit", "-qam", "second")
	support.Git(t, src, "push", "-q", alice("/r/t169.git"), "main")
	// A second developer — the repository's owner is alice, and bob is no
	// administrator — lands a third commit.
	home := support.CloneRepo(t, s, bob("/r/t169.git"))
	support.AppendLine(t, filepath.Join(home, "README.md"), "third\n")
	support.Git(t, home, "commit", "-qam", "third")
	support.Git(t, home, "push", "-q", "origin", "main")
	fresh := support.CloneRepo(t, s, alice("/r/t169.git"))
	assert.Equal(t, "first\nsecond\nthird\n", support.ReadFile(t, filepath.Join(fresh, "README.md")))

	// The commit API is the same: a developer creates a repository and
	// commits to main twice, the second on the head the first left.
	code, _ = mergeRequestAPI(t, s, "bob", "b", "POST", "/api/v1/repos", map[string]string{"name": "t169api"})
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, http.StatusOK, apiCommit(t, s, "bob", "b", "t169api", "", "a.txt", "a\n", "first"))
	head := strings.Fields(support.Git(t, "", "ls-remote", bob("/r/t169api.git"), "refs/heads/main"))[0]
	assert.Equal(t, http.StatusOK, apiCommit(t, s, "bob", "b", "t169api", head, "a.txt", "b\n", "second"))

	// A first push to a name that does not exist yet auto-creates the
	// repository, and the repository's next push is its first one's equal.
	other := t.TempDir()
	support.Git(t, other, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(other, "b.txt"), "born by push\n")
	support.Git(t, other, "add", "-A")
	support.Git(t, other, "commit", "-qm", "born")
	support.Git(t, other, "push", "-q", bob("/r/t169auto.git"), "main")
	ls := support.Git(t, "", "ls-remote", "--heads", alice("/r/t169auto.git"))
	assert.Contains(t, ls, "refs/heads/main", "首推自动建仓的那一笔就是首笔提交")
	support.AppendLine(t, filepath.Join(other, "b.txt"), "more\n")
	support.Git(t, other, "commit", "-qam", "more")
	support.Git(t, other, "push", "-q", bob("/r/t169auto.git"), "main")

	// The upgrade leaves no gap: the owner puts the rule on main first, and
	// from then on the rule is what closes the branch — the developer's push
	// and commit bounce with the rule's sentence, the owner's push lands.
	code, res = mergeRequestAPI(t, s, "alice", "a", "PUT", "/api/v1/repos/t169/branch-rules/main",
		map[string]any{"level": "protected"})
	require.Equal(t, http.StatusOK, code, "%v", res)
	rule, has, err := ms.BranchRuleOf(t.Context(), "t169", model.RootAnchor, "main")
	require.NoError(t, err)
	require.True(t, has, "the rule is the record now")
	assert.Equal(t, "owner", rule.DirectPush)
	support.AppendLine(t, filepath.Join(home, "README.md"), "fourth\n")
	support.Git(t, home, "commit", "-qam", "fourth")
	out, err := support.GitTry(home, "push", "-q", "origin", "main")
	require.Error(t, err, "规则才是保护:\n%s", out)
	assert.Contains(t, out, "protected branch: open a merge request")
	code, res = mergeRequestAPI(t, s, "bob", "b", "POST", "/api/v1/commit",
		map[string]any{"repo": "t169", "branch": "main", "base": "", "message": "by the api", "changes": []map[string]any{}})
	require.Equal(t, http.StatusForbidden, code, "%v", res)
	assert.Contains(t, errmsg(res), "protected branch: open a merge request")
	support.AppendLine(t, filepath.Join(fresh, "README.md"), "fifth\n")
	support.Git(t, fresh, "commit", "-qam", "fifth")
	support.Git(t, fresh, "push", "-q", "origin", "main")
	support.AppendLine(t, filepath.Join(fresh, "README.md"), "sixth\n")
	support.Git(t, fresh, "commit", "-qam", "sixth")
	support.Git(t, fresh, "push", "-q", admin("/r/t169.git"), "main")
	last := support.CloneRepo(t, s, alice("/r/t169.git"))
	assert.Equal(t, "first\nsecond\nthird\nfifth\nsixth\n", support.ReadFile(t, filepath.Join(last, "README.md")))
}
