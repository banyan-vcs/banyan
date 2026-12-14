// rulesaway_test.go — T222 (docs/design/branch-protection.md §5, §7): a
// rule store that cannot be read refuses branch writes on every face. The
// git wire's gate and the JSON faces read a repository's rules at the
// write; on the gateway role they read them from the refs service. When
// they cannot be read — a refs service of an earlier release that serves
// no rule endpoints, one that cannot be reached — the answer is a refusal,
// never an empty set: an empty set protects nothing. The upgrade order the
// design documents rests on it.
package authz

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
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

var errRulesAway = errors.New("rules: the store is away")

// rulesAway is the metadata plane with its rule reads failing while away
// is set, the way a refs service that cannot be asked answers. Everything
// else is the memory store's, so only the enforcement points' reads fail.
type rulesAway struct {
	*meta.MemoryMetaStore
	away atomic.Bool
}

func (r *rulesAway) BranchRules(ctx context.Context, repo string) ([]meta.BranchRule, error) {
	if r.away.Load() {
		return nil, errRulesAway
	}
	return r.MemoryMetaStore.BranchRules(ctx, repo)
}

func (r *rulesAway) BranchRuleOf(ctx context.Context, repo string, anchor model.AnchorPath, branch string) (meta.BranchRule, bool, error) {
	if r.away.Load() {
		return meta.BranchRule{}, false, errRulesAway
	}
	return r.MemoryMetaStore.BranchRuleOf(ctx, repo, anchor, branch)
}

// newRulesAwayServer is newAuthServer's stack with the git wire and the
// JSON faces reading their rules through a plane whose reads fail. The
// policy and the object service keep the real store: the fault is the
// enforcement points' alone.
func newRulesAwayServer(t *testing.T) (*support.Server, *rulesAway) {
	t.Helper()
	plane := &rulesAway{MemoryMetaStore: meta.NewMemoryMetaStore()}
	plane.away.Store(true)
	policy := &auth.StaticPolicy{
		Users:     map[string]string{"alice": "a", "bob": "b", "admin": "x"},
		Admins:    []string{"admin"},
		RepoState: plane.MemoryMetaStore,
	}
	local := storage.NewLocalShardStore(support.TempDirQuiet(t))
	objects := storage.NewObjectService(plane.MemoryMetaStore, local, []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	mux := http.NewServeMux()
	gw := gitwire.NewServer(plane, objects, model.SHA1)
	gw.Auth = policy
	gw.Register(mux)
	api := support.NewAPI(plane, objects)
	api.Auth = policy
	api.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &support.Server{Server: srv}, plane
}

func TestRulesAwayRefuseTheWrites(t *testing.T) {
	support.NeedGit(t)
	s, plane := newRulesAwayServer(t)
	const repo = "away"
	url := func(user, pass string) string { return credURL(s, user, pass, "/r/away.git") }
	api := func(user, pass, path string, body any) (int, map[string]any) {
		t.Helper()
		return mergeRequestAPI(t, s, user, pass, http.MethodPost, path, body)
	}
	// push clones the repository as it stands, writes one commit on the
	// branch (creating it when fresh) and pushes it.
	push := func(user, pass, branch, text string, fresh bool) (string, error) {
		t.Helper()
		dir := support.CloneRepo(t, s, url(user, pass))
		if fresh {
			support.Git(t, dir, "checkout", "-q", "-b", branch)
		} else {
			support.Git(t, dir, "checkout", "-q", branch)
		}
		support.Write(t, filepath.Join(dir, "note.txt"), text+"\n")
		support.Git(t, dir, "add", "-A")
		support.Git(t, dir, "commit", "-qm", text)
		return support.GitTry(dir, "push", "-q", "origin", branch)
	}

	// Only the administrator opens the repository: the others cannot have
	// a first write judged while the rules are away.
	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "note.txt"), "seed\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", url("admin", "x"), "main")
	head := strings.TrimSpace(support.Git(t, src, "rev-parse", "HEAD"))

	// The git face: a direct push, a push onto a branch of one's own, by
	// the repository's owner as by a plain developer — all refused, and
	// the report line says why.
	out, err := push("alice", "a", "main", "alice writes main", false)
	require.Error(t, err, "the owner's push must bounce: %s", out)
	assert.Contains(t, out, "branch rules unavailable")
	out, err = push("bob", "b", "topic", "bob opens a branch", true)
	require.Error(t, err, "a branch of one's own is judged too: %s", out)
	assert.Contains(t, out, "branch rules unavailable")
	out, err = push("bob", "b", "main", "bob writes main", false)
	require.Error(t, err, "the developer's push must bounce: %s", out)
	assert.Contains(t, out, "branch rules unavailable")

	// The JSON faces: a commit and a ref update are refused the same way,
	// as errors — never as a write nobody judged.
	code, res := api("alice", "a", "/api/v1/commit",
		map[string]any{"repo": repo, "branch": "main", "base": head, "message": "api", "changes": []map[string]any{}})
	require.Equal(t, http.StatusInternalServerError, code, "%v", res)
	assert.Contains(t, errmsg(res), "the store is away")
	code, res = api("alice", "a", "/api/v1/refs",
		map[string]any{"repo": repo, "name": "refs/heads/topic", "old": "", "new": head})
	require.Equal(t, http.StatusInternalServerError, code, "%v", res)
	assert.Contains(t, errmsg(res), "the store is away")

	// Nothing landed: main stands where the administrator left it, and no
	// other branch is there.
	assert.Equal(t, head+"\trefs/heads/main\n", support.Git(t, "", "ls-remote", "--heads", url("alice", "a")))

	// The administrator stands above the rules on the git face. The JSON
	// faces ask the rules before they ask who is calling, so they answer
	// the error to the administrator too — closed both ways, and pinned
	// as it stands.
	out, err = push("admin", "x", "main", "admin writes main", false)
	require.NoError(t, err, "%s", out)
	code, res = api("admin", "x", "/api/v1/refs",
		map[string]any{"repo": repo, "name": "refs/heads/staff", "old": "", "new": head})
	require.Equal(t, http.StatusInternalServerError, code, "%v", res)
	assert.Contains(t, errmsg(res), "the store is away")

	// The store answers again: the writes that were refused go through,
	// judged against a repository that keeps no rule.
	plane.away.Store(false)
	remoteHead := func(ref string) string {
		t.Helper()
		return strings.Fields(support.Git(t, "", "ls-remote", url("alice", "a"), ref))[0]
	}
	main := remoteHead("refs/heads/main")
	code, res = api("alice", "a", "/api/v1/commit",
		map[string]any{"repo": repo, "branch": "main", "base": main, "message": "api", "changes": []map[string]any{}})
	require.Equal(t, http.StatusOK, code, "%v", res)
	code, res = api("alice", "a", "/api/v1/refs",
		map[string]any{"repo": repo, "name": "refs/heads/topic", "old": "", "new": remoteHead("refs/heads/main")})
	require.Equal(t, http.StatusOK, code, "%v", res)
	out, err = push("bob", "b", "topic", "bob writes topic", false)
	require.NoError(t, err, "%s", out)
}
