// tipaway_test.go — T245 (docs/design/branch-protection.md §4): a tip that
// cannot be read refuses the write on a ruled branch. The ancestry test that
// tells a rewind from a fast-forward reads the advertised tip; a failed read
// used to answer "not a rewind" — the one answer a rule must never give on a
// guess. Both faces refuse now, and the write lands once the tip reads again.
package authz

import (
	"context"
	"errors"
	"fmt"
	"io"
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

var errTipsAway = errors.New("tips: the store is away")

// tipsAway is the metadata plane with its timeline tips failing while away
// is set. Everything else is the memory store's, so only the reads of the
// advertised head fail — the rules themselves still read.
type tipsAway struct {
	*meta.MemoryMetaStore
	away atomic.Bool
}

func (r *tipsAway) ListTimelineTips(ctx context.Context, repo string) ([]model.TimelineTip, error) {
	if r.away.Load() {
		return nil, errTipsAway
	}
	return r.MemoryMetaStore.ListTimelineTips(ctx, repo)
}

// rawReceive posts one ref update with no pack section: the objects are on
// the server already. It answers the report-status body.
func rawReceive(t *testing.T, rawurl, old, newOID, ref string) string {
	t.Helper()
	line := fmt.Sprintf("%s %s %s\x00report-status", old, newOID, ref)
	cmd := fmt.Sprintf("%04x", len(line)+4) + line + "0000"
	req, err := http.NewRequest(http.MethodPost, rawurl+"/git-receive-pack", strings.NewReader(cmd))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-git-receive-pack-request")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(body)
}

func TestATipThatCannotBeReadRefusesTheWrite(t *testing.T) {
	support.NeedGit(t)
	plane := &tipsAway{MemoryMetaStore: meta.NewMemoryMetaStore()}
	policy := &auth.StaticPolicy{
		Users:     map[string]string{"alice": "a", "admin": "x"},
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
	s := &support.Server{Server: srv}
	const repo = "tips"
	adminURL := func() string { return credURL(s, "admin", "x", "/r/tips.git") }

	// main at one commit; the objects of a child commit are on the server
	// too, put there by a branch that is gone — main has not moved.
	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "note.txt"), "one\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "one")
	support.Git(t, src, "push", "-q", adminURL(), "main")
	head := strings.TrimSpace(support.Git(t, src, "rev-parse", "HEAD"))
	support.Write(t, filepath.Join(src, "note.txt"), "two\n")
	support.Git(t, src, "commit", "-qam", "two")
	next := strings.TrimSpace(support.Git(t, src, "rev-parse", "HEAD"))
	support.Git(t, src, "push", "-q", adminURL(), next+":refs/heads/upload")
	support.Git(t, src, "push", "-q", adminURL(), ":refs/heads/upload")

	// A rule on main: from here the ancestry test is asked of every write.
	code, res := mergeRequestAPI(t, s, "admin", "x", http.MethodPut, "/api/v1/repos/tips/branch-rules/main", map[string]any{})
	require.Equal(t, http.StatusOK, code, "%v", res)

	// The advertised tip cannot be read: a fast-forward is refused on the
	// git face and errors on the JSON face, and main stands still.
	plane.away.Store(true)
	report := rawReceive(t, adminURL(), head, next, "refs/heads/main")
	assert.Contains(t, report, "ng refs/heads/main", "the git face refuses: %s", report)
	assert.Contains(t, report, "branch tip unavailable", "%s", report)
	code, res = mergeRequestAPI(t, s, "admin", "x", http.MethodPost, "/api/v1/refs",
		map[string]any{"repo": repo, "name": "refs/heads/main", "old": head, "new": next})
	assert.Equal(t, http.StatusInternalServerError, code, "%v", res)
	assert.Contains(t, errmsg(res), "the store is away")

	// The tip reads again: the same fast-forward lands, on either face.
	plane.away.Store(false)
	assert.Equal(t, head, strings.Fields(support.Git(t, "", "ls-remote", adminURL(), "refs/heads/main"))[0], "nothing moved while the tip was away")
	report = rawReceive(t, adminURL(), head, next, "refs/heads/main")
	assert.Contains(t, report, "ok refs/heads/main", "%s", report)
	support.Write(t, filepath.Join(src, "note.txt"), "three\n")
	support.Git(t, src, "commit", "-qam", "three")
	third := strings.TrimSpace(support.Git(t, src, "rev-parse", "HEAD"))
	support.Git(t, src, "push", "-q", adminURL(), third+":refs/heads/upload")
	support.Git(t, src, "push", "-q", adminURL(), ":refs/heads/upload")
	code, res = mergeRequestAPI(t, s, "admin", "x", http.MethodPost, "/api/v1/refs",
		map[string]any{"repo": repo, "name": "refs/heads/main", "old": next, "new": third})
	require.Equal(t, http.StatusOK, code, "%v", res)
	assert.Equal(t, third, strings.Fields(support.Git(t, "", "ls-remote", adminURL(), "refs/heads/main"))[0])
}
