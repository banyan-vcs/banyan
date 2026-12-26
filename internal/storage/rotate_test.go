package storage

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// readStub is a storage node's read surface for a test: it holds one pack
// with its idx and counts what it is asked, by method. broken makes it
// refuse the pack itself, as a node whose copy cannot be opened would.
type readStub struct {
	addr   string
	mu     sync.Mutex
	broken bool
	hits   map[string]int
}

func newReadStub(t *testing.T, pack []byte, objects map[model.OID][]byte) *readStub {
	t.Helper()
	n := &readStub{hits: map[string]int{}}
	packOID := model.OID(PackChecksum(pack))
	store := NewLocalShardStore(t.TempDir())
	require.NoError(t, store.PutPack("r", packOID, pack, nil))
	idx, err := store.BuildIdx("r", packOID)
	require.NoError(t, err)
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/pack", func(w http.ResponseWriter, r *http.Request) {
		n.note(r.Method)
		if n.refuses() {
			http.Error(w, "cannot open the pack", http.StatusInternalServerError)
			return
		}
		switch r.Method {
		case http.MethodHead:
			w.Header().Set("Content-Length", strconv.Itoa(len(pack)))
		case http.MethodGet:
			_, _ = w.Write(pack)
		default:
			http.Error(w, "HEAD or GET", http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/internal/pack/idx", func(w http.ResponseWriter, _ *http.Request) {
		n.note("IDX")
		_, _ = w.Write(idx)
	})
	mux.HandleFunc("/internal/object", func(w http.ResponseWriter, r *http.Request) {
		n.note("OBJECT")
		data, ok := objects[model.OID(r.URL.Query().Get("oid"))]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Banyan-Type", "blob")
		_, _ = w.Write(data)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	n.addr = strings.TrimPrefix(srv.URL, "http://")
	return n
}

func (n *readStub) note(what string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.hits[what]++
}

func (n *readStub) refuses() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.broken
}

func (n *readStub) setBroken(on bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.broken = on
}

// asked answers how many reads of each kind the node has had so far.
func (n *readStub) asked() map[string]int {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make(map[string]int, len(n.hits))
	for k, v := range n.hits {
		out[k] = v
	}
	return out
}

// scatteredOverReads is a gateway backend whose health view is exactly
// these nodes, for an hour: no refs round trip while the test runs.
func scatteredOverReads(t *testing.T, nodes ...*readStub) *ScatteredStore {
	t.Helper()
	infos := make([]meta.NodeInfo, 0, len(nodes))
	for _, n := range nodes {
		infos = append(infos, meta.NodeInfo{ID: n.addr, Addr: n.addr, State: "healthy"})
	}
	ss := NewScatteredStore(stubRefs(t, infos...), len(nodes), "quorum")
	ss.healthy = infos
	ss.healthyAt = time.Now()
	ss.healthyTTL = time.Hour
	return ss
}

// TestRotateAnswersTheHoldersInTurn (T244): the order to try a block's
// holders starts at the k-th and wraps around; one holder is its own order.
func TestRotateAnswersTheHoldersInTurn(t *testing.T) {
	holders := []string{"a", "b", "c"}
	assert.Equal(t, []string{"a", "b", "c"}, rotate(holders, 0))
	assert.Equal(t, []string{"b", "c", "a"}, rotate(holders, 1))
	assert.Equal(t, []string{"c", "a", "b"}, rotate(holders, 2))
	assert.Equal(t, []string{"b", "c", "a"}, rotate(holders, 7), "the count is taken modulo the holders")
	assert.Equal(t, []string{"only"}, rotate([]string{"only"}, 5))
	// A name's leading digits decide: an object name is a hash, they are
	// uniform; anything that does not read as one starts at the first.
	assert.Equal(t, uint64(0), whereToStart("0000000000000000000000000000000000000000"))
	assert.Equal(t, uint64(1), whereToStart("0000000000000001000000000000000000000000"))
	assert.Equal(t, uint64(0xabcdef0123456789), whereToStart("abcdef0123456789ffffffffffffffffffffffff"))
	assert.Equal(t, uint64(0), whereToStart("not-a-name"))
	assert.Equal(t, uint64(0), whereToStart(""))
}

// TestReadsRotateOverABlocksHolders (T244): a block's reads do not all
// start at its first holder. Whole-pack reads take the holders in turn;
// single-object reads start by the object's name, so one object keeps
// coming from the same holder and a pack's objects spread over them. A
// holder out of the health view is skipped, and a holder that cannot serve
// the pack is fallen through from — every read still ends on a good copy.
func TestReadsRotateOverABlocksHolders(t *testing.T) {
	base := bytes.Repeat([]byte("a base blob of some substance. "), 40)
	pack := handPack(t, base, 90, false)
	packOID := model.OID(PackChecksum(pack))
	objects := objectsOf(t, pack)
	a := newReadStub(t, pack, objects)
	b := newReadStub(t, pack, objects)
	c := newReadStub(t, pack, objects)
	ss := scatteredOverReads(t, a, b, c)
	holders := []string{a.addr, b.addr, c.addr}
	nodes := []*readStub{a, b, c}
	ctx := t.Context()
	// served is what each holder has been asked of one kind since the
	// last snapshot.
	var last []map[string]int
	snapshot := func() {
		last = nil
		for _, n := range nodes {
			last = append(last, n.asked())
		}
	}
	served := func(kind string) []int {
		out := make([]int, len(nodes))
		for i, n := range nodes {
			out[i] = n.asked()[kind] - last[i][kind]
		}
		return out
	}
	snapshot()

	// Six streams of the pack: two from each holder, in turn.
	for i := 0; i < 6; i++ {
		rc, _, err := ss.OpenPack(ctx, "r", packOID, holders)
		require.NoError(t, err)
		require.NoError(t, rc.Close())
	}
	assert.Equal(t, []int{2, 2, 2}, served("GET"), "the streams are spread over the holders")
	// The size probe and the idx read take the holders in turn as well.
	for i := 0; i < 3; i++ {
		_, err := ss.PackSize(ctx, "r", packOID, holders)
		require.NoError(t, err)
		idx, err := ss.PackIdx(ctx, "r", packOID, holders)
		require.NoError(t, err)
		assert.True(t, IdxNamesPack(idx, model.SHA1, packOID))
	}
	assert.Equal(t, []int{1, 1, 1}, served("HEAD"))
	assert.Equal(t, []int{1, 1, 1}, served("IDX"))

	// Single-object reads: every object of the pack, each once.
	var oids []model.OID
	for oid := range objects {
		oids = append(oids, oid)
	}
	for _, oid := range oids {
		typ, data, err := ss.GetObject(ctx, "r", packOID, oid, holders, model.SHA1)
		require.NoError(t, err)
		require.Equal(t, model.BlobType, typ)
		require.Equal(t, objects[oid], data)
	}
	spread := served("OBJECT")
	assert.Equal(t, len(oids), spread[0]+spread[1]+spread[2], "each object read once")
	for _, got := range spread {
		assert.GreaterOrEqual(t, got, 10, "a pack's objects spread over its holders: %v", spread)
	}
	// The same object keeps coming from the holder that has it warm.
	snapshot()
	for i := 0; i < 2; i++ {
		_, _, err := ss.GetObject(ctx, "r", packOID, oids[0], holders, model.SHA1)
		require.NoError(t, err)
	}
	again := served("OBJECT")
	assert.Equal(t, 2, again[0]+again[1]+again[2], "two reads")
	for _, got := range again {
		assert.True(t, got == 0 || got == 2, "both reads of one object came from one holder: %v", again)
	}

	// A holder out of the health view is skipped: the reads that would
	// have started there go on to the next one.
	snapshot()
	all := ss.healthy
	ss.healthy = all[:2]
	for i := 0; i < 6; i++ {
		raw, err := ss.GetPack(ctx, "r", packOID, holders)
		require.NoError(t, err)
		require.Equal(t, pack, raw)
	}
	assert.Equal(t, []int{4, 2, 0}, served("GET"), "the third holder is not in the view")

	// A holder that cannot open the pack is fallen through from.
	snapshot()
	ss.healthy = all
	b.setBroken(true)
	for i := 0; i < 6; i++ {
		rc, _, err := ss.OpenPack(ctx, "r", packOID, holders)
		require.NoError(t, err, "every stream still ends on a good copy")
		require.NoError(t, rc.Close())
	}
	assert.Equal(t, []int{2, 2, 4}, served("GET"), "the reads that start at the broken holder land on the next")
}
