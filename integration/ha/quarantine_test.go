// quarantine_test.go — T233: a declined push leaves no bytes
// (docs/storage/distribution.md §5). receive-pack stages the pack before the
// policy gates and takes it back when no ref lands; a push that dies in
// between leaves a staged pack, and the fleet sweep is what collects it.
package ha

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/refs"
	"github.com/banyan-vcs/banyan/internal/storage"
)

func TestHADeclinedPushLeavesNoBytes(t *testing.T) {
	support.NeedGit(t)
	c := startHACluster(t, 3)
	s := c.asServer()
	ctx := context.Background()
	const repo = "t233"
	url := c.gwURL() + "/r/t233.git"
	seed := support.SeedRepo(t, s, repo)

	// onDisk is every node's file count under the repo's key: the bytes a
	// push could have left.
	onDisk := func() map[string]int {
		out := map[string]int{}
		for id, root := range c.Roots {
			n := 0
			_ = filepath.WalkDir(filepath.Join(root, repo), func(_ string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					n++
				}
				return nil
			})
			out[id] = n
		}
		return out
	}
	packs := func() map[model.OID]bool {
		list, err := c.Meta.ListPacks(ctx, repo)
		require.NoError(t, err)
		out := map[model.OID]bool{}
		for _, p := range list {
			out[p.PackOID] = true
		}
		return out
	}
	staged := func() []model.OID {
		out, err := c.Meta.StagedPacks(ctx, repo)
		require.NoError(t, err)
		return out
	}
	// located asks the registry for the blob of a file at the seed's HEAD.
	located := func(file string) bool {
		t.Helper()
		blob := model.OID(support.BlobOf(t, seed, file))
		locs, err := c.Meta.LocateObjects(ctx, repo, []model.OID{blob})
		require.NoError(t, err)
		_, ok := locs[blob]
		return ok
	}
	commit := func(file, text string) {
		t.Helper()
		support.Write(t, filepath.Join(seed, file), text)
		support.Git(t, seed, "add", "-A")
		support.Git(t, seed, "commit", "-qm", "t233: "+file)
	}
	before, packsBefore := onDisk(), packs()
	require.Empty(t, staged())
	// leftNothing is the invariant, read off the nodes and the registry.
	leftNothing := func(file string) {
		t.Helper()
		assert.Equal(t, before, onDisk(), "a declined push leaves no bytes on any node")
		assert.Equal(t, packsBefore, packs(), "and registers no pack")
		assert.Empty(t, staged())
		assert.False(t, located(file), "its objects are not located")
	}
	call := func(method, path, body string) int {
		t.Helper()
		req, err := http.NewRequest(method, c.gwURL()+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.GW.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		return resp.StatusCode
	}

	// (a) The whole push declined: a pre-receive hook refuses it. The pack
	// is on the nodes by then — the hook reads its objects through requests
	// of its own — and goes when the push does.
	var refuse atomic.Bool
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if refuse.Load() {
			http.Error(w, "declined by policy", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(hook.Close)
	raw, err := json.Marshal(meta.HookInfo{ID: "gate", Events: []string{"pre-receive"}, URL: hook.URL + "/hook"})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, call(http.MethodPut, "/api/v1/repos/t233/hooks", string(raw)))

	refuse.Store(true)
	commit("declined-hook.txt", "never lands\n")
	out, err := support.GitTry(seed, "push", url, "main")
	require.Error(t, err, "a push the hook refuses must fail: %s", out)
	require.Contains(t, out, "declined by policy")
	leftNothing("declined-hook.txt")

	// (b) One ref refused after the gates — a rule on the branch — and
	// nothing else in the push: the same.
	refuse.Store(false)
	require.Equal(t, http.StatusOK, call(http.MethodPut, "/api/v1/repos/t233/branch-rules/main", `{}`))
	commit("declined-rule.txt", "never lands either\n")
	out, err = support.GitTry(seed, "push", url, "main")
	require.Error(t, err, "%s", out)
	require.Contains(t, out, "protected branch")
	leftNothing("declined-rule.txt")

	// (c) One push, one ref refused and one landing: the pack becomes the
	// repository's, and the landing ref's objects are in it.
	support.Git(t, seed, "branch", "topic")
	out, err = support.GitTry(seed, "push", url, "main", "topic")
	require.Error(t, err, "main is still ruled: %s", out)
	require.Contains(t, out, "[new branch]")
	packsAfter := packs()
	assert.Equal(t, len(packsBefore)+1, len(packsAfter), "the push's pack is one of the repository's")
	assert.Empty(t, staged())
	kept := onDisk()
	for id, n := range kept {
		assert.Equal(t, before[id]+2, n, "node %s holds the pack and its idx", id)
	}
	assert.True(t, located("declined-rule.txt"))
	topic := t.TempDir()
	support.Git(t, "", "clone", "-q", "--branch", "topic", url, topic)
	support.FsckClean(t, topic)
	require.True(t, support.HasCommit(t, topic, support.HeadOf(t, seed)), "topic carries the refused main's commit")

	// (d) The rule gone, the same push lands — and sends no bytes the
	// repository does not have.
	require.Equal(t, http.StatusOK, call(http.MethodDelete, "/api/v1/repos/t233/branch-rules/main", ""))
	support.Git(t, seed, "push", "-q", url, "main")
	assert.Equal(t, kept, onDisk())
	assert.Equal(t, packsAfter, packs())
	assert.Empty(t, staged())
	fresh := support.CloneRepo(t, s, url)
	support.FsckClean(t, fresh)
	require.True(t, support.HasCommit(t, fresh, support.HeadOf(t, seed)))

	// (e) A push that died between staging and landing: the gateway placed
	// the pack and never came back for it. Its rows locate objects no ref
	// names. Inside the grace the sweep leaves it — the push may still be
	// landing it; past the grace a dry run counts it and a real pass takes
	// the rows first, then the files.
	landed := support.HeadOf(t, seed) // what main holds: everything pushed
	commit("orphan.txt", "staged, never landed\n")
	orphanHead := support.HeadOf(t, seed)
	support.Git(t, seed, "repack", "-a", "-d", "-q")
	matches, err := filepath.Glob(filepath.Join(seed, ".git", "objects", "pack", "pack-*.pack"))
	require.NoError(t, err)
	require.Len(t, matches, 1)
	packPath := matches[0]
	st, err := os.Stat(packPath)
	require.NoError(t, err)
	rmeta, backend := c.gatewayClients()
	objects := storage.NewObjectServiceWithBackend(rmeta, backend, model.SHA1)
	stagedPack, err := objects.StagePackFile(ctx, repo, packPath, st.Size())
	require.NoError(t, err)
	ghost := stagedPack.OID()
	assert.Equal(t, []model.OID{ghost}, staged())
	assert.NotContains(t, packs(), ghost)
	assert.True(t, located("orphan.txt"))
	info, err := c.Meta.GetPack(ctx, repo, ghost)
	require.NoError(t, err)
	require.Len(t, info.Nodes, 3)
	ghostFiles := map[string]string{}
	for _, h := range info.Nodes {
		ghostFiles[h] = nodePackPath(c, h, repo, ghost)
		require.FileExists(t, ghostFiles[h])
	}
	held := onDisk()
	for id, n := range held {
		require.Equal(t, kept[id]+2, n, "node %s holds the staged pack and its idx", id)
	}

	quiet := c.RefsSrv.Recon.SweepOnce(ctx, refs.SweepOptions{MinAge: time.Hour})
	assert.Equal(t, refs.SweepResult{}, quiet, "a staged pack inside the grace is left alone")
	assert.Equal(t, []model.OID{ghost}, staged())
	assert.Equal(t, held, onDisk())

	for _, p := range ghostFiles {
		ageFile(t, p, 2*time.Hour)
	}
	dry := c.RefsSrv.Recon.SweepOnce(ctx, refs.SweepOptions{MinAge: time.Hour, DryRun: true})
	assert.Equal(t, refs.SweepResult{PacksDropped: 3, StagedDropped: 1}, dry)
	assert.Equal(t, []model.OID{ghost}, staged(), "a dry run takes nothing back")
	assert.Equal(t, held, onDisk())

	res := c.RefsSrv.Recon.SweepOnce(ctx, refs.SweepOptions{MinAge: time.Hour})
	assert.Equal(t, refs.SweepResult{PacksDropped: 3, StagedDropped: 1}, res)
	assert.Empty(t, staged())
	assert.False(t, located("orphan.txt"))
	assert.Equal(t, kept, onDisk(), "rows and files are both gone")

	// Live data untouched; the commit that never landed is not on offer.
	fresh = support.CloneRepo(t, s, url)
	support.FsckClean(t, fresh)
	require.True(t, support.HasCommit(t, fresh, landed))
	assert.False(t, support.HasCommit(t, fresh, orphanHead))
}
