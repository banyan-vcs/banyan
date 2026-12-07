// branchrule_test.go — the branch rules on the dev plane (T164,
// docs/design/branch-protection.md §4): there is no identity, so everybody
// is a developer — the posture merge-request-only always had, now for every
// rule. A default rule closes the branch to direct writes and to deletion,
// and the default branch keeps its own guard with or without a rule.
package basic

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
)

func TestBranchRuleOnTheDevPlane(t *testing.T) {
	support.NeedGit(t)
	s := support.NewServer(t)
	repo := s.RepoURL("plain")

	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "f.txt"), "base\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", repo, "main")
	support.Git(t, src, "branch", "stage")
	support.Git(t, src, "push", "-q", repo, "stage")

	// The default rule — the owner pushes, nobody deletes — against writers
	// who are all developers.
	code, res := apiCall(t, s, http.MethodPut, "/api/v1/repos/plain/branch-rules/stage",
		map[string]any{"level": "protected"})
	require.Equal(t, 200, code, "%v", res)
	support.Git(t, src, "checkout", "-q", "stage")
	support.Write(t, filepath.Join(src, "stage.txt"), "x\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "stage moves")
	out, err := support.GitTry(src, "push", repo, "stage")
	require.Error(t, err, "the direct push must bounce: %s", out)
	require.Contains(t, out, "protected branch: open a merge request")
	out, err = support.GitTry(src, "push", repo, ":stage")
	require.Error(t, err, "the deletion must bounce: %s", out)
	require.Contains(t, out, "protected branch: deletion is blocked")

	// The commit API and the ref CAS ask the same question.
	code, res = apiCall(t, s, http.MethodPost, "/api/v1/commit",
		map[string]any{"repo": "plain", "branch": "stage", "message": "api", "changes": []map[string]any{}})
	require.Equal(t, 403, code, "%v", res)
	require.Contains(t, res["error"].(map[string]any)["message"], "protected branch: open a merge request")
	head := strings.TrimSpace(support.Git(t, src, "rev-parse", "stage"))
	code, res = apiCall(t, s, http.MethodPost, "/api/v1/refs",
		map[string]any{"repo": "plain", "name": "refs/heads/stage", "old": head, "new": ""})
	require.Equal(t, 403, code, "%v", res)
	require.Contains(t, res["error"].(map[string]any)["message"], "protected branch: deletion is blocked")

	// The default branch keeps its own guard, rule or no rule: over git
	// nobody deletes it, and on the API the deletion is the force's to allow.
	out, err = support.GitTry(src, "push", repo, ":main")
	require.Error(t, err, "the default branch must bounce: %s", out)
	require.Contains(t, out, "the default branch is not deleted over git: use banyan branch delete --force")
	mainHead := strings.TrimSpace(support.Git(t, src, "rev-parse", "main"))
	code, res = apiCall(t, s, http.MethodPost, "/api/v1/refs",
		map[string]any{"repo": "plain", "name": "refs/heads/main", "old": mainHead, "new": ""})
	require.Equal(t, http.StatusBadRequest, code, "%v", res)
	require.Equal(t, "FORCE_REQUIRED", res["error"].(map[string]any)["code"])

	// Without a rule a branch is as it was: pushed and deleted freely.
	support.Git(t, src, "checkout", "-q", "main")
	support.Write(t, filepath.Join(src, "f.txt"), "base, moved\n")
	support.Git(t, src, "commit", "-qam", "main moves")
	support.Git(t, src, "push", "-q", repo, "main")
	code, res = apiCall(t, s, http.MethodDelete, "/api/v1/repos/plain/branch-rules/stage", nil)
	require.Equal(t, 200, code, "%v", res)
	support.Git(t, src, "push", "-q", repo, ":stage")
}
