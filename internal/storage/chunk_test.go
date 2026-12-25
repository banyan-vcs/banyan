package storage

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	gitbin "github.com/go-git/go-git/v5/utils/binary"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/gitdelta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// spoolFile writes bytes the way receive-pack hands a pack over.
func spoolFile(t *testing.T, raw []byte) (*os.File, int64) {
	t.Helper()
	path, size := spool(t, raw)
	f, err := os.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	return f, size
}

// cutPack is the cutter over a spooled pack.
func cutPack(t *testing.T, raw []byte, budget, copyCap int64) (*chunker, *chunkCut) {
	t.Helper()
	f, size := spoolFile(t, raw)
	c, err := newChunker(f, size, model.SHA1, model.OID(PackChecksum(raw)))
	require.NoError(t, err)
	cut, err := c.cut(budget, copyCap)
	require.NoError(t, err)
	for _, ch := range cut.chunks {
		require.NoError(t, c.seal(ch))
	}
	return c, cut
}

// chunkBytes reads a chunk whole, through the reader a holder gets.
func chunkBytes(t *testing.T, c *chunker, ch *chunk) []byte {
	t.Helper()
	r, err := c.open(ch)
	require.NoError(t, err)
	defer r.Close()
	raw, err := io.ReadAll(r)
	require.NoError(t, err)
	return raw
}

// objectsOf decodes a pack with go-git and answers oid → content, after
// checking every object hashes to what it is stored under.
func objectsOf(t *testing.T, raw []byte) map[model.OID][]byte {
	t.Helper()
	dp, err := DecodePack(raw)
	require.NoError(t, err)
	out := map[model.OID][]byte{}
	for oid, data := range dp.Blobs {
		require.Equal(t, oid, model.ObjectOID(model.BlobType, data, model.SHA1), "object hashes to itself")
		out[oid] = data
	}
	return out
}

// gitIndexPack runs the real client's indexer over a pack: every delta
// must resolve and every object must hash to its name — the oracle for
// "this is a pack git accepts". Not --strict: that is a connectivity check
// against a whole repository, and a chunk is a slice of one.
func gitIndexPack(t *testing.T, name string, raw []byte) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git on this host")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, raw, 0o644))
	cmd := exec.Command("git", "-C", dir, "-c", "core.autocrlf=false", "index-pack", name)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git index-pack --strict %s: %v\n%s", name, err, out)
	}
	idx, err := os.ReadFile(strings.TrimSuffix(path, ".pack") + ".idx")
	require.NoError(t, err)
	require.True(t, IdxNamesPack(idx, model.SHA1, model.OID(PackChecksum(raw))), "git's idx names the pack")
}

// handPack writes a pack with one full blob and n deltas on it, each an
// OFS_DELTA whose base is that first blob — every delta after the first
// chunk boundary has to bring the base along.
func handPack(t *testing.T, base []byte, n int, ref bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	var head [12]byte
	copy(head[:], "PACK")
	binary.BigEndian.PutUint32(head[4:8], 2) // version 2
	binary.BigEndian.PutUint32(head[8:12], uint32(n+1))
	buf.Write(head[:])

	writeHeader := func(typ byte, size int) {
		b := typ<<4 | byte(size&0x0f)
		for s := size >> 4; s != 0; s >>= 7 {
			buf.WriteByte(b | 0x80)
			b = byte(s & 0x7f)
		}
		buf.WriteByte(b)
	}
	writeZ := func(data []byte) {
		zw := zlib.NewWriter(&buf)
		_, _ = zw.Write(data)
		_ = zw.Close()
	}
	writeHeader(packObjBlob, len(base))
	writeZ(base)
	baseAt := int64(12)
	for i := 0; i < n; i++ {
		target := append([]byte(fmt.Sprintf("version %04d of the base\n", i)), base...)
		delta := gitdelta.Diff(base, target)
		if delta == nil || len(delta) >= len(target) {
			t.Fatalf("fixture: delta %d does not compress", i)
		}
		at := int64(buf.Len())
		if ref {
			writeHeader(packObjRef, len(delta))
			rawBase, derr := hex.DecodeString(string(model.ObjectOID(model.BlobType, base, model.SHA1)))
			require.NoError(t, derr)
			buf.Write(rawBase)
		} else {
			writeHeader(packObjOfs, len(delta))
			buf.Write(encodeEntryOffset(at - baseAt))
		}
		writeZ(delta)
	}
	sum := sha1.Sum(buf.Bytes())
	buf.Write(sum[:])
	return buf.Bytes()
}

func TestACutChunkIsAPackOfItsOwn(t *testing.T) {
	raw := deltaPack(t, 400)
	packOID := model.OID(PackChecksum(raw))
	want := objectsOf(t, raw)

	// A fifth of the pack a chunk: several chunks, each under the budget
	// and its copies.
	budget := int64(len(raw)) / 5
	c, cut := cutPack(t, raw, budget, 1<<20)
	require.GreaterOrEqual(t, len(cut.chunks), 4)
	assert.Equal(t, packOID, cut.group, "the chunks are named after the pack they came from")

	seen := map[model.OID]bool{}
	var ownBytes int64
	for i, ch := range cut.chunks {
		out := chunkBytes(t, c, ch)
		// Its trailer is its name, and it is a pack git indexes clean.
		require.NoError(t, verifyPackBytes(ch.oid, out), "chunk %d is not the pack it says", i)
		require.Equal(t, ch.size, int64(len(out)), "chunk %d: planned size is the streamed size", i)
		gitIndexPack(t, fmt.Sprintf("chunk-%02d.pack", i), out)

		// It is self-contained: go-git resolves every delta inside it.
		objs := objectsOf(t, out)
		for oid, data := range objs {
			if !seen[oid] {
				seen[oid] = true
				require.Equal(t, want[oid], data, "chunk %d: object %s differs from the source pack", i, oid)
			}
		}
		for _, e := range ch.own {
			ownBytes += c.end(e) - c.starts[e]
		}
		require.LessOrEqual(t, ch.size, budget+cut.copied, "chunk %d: own bytes under the budget", i)
	}
	assert.Len(t, seen, len(want), "the chunks together hold exactly what the pack held")
	// The own entries are the pack's entries, once; a chunk's bytes are its
	// header, its entries and its trailer (pinned above, planned against
	// streamed). What the cut adds is the copies, counted on their own.
	assert.Equal(t, int64(len(raw))-32, ownBytes, "the own entries are the pack's entries")
	assert.Positive(t, cut.copied, "boundaries were crossed, bases came along")
}

func TestAcrossBoundariesTheBaseTravels(t *testing.T) {
	base := bytes.Repeat([]byte("a base blob of some substance. "), 40)
	raw := handPack(t, base, 60, false)
	baseOID := model.ObjectOID(model.BlobType, base, model.SHA1)
	// The base and a handful of deltas in the first chunk; every later
	// chunk has to bring the base along.
	c, cut := cutPack(t, raw, int64(len(base))+128, 1<<20)
	require.GreaterOrEqual(t, len(cut.chunks), 3)
	baseBytes := c.end(0) - c.starts[0]
	for i, ch := range cut.chunks {
		out := chunkBytes(t, c, ch)
		require.NoError(t, verifyPackBytes(ch.oid, out))
		gitIndexPack(t, fmt.Sprintf("chunk-%02d.pack", i), out)
		objs := objectsOf(t, out)
		require.Contains(t, objs, baseOID, "chunk %d holds the base its deltas are on", i)
		assert.Equal(t, ch.count, len(objs), "chunk %d: one object an entry", i)
		if i > 0 {
			assert.Len(t, ch.own, ch.count-1, "chunk %d: the base came along, nothing else", i)
		}
	}
	// The price: one copy of the base a chunk past the first.
	assert.Equal(t, baseBytes*int64(len(cut.chunks)-1), cut.copied)

	// The deltas still resolve to what they were in the source pack.
	src := objectsOf(t, raw)
	for _, ch := range cut.chunks[1:] {
		for oid, data := range objectsOf(t, chunkBytes(t, c, ch)) {
			assert.Equal(t, src[oid], data, "object %s", oid)
		}
	}
}

// A REF_DELTA on a full object is placeable: the boundary pass hashed the
// full objects, so the base is found by name and copied into the chunk.
// Its header is kept as it is — a name is valid wherever the base sits.
// Real packs look like this: index-pack appends full bases when it fixes
// a thin pack, and every REF_DELTA measured sits on one of them.
func TestARefDeltaOnAFullObjectTravels(t *testing.T) {
	base := bytes.Repeat([]byte("a base with substance. "), 6)
	raw := handPack(t, base, 60, true)
	baseOID := model.ObjectOID(model.BlobType, base, model.SHA1)
	c, cut := cutPack(t, raw, int64(len(base))+128, 1<<20)
	require.GreaterOrEqual(t, len(cut.chunks), 3)
	for i, ch := range cut.chunks {
		out := chunkBytes(t, c, ch)
		require.NoError(t, verifyPackBytes(ch.oid, out))
		gitIndexPack(t, fmt.Sprintf("ref-chunk-%02d.pack", i), out)
		objs := objectsOf(t, out)
		require.Contains(t, objs, baseOID, "chunk %d holds the named base", i)
		assert.Equal(t, ch.count, len(objs))
	}
	src := objectsOf(t, raw)
	for _, ch := range cut.chunks {
		for oid, data := range objectsOf(t, chunkBytes(t, c, ch)) {
			assert.Equal(t, src[oid], data, "object %s", oid)
		}
	}
}

// chainPack is a full blob, an OFS_DELTA on it, and a REF_DELTA on the
// delta — a name that can only be resolved by resolving the delta under it.
func chainPack(t *testing.T) []byte {
	t.Helper()
	b := []byte("the root of a chain, with enough bytes to delta against. ")
	x := append([]byte("X: "), b...)
	y := append([]byte("Y: "), x...)
	dx, dy := gitdelta.Diff(b, x), gitdelta.Diff(x, y)
	require.NotNil(t, dx)
	require.NotNil(t, dy)
	xOID, err := hex.DecodeString(string(model.ObjectOID(model.BlobType, x, model.SHA1)))
	require.NoError(t, err)

	var buf bytes.Buffer
	var head [12]byte
	copy(head[:], "PACK")
	binary.BigEndian.PutUint32(head[4:8], 2)
	binary.BigEndian.PutUint32(head[8:12], 3)
	buf.Write(head[:])
	header := func(typ byte, size int) {
		v := typ<<4 | byte(size&0x0f)
		for s := size >> 4; s != 0; s >>= 7 {
			buf.WriteByte(v | 0x80)
			v = byte(s & 0x7f)
		}
		buf.WriteByte(v)
	}
	z := func(data []byte) {
		zw := zlib.NewWriter(&buf)
		_, _ = zw.Write(data)
		_ = zw.Close()
	}
	header(packObjBlob, len(b))
	z(b)
	baseAt := int64(buf.Len())
	header(packObjOfs, len(dx))
	buf.Write(encodeEntryOffset(baseAt - 12))
	z(dx)
	header(packObjRef, len(dy))
	buf.Write(xOID)
	z(dy)
	sum := sha1.Sum(buf.Bytes())
	buf.Write(sum[:])
	return buf.Bytes()
}

// A REF_DELTA whose base is itself a delta cannot be placed without
// resolving the delta: such a pack is stored whole.
func TestARefDeltaOnADeltaLeavesThePackWhole(t *testing.T) {
	raw := chainPack(t)
	_ = objectsOf(t, raw) // the fixture is a well-formed pack
	f, size := spoolFile(t, raw)
	c, err := newChunker(f, size, model.SHA1, model.OID(PackChecksum(raw)))
	require.NoError(t, err)
	_, err = c.cut(96, 1<<20)
	require.ErrorIs(t, err, errNotChunkable)
}

func TestACopyTooHeavyLeavesThePackWhole(t *testing.T) {
	// Incompressible, so its entry is as heavy as its bytes.
	base := make([]byte, 24<<10)
	for i := range base {
		base[i] = byte(i*7 + i/251)
	}
	for i := len(base) - 1; i > 0; i-- { // a shuffle, so no run of it repeats
		j := (i*31 + 17) % (i + 1)
		base[i], base[j] = base[j], base[i]
	}
	raw := handPack(t, base, 200, false)
	f, size := spoolFile(t, raw)
	c, err := newChunker(f, size, model.SHA1, model.OID(PackChecksum(raw)))
	require.NoError(t, err)
	_, err = c.cut(int64(len(base))/2, int64(len(base))/4)
	require.ErrorIs(t, err, errNotChunkable, "a base too heavy to carry is not carried")
}

func TestAPackThatFitsOneChunkIsNotCut(t *testing.T) {
	raw := handPack(t, bytes.Repeat([]byte("a small base with substance. "), 5), 5, false)
	f, size := spoolFile(t, raw)
	c, err := newChunker(f, size, model.SHA1, model.OID(PackChecksum(raw)))
	require.NoError(t, err)
	_, err = c.cut(int64(len(raw)), 1<<20)
	require.ErrorIs(t, err, errNotChunkable)
}

// TestEntryOffsetsRoundTrip: the cutter's offset encoding is git's — what
// the scanner's decoder reads back — at every boundary where the varint
// grows, and as far as a multi-gigabyte pack needs.
func TestEntryOffsetsRoundTrip(t *testing.T) {
	offs := []int64{1, 2, 127, 128, 129, 16510, 16511, 16512, 2113664, 2113665,
		270549119, 270549120, 1 << 31, (1 << 32) + 12345}
	for _, off := range offs {
		enc := encodeEntryOffset(off)
		got, n, err := parseEntryOffset(enc)
		require.NoError(t, err, "offset %d", off)
		assert.Equal(t, off, got, "offset %d", off)
		assert.Equal(t, len(enc), n, "offset %d: consumed whole", off)
		// go-git's decoder, the one the boundary pass rides.
		r := bytes.NewReader(enc)
		gh, gerr := gitbin.ReadVariableWidthInt(r)
		require.NoError(t, gerr)
		assert.Equal(t, off, gh, "offset %d as go-git reads it", off)
	}
	// A rewritten header parses with the scanner it will be read by.
	raw := handPack(t, bytes.Repeat([]byte("a base with substance. "), 6), 3, false)
	c, cut := cutPack(t, raw, int64(len(raw))/3, 1<<20)
	for _, ch := range cut.chunks {
		sc := packfile.NewScanner(bytes.NewReader(chunkBytes(t, c, ch)))
		_, count, err := sc.Header()
		require.NoError(t, err)
		assert.Equal(t, uint32(ch.count), count)
		for i := uint32(0); i < count; i++ {
			h, err := sc.NextObjectHeader()
			require.NoError(t, err)
			if h.Type == plumbing.OFSDeltaObject {
				assert.True(t, h.OffsetReference < h.Offset, "the base precedes the delta")
				assert.GreaterOrEqual(t, h.OffsetReference, int64(12))
			}
			_, _, err = sc.NextObject(io.Discard)
			require.NoError(t, err)
		}
	}
}
