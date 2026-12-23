package storage

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// countingMeta wraps a MetaStore and counts LocateObjects round trips (the
// cluster-mode refs RPC, docs/operations/performance.md B1).
type countingMeta struct {
	meta.MetaStore
	locates int
	oids    int
}

func (c *countingMeta) LocateObjects(ctx context.Context, repo string, oids []model.OID) (map[model.OID]meta.ObjectLocation, error) {
	c.locates++
	c.oids += len(oids)
	return c.MetaStore.LocateObjects(ctx, repo, oids)
}

func encodeTestPack(t *testing.T, contents ...string) []byte {
	t.Helper()
	blobs := map[model.OID][]byte{}
	for _, c := range contents {
		blobs[model.ObjectOID(model.BlobType, []byte(c), model.SHA1)] = []byte(c)
	}
	var buf testBuffer
	require.NoError(t, EncodePack(&buf, blobs, nil, nil, nil))
	return buf.Bytes()
}

type testBuffer struct{ data []byte }

func (b *testBuffer) Write(p []byte) (int, error) { b.data = append(b.data, p...); return len(p), nil }
func (b *testBuffer) Bytes() []byte               { return b.data }

// TestLocationCacheHitsAndInvalidation pins docs/operations/performance.md P0-1 (B1):
//   - repeated reads of the same object stop re-locating (LRU);
//   - Prefetch batch-locates many oids in ONE Meta round trip;
//   - Known answers existence for a whole have list without object bytes;
//   - repack invalidates the repo's placements (objects only ever move at
//     repack), and the next read re-locates and still resolves correctly.
func TestLocationCacheHitsAndInvalidation(t *testing.T) {
	ctx := context.Background()
	inner := meta.NewMemoryMetaStore()
	ms := &countingMeta{MetaStore: inner}
	local := NewLocalShardStore(t.TempDir())
	svc := NewObjectService(ms, local, []Node{{ID: "n1", Local: true}}, model.SHA1)
	require.NoError(t, inner.CreateRepo(ctx, "r", model.SHA1))

	pack1 := encodeTestPack(t, "alpha")
	pack2 := encodeTestPack(t, "beta")
	pack3 := encodeTestPack(t, "gamma")
	_, err := svc.IngestPack(ctx, "r", pack1)
	require.NoError(t, err)
	_, err = svc.IngestPack(ctx, "r", pack2)
	require.NoError(t, err)
	_, err = svc.IngestPack(ctx, "r", pack3)
	require.NoError(t, err)
	alpha := model.ObjectOID(model.BlobType, []byte("alpha"), model.SHA1)
	beta := model.ObjectOID(model.BlobType, []byte("beta"), model.SHA1)
	gamma := model.ObjectOID(model.BlobType, []byte("gamma"), model.SHA1)

	// First read locates once; the repeat is an LRU hit.
	_, data, err := svc.Raw(ctx, "r", alpha)
	require.NoError(t, err)
	assert.Equal(t, "alpha", string(data))
	first := ms.locates
	_, data, err = svc.Raw(ctx, "r", alpha)
	require.NoError(t, err)
	assert.Equal(t, "alpha", string(data))
	assert.Equal(t, first, ms.locates, "重复读同一对象不应重复定位")

	// Prefetch: one batched locate covers many oids.
	ms.locates = 0
	svc.Prefetch(ctx, "r", []model.OID{beta, gamma})
	assert.Equal(t, 1, ms.locates, "Prefetch 应一次 RPC 批量定位")
	_, data, err = svc.Raw(ctx, "r", beta)
	require.NoError(t, err)
	assert.Equal(t, "beta", string(data))
	assert.Equal(t, 1, ms.locates, "预取后读不应再定位")

	// Known: batch existence without object fetches.
	ms.locates = 0
	unknown := model.OID("deadbeefcafedeadbeefcafedeadbeefcafe")
	known := svc.Known(ctx, "r", []model.OID{alpha, beta, unknown})
	assert.Equal(t, 1, ms.locates, "Known 应一次批量定位")
	assert.True(t, known[alpha] && known[beta], "已知对象")
	assert.False(t, known[unknown], "未知对象")

	// Repack merges the packs and moves every object: the cache
	// invalidates, the next read re-locates and still resolves.
	_, rerr := svc.Repack(ctx, "r", 2, 0)
	require.NoError(t, rerr)
	ms.locates = 0
	_, data, err = svc.Raw(ctx, "r", alpha)
	require.NoError(t, err)
	assert.Equal(t, "alpha", string(data))
	assert.Greater(t, ms.locates, 0, "repack 失效后应重新定位")
	_, data, err = svc.Raw(ctx, "r", gamma)
	require.NoError(t, err)
	assert.Equal(t, "gamma", string(data))
}

// TestSynthBatchPacksOnce pins docs/operations/performance.md P0-2 (B3): inside a batch, N
// synthetics persist as ONE pack; the pre-CAS flush (FlushSynthBatch)
// persists mid-batch without changing depth; the same objects are all
// readable afterwards.
func TestSynthBatchPacksOnce(t *testing.T) {
	ctx := context.Background()
	meta := meta.NewMemoryMetaStore()
	local := NewLocalShardStore(t.TempDir())
	svc := NewObjectService(meta, local, []Node{{ID: "n1", Local: true}}, model.SHA1)
	require.NoError(t, meta.CreateRepo(ctx, "r", model.SHA1))

	svc.BeginSynthBatch("r")
	for i := 0; i < 5; i++ {
		body := []byte("synthetic commit body " + string(rune('a'+i)))
		oid := model.ObjectOID(model.CommitType, body, model.SHA1)
		svc.PutSynthetic("r", oid, model.CommitType, body)
	}
	// Mid-batch durability point (the pre-CAS flush): buffered objects
	// persist while the batch stays open.
	svc.FlushSynthBatch("r")
	packs, err := meta.ListPacks(ctx, "r")
	require.NoError(t, err)
	assert.Equal(t, 1, len(packs), "pre-CAS flush 应产生一个合成 pack")

	for i := 5; i < 8; i++ {
		body := []byte("synthetic commit body " + string(rune('a'+i)))
		oid := model.ObjectOID(model.CommitType, body, model.SHA1)
		svc.PutSynthetic("r", oid, model.CommitType, body)
	}
	svc.EndSynthBatch("r")
	packs, err = meta.ListPacks(ctx, "r")
	require.NoError(t, err)
	assert.Equal(t, 2, len(packs), "批次结束后余量应合为一个 pack（共 2 个）")

	// Every synthetic is readable and located (persisted, not memory-only).
	for i := 0; i < 8; i++ {
		body := []byte("synthetic commit body " + string(rune('a'+i)))
		oid := model.ObjectOID(model.CommitType, body, model.SHA1)
		svc.synths.deleteObj("r", oid) // force the pack path — prove persistence
		typ, data, err := svc.Raw(ctx, "r", oid)
		require.NoError(t, err, "synthetic %d 应已持久化", i)
		assert.Equal(t, model.CommitType, typ)
		assert.Equal(t, body, data)
	}
}

// deleteObj drops one synthetic object from the in-memory layer, so a test
// can prove the persisted pack answers without it.
func (st *synthStore) deleteObj(repo string, oid model.OID) {
	st.mu.Lock()
	delete(st.objs[repo], oid)
	st.mu.Unlock()
}

// TestKnownPlacementsConcurrentSynth verifies Known and Placements do not
// read the per-repo synth map after releasing synthMu while PutSynthetic
// writes concurrently.
func TestKnownPlacementsConcurrentSynth(t *testing.T) {
	ctx := context.Background()
	ms := meta.NewMemoryMetaStore()
	local := NewLocalShardStore(t.TempDir())
	svc := NewObjectService(ms, local, []Node{{ID: "n1", Local: true}}, model.SHA1)
	require.NoError(t, ms.CreateRepo(ctx, "r", model.SHA1))

	// Hold a synth batch open so PutSynthetic writes straight to the in-memory
	// synth map without per-object pack I/O, maximizing contention on the map.
	svc.BeginSynthBatch("r")
	defer svc.EndSynthBatch("r")

	seed := []byte("seed")
	seedOID := model.ObjectOID(model.BlobType, seed, model.SHA1)
	svc.PutSynthetic("r", seedOID, model.BlobType, seed)

	oids := make([]model.OID, 64)
	for i := range oids {
		oids[i] = model.ObjectOID(model.BlobType, []byte(fmt.Sprintf("obj-%d", i)), model.SHA1)
	}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 400; i++ {
			body := []byte(fmt.Sprintf("synth-%d", i))
			oid := model.ObjectOID(model.BlobType, body, model.SHA1)
			svc.PutSynthetic("r", oid, model.BlobType, body)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 400; i++ {
			got := svc.Known(ctx, "r", oids)
			_ = got
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 400; i++ {
			got := svc.Placements(ctx, "r", oids)
			_ = got
		}
	}()
	wg.Wait()
}

// packAsks wraps a MetaStore and counts the pack-registry reads.
type packAsks struct {
	meta.MetaStore
	asks int
}

func (p *packAsks) GetPack(ctx context.Context, repo string, packOID model.OID) (meta.PackInfo, error) {
	p.asks++
	return p.MetaStore.GetPack(ctx, repo, packOID)
}

// A pack's holder set is a refs round trip, and the per-object read path
// asked for it once per object: a pack over the whole-pack memo cap paid it
// for every object it served (docs/storage/distribution.md §5). The answer
// now sits beside the locations, briefly — long enough for the reads that
// follow one locate, dropped with them when the repository's placements are
// dropped.
func TestHoldersAreAskedForOncePerPack(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(t.Context(), "r", model.SHA1))
	asks := &packAsks{MetaStore: ms}
	svc := NewObjectService(asks, NewLocalShardStore(t.TempDir()), []Node{{ID: "n1", Local: true}}, model.SHA1)
	_, _, _, pack := buildTestPack(t)
	ctx := context.Background()
	packOID, err := svc.IngestPack(ctx, "r", pack)
	require.NoError(t, err)
	before := asks.asks

	for i := 0; i < 8; i++ {
		holders := svc.packHolders(ctx, "r", packOID, "")
		assert.Equal(t, []string{"n1"}, holders)
	}
	assert.Equal(t, before+1, asks.asks, "eight reads of one pack, one ask of the registry")

	// The answer goes with the repository's placements, and is asked for again.
	svc.locs.invalidate("r")
	svc.packHolders(ctx, "r", packOID, "")
	assert.Equal(t, before+2, asks.asks)

	// A pack the registry does not know answers the hint, and nothing is
	// remembered for it.
	assert.Equal(t, []string{"n9"}, svc.packHolders(ctx, "r", "unregistered", "n9"))
	assert.Equal(t, []string{"n9"}, svc.packHolders(ctx, "r", "unregistered", "n9"))
	assert.Equal(t, before+4, asks.asks)
}
