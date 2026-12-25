package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// cutReady is a pack the cutter cuts cleanly, with the budget to cut it
// at: one base and its deltas (handPack), so every chunk past the first
// carries the base along.
func cutReady(t *testing.T) (raw []byte, budget int64) {
	t.Helper()
	base := bytes.Repeat([]byte("a base blob of some substance. "), 40)
	return handPack(t, base, 90, false), int64(len(base)) + 128
}

// cuttingService is a service over an in-memory registry and one local
// holder, where every received pack is cut.
func cuttingService(t *testing.T) (*ObjectService, *meta.MemoryMetaStore, *LocalShardStore) {
	t.Helper()
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(t.Context(), "r", model.SHA1))
	local := NewLocalShardStore(t.TempDir())
	svc := NewObjectService(ms, local, []Node{{ID: "n1", Local: true}}, model.SHA1)
	_, svc.ChunkBudget = cutReady(t)
	svc.ChunkThreshold = 1
	return svc, ms, local
}

// groupOf reads the registry's packs as the group they form — each chunk
// by its place in it — and how many packs stand outside any group.
func groupOf(t *testing.T, ms *meta.MemoryMetaStore) (map[int]meta.PackInfo, int) {
	t.Helper()
	packs, err := ms.ListPacks(t.Context(), "r")
	require.NoError(t, err)
	bySeq := map[int]meta.PackInfo{}
	lone := 0
	for _, p := range packs {
		if p.GroupOID == "" {
			lone++
			continue
		}
		_, dup := bySeq[p.GroupSeq]
		require.False(t, dup, "two chunks claim place %d", p.GroupSeq)
		bySeq[p.GroupSeq] = p
	}
	for i := 0; i < len(bySeq); i++ {
		_, ok := bySeq[i]
		require.True(t, ok, "place %d of the group is missing", i)
	}
	return bySeq, lone
}

// TestAPackOverTheThresholdIsStagedAsItsChunks (T240): a received pack
// past the chunk threshold lands as several self-contained blocks, each
// with the idx its holder built, and the registry names them as one group
// once the push commits. Every object of the pack reads back as it was.
func TestAPackOverTheThresholdIsStagedAsItsChunks(t *testing.T) {
	svc, ms, local := cuttingService(t)
	raw, _ := cutReady(t)
	packOID := model.OID(PackChecksum(raw))
	want := objectsOf(t, raw)
	path, size := spool(t, raw)

	sp, err := svc.StagePackFile(t.Context(), "r", path, size)
	require.NoError(t, err)
	assert.Equal(t, packOID, sp.OID(), "the pack keeps its name: it is what its chunks form")
	assert.False(t, sp.Live())
	assert.Equal(t, size, sp.PendingBytes())
	// Staged is not listed: no clone may pick what a decline takes back.
	if packs, err := ms.ListPacks(t.Context(), "r"); err != nil || len(packs) != 0 {
		t.Fatalf("a staged pack is listed: %v, %v", packs, err)
	}

	require.NoError(t, sp.Commit(t.Context()))
	assert.True(t, sp.Live())
	group, lone := groupOf(t, ms)
	assert.Zero(t, lone, "the pack is not stored beside its chunks")
	require.GreaterOrEqual(t, len(group), 3, "the pack became several blocks")

	// Every object is located at a chunk and reads back as it was; the
	// chunk that holds it has the idx its holder wrote.
	oids := make([]model.OID, 0, len(want))
	for oid := range want {
		oids = append(oids, oid)
	}
	locs, err := ms.LocateObjects(t.Context(), "r", oids)
	require.NoError(t, err)
	assert.Len(t, locs, len(want), "the chunks together hold what the pack held")
	for oid, data := range want {
		typ, got, err := svc.Raw(t.Context(), "r", oid)
		require.NoError(t, err, "object %s", oid)
		assert.Equal(t, model.BlobType, typ)
		assert.Equal(t, data, got, "object %s", oid)
	}
	for seq, p := range group {
		assert.Equal(t, seq, p.GroupSeq)
		assert.Equal(t, packOID, p.GroupOID, "chunk %s names the pack it came from", p.PackOID)
		idx, err := local.ReadIdx("r", p.PackOID)
		require.NoError(t, err, "chunk %s has the idx its holder wrote", p.PackOID)
		assert.True(t, IdxNamesPack(idx, model.SHA1, p.PackOID), "chunk %s: the idx names it", p.PackOID)
	}
}

// TestADeclinedPushTakesEveryChunkBack (T240): a push none of whose refs
// land gives back each chunk of its pack — the rows, and the files on the
// holders.
func TestADeclinedPushTakesEveryChunkBack(t *testing.T) {
	svc, ms, local := cuttingService(t)
	raw, _ := cutReady(t)
	path, size := spool(t, raw)

	sp, err := svc.StagePackFile(t.Context(), "r", path, size)
	require.NoError(t, err)
	held, err := local.ListRepoPacks("r")
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(held), 3, "the chunks were on their holder")
	for _, e := range held {
		assert.True(t, e.HasIdx, "chunk %s landed with its idx", e.OID)
	}

	require.NoError(t, sp.Drop(t.Context()))
	assert.True(t, sp.Live())
	assert.Zero(t, sp.PendingBytes())
	if packs, err := ms.ListPacks(t.Context(), "r"); err != nil || len(packs) != 0 {
		t.Fatalf("a dropped push left chunks registered: %v, %v", packs, err)
	}
	if staged, err := ms.StagedPacks(t.Context(), "r"); err != nil || len(staged) != 0 {
		t.Fatalf("a dropped push left chunks staged: %v, %v", staged, err)
	}
	held, err = local.ListRepoPacks("r")
	require.NoError(t, err)
	assert.Empty(t, held, "the bytes are off the holder")
	locs, err := ms.LocateObjects(t.Context(), "r", oidsOf(packObjectSet(t, raw)))
	require.NoError(t, err)
	assert.Empty(t, locs, "nothing of the push is located")
}

// TestAPackThatDoesNotCutLandsWhole (T240): over the threshold is not
// enough — a pack the cutter refuses is one pack, with no group.
func TestAPackThatDoesNotCutLandsWhole(t *testing.T) {
	svc, ms, local := cuttingService(t)
	pack := chainPack(t) // a REF_DELTA on a delta: not placeable
	packOID := model.OID(PackChecksum(pack))
	path, size := spool(t, pack)
	svc.ChunkBudget = 96

	sp, err := svc.StagePackFile(t.Context(), "r", path, size)
	require.NoError(t, err)
	assert.False(t, sp.cut)
	require.Len(t, sp.parts, 1)
	assert.Equal(t, packOID, sp.parts[0].packOID)
	require.NoError(t, sp.Commit(t.Context()))
	group, lone := groupOf(t, ms)
	assert.Empty(t, group, "nothing is cut, nothing is grouped")
	assert.Equal(t, 1, lone)
	held, err := local.ListRepoPacks("r")
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.Equal(t, packOID, held[0].OID)
}

// TestAnImportOverTheThresholdLandsAsItsChunks (T240): the callers with no
// gate behind them — an import, a bundle — take the same road and answer
// the received pack's checksum.
func TestAnImportOverTheThresholdLandsAsItsChunks(t *testing.T) {
	svc, ms, _ := cuttingService(t)
	raw, _ := cutReady(t)
	path, size := spool(t, raw)

	got, err := svc.IngestPackFile(t.Context(), "r", path, size)
	require.NoError(t, err)
	assert.Equal(t, model.OID(PackChecksum(raw)), got)
	group, lone := groupOf(t, ms)
	assert.Zero(t, lone)
	assert.GreaterOrEqual(t, len(group), 3)
	for _, p := range group {
		assert.Equal(t, model.OID(PackChecksum(raw)), p.GroupOID, "chunk %s names the pack it came from", p.PackOID)
	}
}

// failNthBackend refuses the n-th indexed pack put, after letting the
// ones before it land.
type failNthBackend struct {
	ShardBackend
	at    int32
	calls atomic.Int32
}

func (b *failNthBackend) PutPackIndexed(ctx context.Context, repo string, packOID model.OID, size int64, open func() (io.ReadCloser, error)) ([]string, []byte, error) {
	if b.calls.Add(1) == b.at {
		return nil, nil, errors.New("injected: the node went away mid-put")
	}
	return b.ShardBackend.PutPackIndexed(ctx, repo, packOID, size, open)
}

// TestAChunkThatFailsTakesThePackBack (T240): a cut pack is all or nothing.
// One chunk that cannot be placed takes the others off their holders, and
// nothing is registered.
func TestAChunkThatFailsTakesThePackBack(t *testing.T) {
	svc, ms, local := cuttingService(t)
	// The holder is the service's own, behind a backend that fails once.
	svc.Backend = &failNthBackend{ShardBackend: svc.Backend, at: 2}
	raw, _ := cutReady(t)
	path, size := spool(t, raw)

	_, err := svc.IngestPackFile(t.Context(), "r", path, size)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "chunk", "the error names the chunk that failed")
	held, err := local.ListRepoPacks("r")
	require.NoError(t, err)
	assert.Empty(t, held, "a failed placement leaves no chunk on its holder")
	if packs, err := ms.ListPacks(t.Context(), "r"); err != nil || len(packs) != 0 {
		t.Fatalf("a failed placement registered something: %v, %v", packs, err)
	}
}
