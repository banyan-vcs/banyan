package storage

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// refusingPacks is a backend that takes no pack while switched on: the shape
// of a storage outage seen from a synth flush.
type refusingPacks struct {
	ShardBackend
	on atomic.Bool
}

func (b *refusingPacks) PutPack(ctx context.Context, repo string, packOID model.OID, packBytes, idxBytes []byte) ([]string, error) {
	if b.on.Load() {
		return nil, errors.New("storage unavailable")
	}
	return b.ShardBackend.PutPack(ctx, repo, packOID, packBytes, idxBytes)
}

// A synthetic the backend will not take does not stay memory-only: it waits
// for the next flush, which answers the error until it lands. Before this,
// a failed flush took the batch and dropped what it could not persist — the
// in-memory table then answered "existed" to every later put, so nothing
// buffered it again and it was never written.
func TestSyntheticsThatCannotPersistWaitForTheNextFlush(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(t.Context(), "r", model.SHA1))
	svc := NewObjectService(ms, NewLocalShardStore(t.TempDir()), []Node{{ID: "n1", Local: true}}, model.SHA1)
	refuse := &refusingPacks{ShardBackend: svc.Backend}
	svc.Backend = refuse

	inBatch := model.ObjectOID(model.BlobType, []byte("buffered by a batch"), model.SHA1)
	onItsOwn := model.ObjectOID(model.BlobType, []byte("written through"), model.SHA1)
	stored := func(oid model.OID) bool {
		locs, err := ms.LocateObjects(t.Context(), "r", []model.OID{oid})
		require.NoError(t, err)
		_, ok := locs[oid]
		return ok
	}
	queued := func(oid model.OID) bool {
		svc.synths.batchMu.Lock()
		defer svc.synths.batchMu.Unlock()
		_, ok := svc.synths.batchBuf["r"][oid]
		return ok
	}

	refuse.on.Store(true)

	// The flush that closes a batch fails.
	svc.BeginSynthBatch("r")
	svc.PutSynthetic("r", inBatch, model.BlobType, []byte("buffered by a batch"))
	svc.EndSynthBatch("r")
	assert.False(t, stored(inBatch), "the backend refused it")
	assert.True(t, queued(inBatch), "it waits for the next flush")

	// The write-through outside any batch fails the same way.
	svc.PutSynthetic("r", onItsOwn, model.BlobType, []byte("written through"))
	assert.False(t, stored(onItsOwn))
	assert.True(t, queued(onItsOwn))

	// A flush while the backend still refuses answers the error and keeps both.
	require.Error(t, svc.FlushSynthBatch("r"))
	assert.True(t, queued(inBatch) && queued(onItsOwn))

	refuse.on.Store(false)
	require.NoError(t, svc.FlushSynthBatch("r"))
	assert.True(t, stored(inBatch) && stored(onItsOwn))
	assert.False(t, queued(inBatch) || queued(onItsOwn))
}

// Bytes that do not hash to their OID never become a pack entry. Such an
// object is not a storage problem, so it does not wait for the next flush:
// in the buffer it would fail every later flush of the repository, and every
// weave with it.
func TestAnUnencodableSyntheticDoesNotPoisonTheFlush(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(t.Context(), "r", model.SHA1))
	svc := NewObjectService(ms, NewLocalShardStore(t.TempDir()), []Node{{ID: "n1", Local: true}}, model.SHA1)

	misnamed := model.ObjectOID(model.BlobType, []byte("something else"), model.SHA1)
	svc.PutSynthetic("r", misnamed, model.BlobType, []byte("these bytes are not that object"))
	svc.synths.batchMu.Lock()
	_, buffered := svc.synths.batchBuf["r"][misnamed]
	svc.synths.batchMu.Unlock()
	assert.False(t, buffered, "it is not kept for a retry that cannot succeed")

	good := model.ObjectOID(model.BlobType, []byte("a proper object"), model.SHA1)
	svc.BeginSynthBatch("r")
	svc.PutSynthetic("r", good, model.BlobType, []byte("a proper object"))
	svc.EndSynthBatch("r")
	locs, err := ms.LocateObjects(t.Context(), "r", []model.OID{good})
	require.NoError(t, err)
	assert.Contains(t, locs, good, "the flush after it still lands what can be stored")
}
