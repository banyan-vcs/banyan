package storage

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/model"
)

// smallPack is a pack of three blobs under a tag of their own.
func smallPack(t *testing.T, tag string) []byte {
	t.Helper()
	blobs := map[model.OID][]byte{}
	for i := 0; i < 3; i++ {
		data := []byte(fmt.Sprintf("%s small blob %d\n", tag, i))
		blobs[model.ObjectOID(model.BlobType, data, model.SHA1)] = data
	}
	var buf testBuffer
	require.NoError(t, EncodePack(&buf, blobs, nil, nil, nil))
	return buf.Bytes()
}

// TestAMergeLeavesABlockGroupAlone (T241): the chunks of a group are not
// merge input, by repack or by consolidation. Packs beside the group merge
// among themselves as before; the chunks stay the same packs in the same
// places — a merge would glue the cut pack back together.
func TestAMergeLeavesABlockGroupAlone(t *testing.T) {
	svc, ms, local := cuttingService(t)
	raw, _ := cutReady(t)
	path, size := spool(t, raw)
	_, err := svc.IngestPackFile(t.Context(), "r", path, size)
	require.NoError(t, err)
	group, lone := groupOf(t, ms)
	require.GreaterOrEqual(t, len(group), 3)
	assert.Zero(t, lone)
	// Small packs from here on: cutting is off for what follows.
	svc.ChunkThreshold = -1
	smallObjects := map[model.OID][]byte{}
	for _, tag := range []string{"one", "two"} {
		_, err := svc.IngestPack(t.Context(), "r", smallPack(t, tag))
		require.NoError(t, err)
	}
	if _, lone = groupOf(t, ms); lone != 2 {
		t.Fatalf("two small packs beside the group, got %d", lone)
	}

	// The geometric repack: the two small packs have equal counts and
	// merge; the chunks are not counted and not touched.
	res, err := svc.Repack(t.Context(), "r", 1, 0)
	require.NoError(t, err)
	assert.Equal(t, len(group)+2, res.PacksBefore, "every pack is counted")
	assert.Equal(t, len(group)+1, res.PacksAfter, "the small pair merges, alone")
	after, lone := groupOf(t, ms)
	assert.Equal(t, group, after, "the chunks are the same packs in the same places")
	assert.Equal(t, 1, lone)

	// Consolidation, with a third small pack beside the merged one.
	_, err = svc.IngestPack(t.Context(), "r", smallPack(t, "three"))
	require.NoError(t, err)
	res, err = svc.Consolidate(t.Context(), "r")
	require.NoError(t, err)
	assert.Equal(t, len(group)+2, res.PacksBefore)
	assert.Equal(t, len(group)+1, res.PacksAfter, "the small packs merge, alone")
	after, lone = groupOf(t, ms)
	assert.Equal(t, group, after)
	assert.Equal(t, 1, lone)

	// Nothing moved: each chunk is on its holder under its own name, and
	// everything reads back.
	for oid, data := range objectsOf(t, raw) {
		smallObjects[oid] = data
	}
	for _, tag := range []string{"one", "two", "three"} {
		for oid, data := range objectsOf(t, smallPack(t, tag)) {
			smallObjects[oid] = data
		}
	}
	for oid, data := range smallObjects {
		typ, got, err := svc.Raw(t.Context(), "r", oid)
		require.NoError(t, err, "object %s", oid)
		assert.Equal(t, model.BlobType, typ)
		assert.Equal(t, data, got, "object %s", oid)
	}
	held, err := local.ListRepoPacks("r")
	require.NoError(t, err)
	assert.Len(t, held, len(group)+1)
	for _, p := range group {
		idx, err := local.ReadIdx("r", p.PackOID)
		require.NoError(t, err, "chunk %s is still there with its idx", p.PackOID)
		assert.True(t, IdxNamesPack(idx, model.SHA1, p.PackOID))
	}
}
