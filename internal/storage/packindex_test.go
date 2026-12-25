package storage

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// deltaPack is a pack with OFS deltas in it: versions of one text, close
// enough for the encoder to deltify most of them.
func deltaPack(t *testing.T, versions int) []byte {
	t.Helper()
	blobs := map[model.OID][]byte{}
	line := bytes.Repeat([]byte("the quick brown fox jumps over the lazy dog. "), 12)
	for i := 0; i < versions; i++ {
		data := append([]byte(fmt.Sprintf("version %04d\n", i)), line...)
		blobs[model.ObjectOID(model.BlobType, append(data, []byte(fmt.Sprintf("tail %d", i))...), model.SHA1)] = append(data, []byte(fmt.Sprintf("tail %d", i))...)
	}
	var buf bytes.Buffer
	require.NoError(t, EncodePackDelta(&buf, blobs, nil, nil, nil))
	types, err := ScanObjectTypes(buf.Bytes())
	require.NoError(t, err)
	deltas := 0
	for _, typ := range types {
		if typ != model.BlobType {
			deltas++
		}
	}
	require.Greater(t, deltas, versions/2, "the fixture must be mostly deltas")
	return buf.Bytes()
}

// packObjectSet is what a pack holds, by its own decode.
func packObjectSet(t *testing.T, pack []byte) map[model.OID]bool {
	t.Helper()
	dp, err := DecodePack(pack)
	require.NoError(t, err)
	out := map[model.OID]bool{}
	for _, oid := range dp.Order {
		out[oid] = true
	}
	return out
}

func typedBlobs(set map[model.OID]bool) map[model.OID]model.ObjectType {
	out := make(map[model.OID]model.ObjectType, len(set))
	for oid := range set {
		out[oid] = model.BlobType
	}
	return out
}

// oidsOf lists a set's members, for the calls that take a slice.
func oidsOf(set map[model.OID]bool) []model.OID {
	out := make([]model.OID, 0, len(set))
	for oid := range set {
		out = append(out, oid)
	}
	return out
}

// TestAHolderWritesTheIdxForThePackItLands (T237): a spooled pack's idx is
// written where the pack lands, from its bytes, and the objects it names
// are what gets registered. The offsets must be the pack's own: every
// object is read back at the offset the idx gives.
func TestAHolderWritesTheIdxForThePackItLands(t *testing.T) {
	ctx := t.Context()
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(ctx, "r", model.SHA1))
	root := t.TempDir()
	local := NewLocalShardStore(root)
	svc := NewObjectService(ms, local, []Node{{ID: "n1", Local: true}}, model.SHA1)
	pack := deltaPack(t, 60)
	packOID := model.OID(PackChecksum(pack))
	want := packObjectSet(t, pack)
	path, size := spool(t, pack)

	p, err := svc.StagePackFile(ctx, "r", path, size)
	require.NoError(t, err)
	assert.Equal(t, packOID, p.OID(), "the spool's trailer is the pack's name")

	idx, err := local.ReadIdx("r", packOID)
	require.NoError(t, err, "the holder wrote the idx beside the pack")
	pi, err := DecodeIdx(idx, model.SHA1)
	require.NoError(t, err)
	assert.Len(t, pi.Entries, len(want), "one entry an object")
	for oid := range want {
		typ, data, err := ExtractObject(pack, pi, model.SHA1, oid)
		require.NoError(t, err, "object %s reads at the offset the idx gives", oid)
		assert.Equal(t, model.BlobType, typ)
		assert.Equal(t, oid, model.ObjectOID(model.BlobType, data, model.SHA1))
	}

	// What the idx names is what the registry locates, at the pack; landed,
	// the pack is served whole.
	locs, err := ms.LocateObjects(ctx, "r", oidsOf(want))
	require.NoError(t, err)
	assert.Len(t, locs, len(want))
	for oid, loc := range locs {
		assert.Equal(t, packOID, loc.PackOID, "object %s", oid)
	}
	require.NoError(t, p.Commit(ctx))
	_, ok := svc.ExactPackHit("r", typedBlobs(want))
	assert.True(t, ok, "a landed pack is served whole")
}

// stubRefs answers the two refs calls a placement makes: the health view
// and the per-repo replica target.
func stubRefs(t *testing.T, nodes ...meta.NodeInfo) *meta.RefsClient {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/health/nodes", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"nodes": nodes})
	})
	mux.HandleFunc("/internal/meta/get-placement", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"replicas": 0})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return meta.NewRefsClient(srv.URL)
}

// nodeStub is a storage node's pack surface for a test. build says whether
// it writes its own idx (a node of this release) or answers 404 to anything
// about one (a node from before). It records what it was asked.
type nodeStub struct {
	addr  string
	root  string
	build bool

	mu   sync.Mutex
	seen []string
	idx  []byte // what a building stub wrote, or what an old one received
}

func newNodeStub(t *testing.T, build bool) *nodeStub {
	t.Helper()
	n := &nodeStub{root: t.TempDir(), build: build}
	store := NewLocalShardStore(n.root)
	land := func(w http.ResponseWriter, repo string, oid model.OID, raw []byte) bool {
		p := store.packPath(repo, oid)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return false
		}
		if err := os.WriteFile(p, raw, 0o644); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return false
		}
		return true
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/pack", func(w http.ResponseWriter, r *http.Request) {
		repo, oid := r.URL.Query().Get("repo"), model.OID(r.URL.Query().Get("oid"))
		raw, _ := io.ReadAll(r.Body)
		n.note(fmt.Sprintf("PUT %s idx=%t", oid, r.Header.Get("X-Banyan-Idx") != ""))
		if !land(w, repo, oid, raw) {
			return
		}
		if r.Header.Get("X-Banyan-Idx") == IdxBuildHeader && n.build {
			w.WriteHeader(http.StatusOK)
			idx, err := store.BuildIdx(repo, oid)
			if err != nil {
				fmt.Fprintf(w, "error: %v\n", err)
				return
			}
			n.mu.Lock()
			n.idx = idx
			n.mu.Unlock()
			fmt.Fprint(w, IdxBuildOK)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/internal/pack/idx", func(w http.ResponseWriter, r *http.Request) {
		repo, oid := r.URL.Query().Get("repo"), model.OID(r.URL.Query().Get("oid"))
		raw, _ := io.ReadAll(r.Body)
		if !n.build {
			if r.Method == http.MethodPut {
				n.note("IDX refused")
			}
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodGet {
			idx, err := os.ReadFile(store.idxPath(repo, oid))
			if err != nil {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(idx)
			return
		}
		n.note(fmt.Sprintf("IDX %d", len(raw)))
		n.mu.Lock()
		n.idx = raw
		n.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	n.addr = strings.TrimPrefix(srv.URL, "http://")
	return n
}

func (n *nodeStub) note(s string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.seen = append(n.seen, s)
}

func (n *nodeStub) notes() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.seen...)
}

func scatteredOver(t *testing.T, replicas int, nodes ...*nodeStub) *ScatteredStore {
	t.Helper()
	infos := make([]meta.NodeInfo, 0, len(nodes))
	for _, n := range nodes {
		infos = append(infos, meta.NodeInfo{ID: n.addr, Addr: n.addr, State: "healthy"})
	}
	ss := NewScatteredStore(stubRefs(t, infos...), replicas, "quorum")
	ss.healthy = infos
	ss.healthyAt = time.Now()
	ss.healthyTTL = time.Hour
	return ss
}

func openBytes(b []byte) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
}

// TestTheIdxIsReadFromAHolderNotBuiltHere (T237): a holder of this release
// writes the idx for the copy it lands, and the gateway reads one back. No
// idx travels from the gateway, and none is written twice.
func TestTheIdxIsReadFromAHolderNotBuiltHere(t *testing.T) {
	pack := deltaPack(t, 40)
	packOID := model.OID(PackChecksum(pack))
	node := newNodeStub(t, true)
	ss := scatteredOver(t, 1, node)

	holders, idx, err := ss.PutPackIndexed(t.Context(), "r", packOID, int64(len(pack)), openBytes(pack))
	require.NoError(t, err)
	assert.Equal(t, []string{node.addr}, holders)
	require.NotNil(t, idx, "the holder's idx came back")
	assert.True(t, IdxNamesPack(idx, model.SHA1, packOID))
	assert.Equal(t, node.idx, idx)
	assert.Equal(t, []string{fmt.Sprintf("PUT %s idx=true", packOID)}, node.notes(), "one PUT; the idx was neither sent nor pushed")

	objects, err := idxOIDs(idx, model.SHA1, packOID)
	require.NoError(t, err)
	assert.Len(t, objects, len(packObjectSet(t, pack)))
}

// TestAnOldNodeLeavesTheIdxToTheGateway (T237): a node from before idx
// building lands the pack and answers 404 to everything about an idx. The
// gateway makes the pass itself, as it always did, and offers the idx; a
// holder that refuses it keeps a copy that reads whole.
func TestAnOldNodeLeavesTheIdxToTheGateway(t *testing.T) {
	pack := deltaPack(t, 40)
	packOID := model.OID(PackChecksum(pack))
	node := newNodeStub(t, false)
	ss := scatteredOver(t, 1, node)

	holders, idx, err := ss.PutPackIndexed(t.Context(), "r", packOID, int64(len(pack)), openBytes(pack))
	require.NoError(t, err)
	assert.Equal(t, []string{node.addr}, holders, "the pack is on the node either way")
	assert.Nil(t, idx, "no holder wrote an idx")
	assert.Equal(t, []string{fmt.Sprintf("PUT %s idx=true", packOID)}, node.notes(), "nothing was offered yet")

	// The service's fallback: the pass writes the idx here, and it is sent.
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(t.Context(), "r", model.SHA1))
	svc := NewObjectServiceWithBackend(ms, ss, model.SHA1)
	path, size := spool(t, pack)
	p, err := svc.StagePackFile(t.Context(), "r", path, size)
	require.NoError(t, err)
	locs, err := ms.LocateObjects(t.Context(), "r", oidsOf(packObjectSet(t, pack)))
	require.NoError(t, err)
	require.Len(t, locs, len(packObjectSet(t, pack)), "registered from the idx written here")
	for _, loc := range locs {
		require.Equal(t, p.OID(), loc.PackOID)
	}
	assert.Contains(t, node.notes(), "IDX refused", "the idx was offered to the old node")
}

// TestAPackANodeCannotIndexIsTakenBack (T237): the verdict of a build PUT
// rides the body, and a node that could not index the pack names the reason.
func TestAPackANodeCannotIndexIsTakenBack(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "error: pack 0123: index pack: entry 20 header: unexpected EOF\n")
	}))
	t.Cleanup(srv.Close)
	n := NewNodeClient(srv.URL)
	err := n.PutPackBuild(t.Context(), "r", model.OID("0123456789012345678901234567890123456789"), 4,
		func() (io.Reader, error) { return strings.NewReader("PACK"), nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "idx not written: error: pack 0123: index pack")
}

// TestSpoolOIDReadsTheTwoEnds: a spooled pack is named by its trailer and
// its header says whether anything is in it — no pass over the bytes.
func TestSpoolOIDReadsTheTwoEnds(t *testing.T) {
	pack := deltaPack(t, 5)
	path, size := spool(t, pack)
	oid, empty, err := spoolOID(path, size, model.SHA1)
	require.NoError(t, err)
	assert.Equal(t, model.OID(PackChecksum(pack)), oid)
	assert.False(t, empty)

	empty0 := encodeTestPack(t)
	path, size = spool(t, empty0)
	oid, empty, err = spoolOID(path, size, model.SHA1)
	require.NoError(t, err)
	assert.True(t, empty, "the header's count is what says empty")
	assert.Equal(t, model.OID(PackChecksum(empty0)), oid)

	_, _, err = spoolOID(path, int64(size)-3, model.SHA1)
	assert.Error(t, err, "a file too short to be a pack")
}
