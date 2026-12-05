// Goal: the protected-branch rule's first-push exception (docs/gateway/authorization.md
// §2b) end to end — an empty repository takes its first commit to its
// default branch from a developer, over the git wire, over the commit API
// and through the first-push auto-create alike, and is admin-only from that
// commit on (T152).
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

// apiCommit uploads one blob and commits it to the repository's default
// branch, answering the commit endpoint's status code.
func apiCommit(t *testing.T, s *support.Server, user, pass, repo, path, content, message string) int {
	t.Helper()
	blob := string(model.ObjectOID(model.BlobType, []byte(content), model.SHA1))
	code, res := mergeRequestAPI(t, s, user, pass, "POST", "/api/v1/objects/content",
		map[string]any{"repo": repo, "objects": []map[string]any{{"oid": blob, "type": "blob", "data": []byte(content)}}})
	require.Equal(t, http.StatusOK, code, "blob upload: %v", res)
	code, res = mergeRequestAPI(t, s, user, pass, "POST", "/api/v1/commit",
		map[string]any{"repo": repo, "base": "", "message": message,
			"changes": []map[string]any{{"path": path, "blob": blob}}})
	return code
}

func TestProtectedBranchFirstPush(t *testing.T) {
	support.NeedGit(t)
	s, _ := newAuthServer(t)
	alice := func(p string) string { return credURL(s, "alice", "a", p) }
	admin := func(p string) string { return credURL(s, "admin", "x", p) }

	// A developer creates a repository and makes its first commit on the
	// protected main.
	code, res := mergeRequestAPI(t, s, "alice", "a", "POST", "/api/v1/repos", map[string]string{"name": "t152"})
	require.Equal(t, http.StatusOK, code, "%v", res)
	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "first\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "first")
	support.Git(t, src, "push", "-q", alice("/r/t152.git"), "main")

	// From that commit on main is admin-only: the developer's second push
	// bounces, the administrator's lands.
	support.AppendLine(t, filepath.Join(src, "README.md"), "second\n")
	support.Git(t, src, "commit", "-qam", "second")
	out, err := support.GitTry(src, "push", "-q", alice("/r/t152.git"), "main")
	require.Error(t, err, "首笔之后保护分支仅 admin:\n%s", out)
	support.Git(t, src, "push", "-q", admin("/r/t152.git"), "main")
	fresh := support.CloneRepo(t, s, alice("/r/t152.git"))
	assert.Equal(t, "first\nsecond\n", support.ReadFile(t, filepath.Join(fresh, "README.md")))

	// The commit API is the same gate: a developer creates a repository and
	// makes its first commit, and not the second one.
	code, _ = mergeRequestAPI(t, s, "bob", "b", "POST", "/api/v1/repos", map[string]string{"name": "t152api"})
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, http.StatusOK, apiCommit(t, s, "bob", "b", "t152api", "a.txt", "a\n", "first"))
	assert.Equal(t, http.StatusForbidden,
		apiCommit(t, s, "bob", "b", "t152api", "a.txt", "b\n", "second"), "首笔之后 commit API 同样仅 admin")

	// A first push to a name that does not exist yet auto-creates the
	// repository, and that push is the repository's first commit.
	other := t.TempDir()
	support.Git(t, other, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(other, "b.txt"), "born by push\n")
	support.Git(t, other, "add", "-A")
	support.Git(t, other, "commit", "-qm", "born")
	support.Git(t, other, "push", "-q", credURL(s, "bob", "b", "/r/t152auto.git"), "main")
	ls := support.Git(t, "", "ls-remote", "--heads", alice("/r/t152auto.git"))
	assert.Contains(t, ls, "refs/heads/main", "首推自动建仓的那一笔就是首笔提交")
	support.AppendLine(t, filepath.Join(other, "b.txt"), "more\n")
	support.Git(t, other, "commit", "-qam", "more")
	out, err = support.GitTry(other, "push", "-q", credURL(s, "bob", "b", "/r/t152auto.git"), "main")
	require.Error(t, err, "自动建仓的仓首笔之后同样仅 admin:\n%s", out)
}
