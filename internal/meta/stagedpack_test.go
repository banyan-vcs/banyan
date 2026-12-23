package meta

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/model"
)

// runStagedPacks pins a received pack's quarantine on one store
// (docs/storage/distribution.md §5): staged is readable by every request
// and invisible to the maintenance that lists packs; commit takes over the
// rows that still point at staged packs and leaves live ones; drop removes
// the pack and only its own rows. The interleavings of two pushes carrying
// the same new object are the heart of it — whichever settles first, the
// other's reference survives.
func runStagedPacks(t *testing.T, m MetaStore) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, m.CreateRepo(ctx, "qs", model.SHA1))
	require.NoError(t, m.PutPack(ctx, "qs", "L", []model.OID{"l1", "x"}, []string{"n1"}))

	where := func(oid model.OID) model.OID {
		t.Helper()
		locs, err := m.LocateObjects(ctx, "qs", []model.OID{oid})
		require.NoError(t, err)
		return locs[oid].PackOID
	}
	listed := func() map[model.OID]bool {
		t.Helper()
		packs, err := m.ListPacks(ctx, "qs")
		require.NoError(t, err)
		out := map[model.OID]bool{}
		for _, p := range packs {
			out[p.PackOID] = true
		}
		return out
	}
	stagedNow := func() []model.OID {
		t.Helper()
		out, err := m.StagedPacks(ctx, "qs")
		require.NoError(t, err)
		return out
	}

	// Staged: located and readable, not one of the repository's packs. An
	// object the repository already locates keeps its row.
	staged, err := m.StagePack(ctx, "qs", "S1", []model.OID{"s1", "x"}, []string{"n1", "n2"})
	require.NoError(t, err)
	require.True(t, staged)
	assert.Equal(t, model.OID("S1"), where("s1"))
	assert.Equal(t, model.OID("L"), where("x"), "a live location is not taken over")
	info, err := m.GetPack(ctx, "qs", "S1")
	require.NoError(t, err)
	assert.Equal(t, []string{"n1", "n2"}, info.Nodes)
	assert.False(t, listed()["S1"], "maintenance does not see a staged pack")
	assert.Equal(t, []model.OID{"S1"}, stagedNow())

	// A pack of the repository's is not staged: a ref may name it.
	require.ErrorIs(t, m.DropStagedPack(ctx, "qs", "L"), ErrPackNotStaged)

	// Dropped: its rows go, live rows stay. Dropping twice is nothing.
	require.NoError(t, m.DropStagedPack(ctx, "qs", "S1"))
	assert.Zero(t, where("s1"))
	assert.Equal(t, model.OID("L"), where("x"))
	_, err = m.GetPack(ctx, "qs", "S1")
	require.ErrorIs(t, err, ErrPackNotFound)
	assert.Empty(t, stagedNow())
	require.NoError(t, m.DropStagedPack(ctx, "qs", "S1"))

	// Two pushes carrying the same new object. The first staged owns the row.
	// (a) The first is accepted, the second declined: the second's drop
	//     takes nothing the first's ref names.
	_, err = m.StagePack(ctx, "qs", "A", []model.OID{"a1", "x2"}, []string{"n1"})
	require.NoError(t, err)
	_, err = m.StagePack(ctx, "qs", "B", []model.OID{"b1", "x2"}, []string{"n2"})
	require.NoError(t, err)
	require.Equal(t, model.OID("A"), where("x2"))
	owned, err := m.CommitPack(ctx, "qs", "A", []model.OID{"a1", "x2"})
	require.NoError(t, err)
	require.True(t, owned)
	require.NoError(t, m.DropStagedPack(ctx, "qs", "B"))
	assert.Equal(t, model.OID("A"), where("x2"))
	assert.Equal(t, model.OID("A"), where("a1"))
	assert.Zero(t, where("b1"))
	assert.True(t, listed()["A"] && !listed()["B"])

	// (b) The first is dropped before the second is accepted: the second's
	//     commit finds the row gone and writes its own.
	_, err = m.StagePack(ctx, "qs", "C", []model.OID{"c1", "x3"}, []string{"n1"})
	require.NoError(t, err)
	_, err = m.StagePack(ctx, "qs", "D", []model.OID{"d1", "x3"}, []string{"n2"})
	require.NoError(t, err)
	require.NoError(t, m.DropStagedPack(ctx, "qs", "C"))
	assert.Zero(t, where("x3"))
	owned, err = m.CommitPack(ctx, "qs", "D", []model.OID{"d1", "x3"})
	require.NoError(t, err)
	require.True(t, owned)
	assert.Equal(t, model.OID("D"), where("x3"))
	assert.Equal(t, model.OID("D"), where("d1"))
	assert.Zero(t, where("c1"))

	// (c) The second is accepted while the first is still staged, then the
	//     first is declined: the commit took the row over from the staged
	//     pack, so the drop leaves the accepted reference alone.
	_, err = m.StagePack(ctx, "qs", "E", []model.OID{"e1", "x4"}, []string{"n1"})
	require.NoError(t, err)
	_, err = m.StagePack(ctx, "qs", "F", []model.OID{"f1", "x4"}, []string{"n2"})
	require.NoError(t, err)
	_, err = m.CommitPack(ctx, "qs", "F", []model.OID{"f1", "x4"})
	require.NoError(t, err)
	require.NoError(t, m.DropStagedPack(ctx, "qs", "E"))
	assert.Equal(t, model.OID("F"), where("x4"), "the accepted push keeps the object")
	assert.Zero(t, where("e1"))

	// (d) Both accepted, the second first: a row at a live pack stays
	//     there, and the first's commit owns what is its own.
	_, err = m.StagePack(ctx, "qs", "G", []model.OID{"g1", "x5"}, []string{"n1"})
	require.NoError(t, err)
	_, err = m.StagePack(ctx, "qs", "H", []model.OID{"h1", "x5"}, []string{"n2"})
	require.NoError(t, err)
	_, err = m.CommitPack(ctx, "qs", "H", []model.OID{"h1", "x5"})
	require.NoError(t, err)
	owned, err = m.CommitPack(ctx, "qs", "G", []model.OID{"g1", "x5"})
	require.NoError(t, err)
	require.True(t, owned)
	assert.Equal(t, model.OID("H"), where("x5"))
	assert.Equal(t, model.OID("G"), where("g1"))
	require.ErrorIs(t, m.DropStagedPack(ctx, "qs", "H"), ErrPackNotStaged)
	assert.Equal(t, model.OID("H"), where("x5"))

	// A pack every object of which the repository already had owns nothing:
	// the registry keeps nothing of it, and it cannot be landed afterwards.
	_, err = m.StagePack(ctx, "qs", "R", []model.OID{"x"}, []string{"n2"})
	require.NoError(t, err)
	owned, err = m.CommitPack(ctx, "qs", "R", []model.OID{"x"})
	require.NoError(t, err)
	assert.False(t, owned, "bytes without a purpose")
	assert.Equal(t, model.OID("L"), where("x"))
	_, err = m.GetPack(ctx, "qs", "R")
	require.ErrorIs(t, err, ErrPackNotFound, "neither staged nor the repository's")
	assert.Empty(t, stagedNow())
	_, err = m.CommitPack(ctx, "qs", "R", []model.OID{"x"})
	require.ErrorIs(t, err, ErrPackNotFound)
	require.NoError(t, m.DropStagedPack(ctx, "qs", "R"), "nothing left to forget is not an error")

	// A pack committed already is left as it is: a retried landing owns.
	owned, err = m.CommitPack(ctx, "qs", "A", []model.OID{"a1", "x2"})
	require.NoError(t, err)
	assert.True(t, owned)
	assert.Equal(t, model.OID("A"), where("x2"))
	assert.True(t, listed()["A"])

	// A dropped pack cannot be committed.
	_, err = m.StagePack(ctx, "qs", "S9", []model.OID{"s9"}, []string{"n1"})
	require.NoError(t, err)
	require.NoError(t, m.DropStagedPack(ctx, "qs", "S9"))
	_, err = m.CommitPack(ctx, "qs", "S9", []model.OID{"s9"})
	require.ErrorIs(t, err, ErrPackNotFound)

	// A pack nobody holds is refused, as PutPack refuses one.
	_, err = m.StagePack(ctx, "qs", "S0", []model.OID{"s0"}, nil)
	require.Error(t, err)
	assert.Empty(t, stagedNow())
}

// A gateway upgrades before the refs service does (docs/storage/ha.md §9).
// The refs of an earlier release has no staging endpoint: its bare 404
// sends the client the old way, the pack is registered outright, and the
// caller settles nothing. Any other failure stays a failure.
func TestStagePackFallsBackToAnOlderRefs(t *testing.T) {
	back := NewMemoryMetaStore()
	ctx := t.Context()
	require.NoError(t, back.CreateRepo(ctx, "r", model.SHA1))
	objects := []model.OID{"o1", "o2"}

	for name, limited := range map[string]bool{"this release": false, "earlier release": true} {
		var asked atomic.Int32
		full := http.NewServeMux()
		MountRPC(full, back)
		inner := full
		if limited {
			inner = http.NewServeMux()
			inner.Handle(epPutPack.path, full)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == epPutPack.path {
				asked.Add(1)
			}
			inner.ServeHTTP(w, r)
		}))
		staged, err := (&RemoteMeta{Refs: NewRefsClient(srv.URL)}).StagePack(ctx, "r", model.OID("P"+name), objects, []string{"n1"})
		require.NoError(t, err, name)
		if limited {
			assert.False(t, staged, "registered the old way: nothing to settle")
			assert.Equal(t, int32(1), asked.Load())
		} else {
			assert.True(t, staged, name)
			assert.Zero(t, asked.Load())
		}
		locs, err := back.LocateObjects(ctx, "r", objects)
		require.NoError(t, err)
		assert.Len(t, locs, 2, "the objects are located either way")
		srv.Close()
	}

	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer broken.Close()
	if _, err := (&RemoteMeta{Refs: NewRefsClient(broken.URL)}).StagePack(ctx, "r", "P", objects, []string{"n1"}); err == nil {
		t.Fatal("a failed staging must stay a failure, not register the old way")
	}
}
