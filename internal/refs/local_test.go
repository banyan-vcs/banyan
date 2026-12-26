package refs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// ageFile backdates a file past the sweep's grace.
func ageFile(t *testing.T, path string, d time.Duration) {
	t.Helper()
	old := time.Now().Add(-d)
	require.NoError(t, os.Chtimes(path, old, old))
}

// TestTheSweepAsksTheWarehouseItHolds (T243): the fleet sweep over a
// warehouse the process holds itself. The same pass as on refs — an
// unregistered pack is dropped, a young one is left for a landing that may
// be in flight, the registration of a staged pack no push is coming back
// for is taken back and its files follow, a crashed landing's tmp file goes
// — with the one node answered in-process and never asked over the wire.
func TestTheSweepAsksTheWarehouseItHolds(t *testing.T) {
	root := t.TempDir()
	local := storage.NewLocalShardStore(root)
	ms := meta.NewMemoryMetaStore()
	ctx := context.Background()
	require.NoError(t, ms.CreateRepo(ctx, "r", model.SHA1))
	dir := filepath.Join(root, "r", "packs", "aa")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	write := func(name string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("bytes of a pack"), 0o644))
		return path
	}
	live := model.OID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1")
	orphan := model.OID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa2")
	young := model.OID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa3")
	ghost := model.OID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa4")

	livePath := write("pack-" + string(live) + ".pack")
	_ = write("pack-" + string(live) + ".idx") // with its idx: nothing to repair
	require.NoError(t, ms.PutPack(ctx, "r", live, []model.OID{"0000000000000000000000000000000000000001"}, []string{"local-1"}))
	orphanPath := write("pack-" + string(orphan) + ".pack")
	youngPath := write("pack-" + string(young) + ".pack")
	ghostPath := write("pack-" + string(ghost) + ".pack")
	staged, err := ms.StagePack(ctx, "r", ghost, []model.OID{"0000000000000000000000000000000000000002"}, []string{"local-1"})
	require.NoError(t, err)
	require.True(t, staged)
	tmpPath := write(".put-crashed")
	for _, p := range []string{livePath, orphanPath, ghostPath, tmpPath} {
		ageFile(t, p, 2*time.Hour)
	}

	srv := NewLocalSweeper(ms, local, "local-1", Options{})
	srv.Health.Tick() // an hour of ticks later the node is still up: it is this process
	res := srv.Recon.SweepOnce(ctx, SweepOptions{})
	assert.Equal(t, SweepResult{PacksDropped: 2, StagedDropped: 1}, res)

	assert.FileExists(t, livePath, "a registered pack stays where the registry says it is")
	assert.NoFileExists(t, orphanPath, "an unregistered pack past the grace is dropped")
	assert.FileExists(t, youngPath, "a young file may be a landing in flight")
	assert.NoFileExists(t, ghostPath, "a staged pack's files go with its registration")
	assert.NoFileExists(t, tmpPath, "a crashed landing's tmp file goes")
	left, err := ms.StagedPacks(ctx, "r")
	require.NoError(t, err)
	assert.Empty(t, left)
	_, err = ms.GetPack(ctx, "r", live)
	assert.NoError(t, err)
}

// TestAPinnedNodeNeverGoesSuspect (T243): the warehouse held in-process
// sends no heartbeat, and must not go suspect for want of one.
func TestAPinnedNodeNeverGoesSuspect(t *testing.T) {
	h := NewHealthTable(time.Millisecond, 2*time.Millisecond)
	h.Pin("local-1", "local")
	time.Sleep(10 * time.Millisecond)
	h.Tick()
	got := h.Healthy()
	require.Len(t, got, 1)
	assert.Equal(t, "local-1", got[0].ID)
}

// TestTheManualSweepMountsAlone (T243): the sweep's manual endpoint on its
// own, behind the token — what the all-in-one role mounts on the listener
// that carries its client faces. Nothing else of the internal surface comes
// with it.
func TestTheManualSweepMountsAlone(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(context.Background(), "r", model.SHA1))
	srv := NewLocalSweeper(ms, storage.NewLocalShardStore(t.TempDir()), "local-1", Options{InternalToken: "s3cret"})
	mux := http.NewServeMux()
	srv.MountSweep(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	post := func(path, token string) int {
		req, err := http.NewRequest(http.MethodPost, ts.URL+path, strings.NewReader("{}"))
		require.NoError(t, err)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { resp.Body.Close() })
		return resp.StatusCode
	}
	assert.Equal(t, http.StatusUnauthorized, post("/internal/sweep", ""), "no token")
	assert.Equal(t, http.StatusUnauthorized, post("/internal/sweep", "wrong"), "another token")
	assert.Equal(t, http.StatusOK, post("/internal/sweep", "s3cret"), "the token")
	assert.Equal(t, http.StatusNotFound, post("/internal/health/nodes", "s3cret"), "the rest of the internal surface is not mounted")
}
