package storage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// filesOf counts what one pack left under a shard root: its pack and idx
// files, on every holder.
func filesOf(root string, oid model.OID) int {
	n := 0
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(d.Name(), string(oid)) {
			n++
		}
		return nil
	})
	return n
}

// spool writes a pack the way receive-pack hands one over: a file on disk.
func spool(t *testing.T, pack []byte) (string, int64) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "push.pack")
	require.NoError(t, os.WriteFile(path, pack, 0o644))
	return path, int64(len(pack))
}

// A staged pack is the push's to settle (docs/storage/distribution.md §5).
// The registry's rules are the meta package's battery; what is pinned here
// is the service's side of them: the pack is readable while staged, the
// caches and the files follow the registry, and its bytes do not outlive a
// decline.
func TestAStagedPackIsThePushToSettle(t *testing.T) {
	ctx := t.Context()
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(ctx, "r", model.SHA1))
	root := t.TempDir()
	svc := NewObjectService(ms, NewLocalShardStore(root), []Node{{ID: "n1", Local: true}}, model.SHA1)
	beta := model.ObjectOID(model.BlobType, []byte("beta"), model.SHA1)
	reads := func(want string) bool {
		_, data, err := svc.Raw(ctx, "r", beta)
		return err == nil && string(data) == want
	}
	live := func() map[model.OID]bool {
		list, err := ms.ListPacks(ctx, "r")
		require.NoError(t, err)
		out := map[model.OID]bool{}
		for _, p := range list {
			out[p.PackOID] = true
		}
		return out
	}
	staged := func() []model.OID {
		out, err := ms.StagedPacks(ctx, "r")
		require.NoError(t, err)
		return out
	}

	seed, err := svc.IngestPack(ctx, "r", encodeTestPack(t, "alpha"))
	require.NoError(t, err)

	// Staged: readable by the requests the gates make, not one of the
	// repository's packs — and not served whole, or a clone could be
	// streaming a pack a declined push is about to take back.
	alpha := model.ObjectOID(model.BlobType, []byte("alpha"), model.SHA1)
	both := map[model.OID]model.ObjectType{alpha: model.BlobType, beta: model.BlobType}
	path, size := spool(t, encodeTestPack(t, "alpha", "beta"))
	p, err := svc.StagePackFile(ctx, "r", path, size)
	require.NoError(t, err)
	assert.False(t, p.Live())
	assert.True(t, reads("beta"), "a staged object reads")
	_, hit := svc.ExactPackHit("r", both)
	assert.False(t, hit)
	assert.Equal(t, []model.OID{p.OID()}, staged())
	assert.Equal(t, map[model.OID]bool{seed: true}, live(), "maintenance does not see it")
	assert.Equal(t, 2, filesOf(root, p.OID()), "pack and idx are on the holder")

	// Taken back: rows, then files.
	require.NoError(t, p.Drop(ctx))
	assert.False(t, reads("beta"))
	assert.Empty(t, staged())
	assert.Zero(t, filesOf(root, p.OID()))
	assert.Equal(t, 2, filesOf(root, seed), "the repository's own pack stays")

	// Committed before the first ref lands: one of the repository's from
	// then on. Landing it again, or dropping it, is nothing.
	p, err = svc.StagePackFile(ctx, "r", path, size)
	require.NoError(t, err)
	require.NoError(t, p.Commit(ctx))
	assert.True(t, p.Live())
	assert.Contains(t, live(), p.OID())
	assert.Empty(t, staged())
	_, hit = svc.ExactPackHit("r", both)
	assert.True(t, hit, "landed: served whole like any pack of the repository's")
	require.NoError(t, p.Commit(ctx))
	require.NoError(t, p.Drop(ctx), "a landed pack is not taken back")
	assert.Contains(t, live(), p.OID())
	assert.Equal(t, 2, filesOf(root, p.OID()))
	assert.True(t, reads("beta"))

	// A pack every object of which the repository already had owns nothing:
	// landing it drops it instead of keeping bytes without a purpose.
	path, size = spool(t, encodeTestPack(t, "beta"))
	p, err = svc.StagePackFile(ctx, "r", path, size)
	require.NoError(t, err)
	require.NoError(t, p.Commit(ctx))
	assert.True(t, p.Live(), "nothing left to settle")
	assert.NotContains(t, live(), p.OID())
	assert.Empty(t, staged())
	assert.Zero(t, filesOf(root, p.OID()))
	assert.True(t, reads("beta"), "the object is where it was")

	// An empty pack has nothing to place, so nothing to settle either.
	path, size = spool(t, encodeTestPack(t))
	p, err = svc.StagePackFile(ctx, "r", path, size)
	require.NoError(t, err)
	assert.True(t, p.Live())
	require.NoError(t, p.Drop(ctx))
	require.NoError(t, p.Commit(ctx))
	assert.Len(t, live(), 2)
	assert.Empty(t, staged())
}
