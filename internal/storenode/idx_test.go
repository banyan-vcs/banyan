package storenode

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// bigPack builds a delta-free pack of n one-line blobs — about 25 bytes an
// object, so 40,000 of them make a pack under 1 MiB and an idx just over
// it. The idx is the one the gateway's ingest writes for that pack. The
// probe is one of the blobs and its content, to read back through the node.
func bigPack(t *testing.T, n int) (pack []byte, packOID model.OID, idx, probeContent []byte, probe model.OID) {
	t.Helper()
	blobs := map[model.OID][]byte{}
	for i := 0; i < n; i++ {
		data := fmt.Appendf(nil, "blob %06d\n", i)
		blobs[model.ObjectOID(model.BlobType, data, model.SHA1)] = data
	}
	var buf bytes.Buffer
	require.NoError(t, storage.EncodePack(&buf, blobs, nil, nil, nil))
	pack = buf.Bytes()

	root := t.TempDir()
	m := meta.NewMemoryMetaStore()
	objs := storage.NewObjectService(m, storage.NewLocalShardStore(root),
		[]storage.Node{{ID: "n1", Local: true}}, model.SHA1)
	ctx := context.Background()
	require.NoError(t, m.CreateRepo(ctx, "r", model.SHA1))
	var err error
	packOID, err = objs.IngestPack(ctx, "r", pack)
	require.NoError(t, err)
	idx, err = os.ReadFile(filepath.Join(root, "r", "packs", string(packOID[:2]), "pack-"+string(packOID)+".idx"))
	require.NoError(t, err)
	for oid, content := range blobs {
		probe, probeContent = oid, content
		break
	}
	return pack, packOID, idx, probeContent, probe
}

func servingNode(t *testing.T) (root string, hs *httptest.Server) {
	t.Helper()
	root = t.TempDir()
	node := New("s1", root, "http://127.0.0.1:1", "127.0.0.1:1")
	mux := http.NewServeMux()
	node.Register(mux)
	hs = httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	return root, hs
}

// TestABigPackLandsWithItsIdx (T231): a pack's idx used to ride the PUT's
// X-Banyan-Idx header, base64 on one line. net/http caps a request's
// headers at 1 MiB by default, so a pack of more than about 28,000 objects
// was refused whole on the cluster wire. The idx now travels as a body and
// lands beside the pack: the node answers single-object reads for it and
// hands the idx back.
func TestABigPackLandsWithItsIdx(t *testing.T) {
	pack, packOID, idx, want, probe := bigPack(t, 40_000)
	require.Greater(t, len(idx), 1<<20, "the fixture's idx must exceed the request-header cap")
	root, hs := servingNode(t)
	n := storage.NewNodeClient(hs.URL)

	require.NoError(t, n.PutPack(t.Context(), "r", packOID, pack, idx))

	typ, data, err := n.GetObject(t.Context(), "r", packOID, probe, model.SHA1)
	require.NoError(t, err, "the landed idx must serve single-object reads")
	assert.Equal(t, model.BlobType, typ)
	assert.Equal(t, want, data)
	landed, err := os.ReadFile(filepath.Join(root, "r", "packs", string(packOID[:2]), "pack-"+string(packOID)+".idx"))
	require.NoError(t, err)
	assert.Equal(t, idx, landed, "one file on disk, the idx whole")

	got, err := n.GetIdx(t.Context(), "r", packOID)
	require.NoError(t, err)
	assert.Equal(t, idx, got)
}

// The idx endpoint answers by the warehouse's rules (T226): the method is
// settled, an idx nobody's pack answers to is refused, and a missing idx
// is a 404 — the answer a replica-copying reconciler reads as "none".
func TestTheIdxEndpointRefusesWhatItCannotPair(t *testing.T) {
	pack, packOID, idx, _, _ := bigPack(t, 3)
	_, hs := servingNode(t)
	n := storage.NewNodeClient(hs.URL)

	call := func(method, path string, body []byte) (int, string) {
		req, err := http.NewRequest(method, hs.URL+path, bytes.NewReader(body))
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, string(raw)
	}
	path := "/internal/pack/idx?repo=r&oid=" + string(packOID)

	status, body := call(http.MethodPost, path, idx)
	assert.Equal(t, http.StatusMethodNotAllowed, status)
	assert.Equal(t, "PUT or GET\n", body)

	// An idx is landed after its pack; with no pack beside it there is
	// nothing for it to name.
	status, _ = call(http.MethodPut, path, idx)
	assert.Equal(t, http.StatusBadRequest, status, "no pack landed yet")

	require.NoError(t, n.PutPack(t.Context(), "r", packOID, pack, nil))

	// An idx whose trailer names another pack would make single-object
	// reads of this pack fail one object at a time; it is refused.
	alien := bytes.Clone(idx)
	alien[len(alien)-2*20] ^= 0xff // the trailer's pack checksum, one byte off
	status, body = call(http.MethodPut, path, alien)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, "trailer does not name the pack")

	status, body = call(http.MethodPut, path, idx)
	assert.Equal(t, http.StatusOK, status, body)

	_, err := n.GetIdx(t.Context(), "r", "other")
	require.ErrorIs(t, err, model.ErrObjectNotFound, "a pack without an idx answers not-found")
}

// TestANodeWritesTheIdxForThePackItLands (T237): a gateway that sends no
// idx asks for one with X-Banyan-Idx: build. The node lands the pack, then
// writes the idx from the bytes on its disk — the hashes, offsets and crcs
// are taken here, where the bytes are — and answers ok. The status goes out
// before the pass: it takes minutes for a large pack, and no client should
// hold a status line that long. A pack the pass refuses leaves nothing
// behind; a gateway that sends no idx and asks for none gets none.
func TestANodeWritesTheIdxForThePackItLands(t *testing.T) {
	pack, packOID, _, want, probe := bigPack(t, 50)
	root, hs := servingNode(t)
	n := storage.NewNodeClient(hs.URL)
	idxPath := filepath.Join(root, "r", "packs", string(packOID[:2]), "pack-"+string(packOID)+".idx")
	open := func() (io.Reader, error) { return bytes.NewReader(pack), nil }

	require.NoError(t, n.PutPackBuild(t.Context(), "r", packOID, int64(len(pack)), open))
	landed, err := os.ReadFile(idxPath)
	require.NoError(t, err, "the idx landed beside the pack")
	assert.True(t, storage.IdxNamesPack(landed, model.SHA1, packOID), "and names it")
	typ, data, err := n.GetObject(t.Context(), "r", packOID, probe, model.SHA1)
	require.NoError(t, err, "the node's own idx serves single-object reads")
	assert.Equal(t, model.BlobType, typ)
	assert.Equal(t, want, data)

	// The same pack again: landed, and the idx already there is the idx.
	st, err := os.Stat(idxPath)
	require.NoError(t, err)
	require.NoError(t, n.PutPackBuild(t.Context(), "r", packOID, int64(len(pack)), open))
	again, err := os.Stat(idxPath)
	require.NoError(t, err)
	assert.Equal(t, st.ModTime(), again.ModTime(), "an idx is written once")

	// A pack whose header counts one entry more than it carries: the
	// trailer is recomputed to match, so the landing check passes and only
	// the pass can refuse it. The node says so and keeps nothing of it.
	bad := bytes.Clone(pack)
	binary.BigEndian.PutUint32(bad[8:12], binary.BigEndian.Uint32(bad[8:12])+1)
	sum := sha1.Sum(bad[:len(bad)-20])
	copy(bad[len(bad)-20:], sum[:])
	badOID := model.OID(hex.EncodeToString(sum[:]))
	err = n.PutPackBuild(t.Context(), "r", badOID, int64(len(bad)), func() (io.Reader, error) { return bytes.NewReader(bad), nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "idx not written: error: pack "+string(badOID))
	_, statErr := os.Stat(filepath.Join(root, "r", "packs", string(badOID[:2]), "pack-"+string(badOID)+".pack"))
	assert.True(t, os.IsNotExist(statErr), "a refused pack leaves no bytes")

	// Without the request the node builds nothing: a gateway of an earlier
	// release that sends no idx gets the landing it always got.
	other, otherOID, _, _, otherProbe := bigPack(t, 5)
	require.NoError(t, n.PutPack(t.Context(), "r", otherOID, other, nil))
	_, _, err = n.GetObject(t.Context(), "r", otherOID, otherProbe, model.SHA1)
	assert.Error(t, err, "no idx, no single-object read")
}

// TestTheIdxBuildEndpointRepairsACopy (T238): the node writes the idx for a
// pack it already holds and answers it; a pack it does not hold is a 404.
func TestTheIdxBuildEndpointRepairsACopy(t *testing.T) {
	pack, packOID, gatewayIdx, _, _ := bigPack(t, 5)
	root, hs := servingNode(t)
	n := storage.NewNodeClient(hs.URL)
	// A copy from before idx files: the pack without its idx.
	store := storage.NewLocalShardStore(root)
	require.NoError(t, store.PutPack("r", packOID, pack, nil))

	_, err := n.BuildIdx(t.Context(), "r", packOID)
	require.NoError(t, err)
	idx, err := os.ReadFile(filepath.Join(root, "r", "packs", string(packOID[:2]), "pack-"+string(packOID)+".idx"))
	require.NoError(t, err)
	assert.True(t, storage.IdxNamesPack(idx, model.SHA1, packOID))
	// The node's own idx is the gateway's, to the byte: one pass over the
	// same bytes, the same writer.
	assert.Equal(t, gatewayIdx, idx)

	_, err = n.BuildIdx(t.Context(), "r", model.OID("0123456789012345678901234567890123456789"))
	assert.ErrorIs(t, err, model.ErrObjectNotFound, "no pack, no idx")
}
