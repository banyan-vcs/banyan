package view

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// The headsCache FIFO bound (docs/operations/performance.md §3b 发现⑤
// hygiene): the old ≥16 whole-map reset threw away EVERY branch's shared
// walk once a repo crossed it — a multi-branch monorepo re-derived the
// full projection walk per branch per advertisement. The bound must evict
// ONE entry (insertion order), never the map; an evicted tip re-derives
// on demand.
func TestHeadsCacheFIFOBound(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	if err := ms.CreateRepo(t.Context(), "r", model.SHA1); err != nil {
		t.Fatal(err)
	}
	svc := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "n1", Local: true}}, model.SHA1)
	s := New(ms, svc, model.SHA1)

	// Distinct root-local tips via the synthetic table: HeadsFor only reads
	// them (ProjectionHeads over the lookup), so synthetic objects suffice —
	// a real one-file tree (the walk reads the head's root tree).
	blob := []byte("heads cache fixture")
	blobOID := model.ObjectOID(model.BlobType, blob, model.SHA1)
	tree := &model.Tree{Entries: []model.TreeEntry{{Name: "f", Mode: "100644", Target: blobOID}}}
	treeRaw, err := tree.Encode()
	if err != nil {
		t.Fatal(err)
	}
	treeOID := model.ObjectOID(model.TreeType, treeRaw, model.SHA1)
	tips := make([]model.OID, headsCacheMax+64)
	svc.BeginSynthBatch("r")
	svc.PutSynthetic("r", blobOID, model.BlobType, blob)
	svc.PutSynthetic("r", treeOID, model.TreeType, treeRaw)
	for i := range tips {
		when := time.Unix(int64(1700000000+i), 0).UTC()
		pc := &model.AnchoredCommit{
			TreeOID:   treeOID,
			Author:    model.Identity{Name: "v", Email: "v@x", When: when},
			Committer: model.Identity{Name: "v", Email: "v@x", When: when},
			Message:   fmt.Sprintf("tip %d\n", i),
		}
		tips[i] = pc.OID(model.SHA1)
		svc.PutSynthetic("r", tips[i], model.CommitType, pc.Encode())
	}
	svc.EndSynthBatch("r")

	for i, tip := range tips {
		if m := s.HeadsFor("r", "main", tip); m == nil {
			t.Fatalf("tip %d: nil heads", i)
		}
	}
	s.mu.Lock()
	n := len(s.headsCache)
	s.mu.Unlock()
	if n > headsCacheMax {
		t.Fatalf("headsCache holds %d entries, bound is %d", n, headsCacheMax)
	}

	// An evicted tip re-derives on demand (correctness never depends on the cache).
	if m := s.HeadsFor("r", "main", tips[0]); m == nil {
		t.Fatal("evicted tip re-derives")
	}
}

// The /.woven/proj snapshot (发现⑤ ①): HeadsFor persists its derivation as
// timeline rows so a COLD process answers the advertisement from meta reads
// instead of re-walking the history. Complete coverage answers; a missing
// dir, a stale base, or a ResetWoven sweep answers nil (derive).
func TestProjectionSnapshotRoundTrip(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(t.Context(), "r", model.SHA1))
	svc := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "n1", Local: true}}, model.SHA1)
	s := New(ms, svc, model.SHA1)
	c1, c2 := twoCommits(t, svc)

	heads := s.HeadsFor("r", "main", c2)
	require.NotEmpty(t, heads, "the lib projection derives a head")
	snap := s.SnapshotHeads(t.Context(), "r", "main", c2, []string{"lib"})
	assert.Equal(t, heads["lib"], snap["lib"], "the cold-process read answers the same head")

	assert.Nil(t, s.SnapshotHeads(t.Context(), "r", "main", c2, []string{"lib", "docs"}), "a dir without a row means derive")
	assert.Nil(t, s.SnapshotHeads(t.Context(), "r", "main", c1, []string{"lib"}), "a stale base means derive")

	require.NoError(t, s.ResetWoven(t.Context(), "r", "main"))
	assert.Nil(t, s.SnapshotHeads(t.Context(), "r", "main", c2, []string{"lib"}), "ResetWoven sweeps the snapshot with the family")
}

// twoCommits stores a two-commit history over lib/ and README — lib changes
// between the commits, README does not — and answers the commits.
func twoCommits(t *testing.T, svc *storage.ObjectService) (c1, c2 model.OID) {
	t.Helper()
	blob1 := model.ObjectOID(model.BlobType, []byte("lib v1"), model.SHA1)
	blob2 := model.ObjectOID(model.BlobType, []byte("lib v2"), model.SHA1)
	lib1 := &model.Tree{Entries: []model.TreeEntry{{Name: "a.txt", Mode: "100644", Target: blob1}}}
	lib2 := &model.Tree{Entries: []model.TreeEntry{{Name: "a.txt", Mode: "100644", Target: blob2}}}
	libRaw1, _ := lib1.Encode()
	libRaw2, _ := lib2.Encode()
	libOID1 := model.ObjectOID(model.TreeType, libRaw1, model.SHA1)
	libOID2 := model.ObjectOID(model.TreeType, libRaw2, model.SHA1)
	root1 := &model.Tree{Entries: []model.TreeEntry{{Name: "lib", Mode: "40000", Target: libOID1, IsDir: true}, {Name: "README", Mode: "100644", Target: blob1}}}
	root2 := &model.Tree{Entries: []model.TreeEntry{{Name: "lib", Mode: "40000", Target: libOID2, IsDir: true}, {Name: "README", Mode: "100644", Target: blob1}}}
	rootRaw1, _ := root1.Encode()
	rootRaw2, _ := root2.Encode()
	rootOID1 := model.ObjectOID(model.TreeType, rootRaw1, model.SHA1)
	rootOID2 := model.ObjectOID(model.TreeType, rootRaw2, model.SHA1)
	when := time.Unix(1760000000, 0).UTC()
	pc1 := &model.AnchoredCommit{TreeOID: rootOID1,
		Author: model.Identity{Name: "v", Email: "v@x", When: when}, Committer: model.Identity{Name: "v", Email: "v@x", When: when}, Message: "one\n"}
	pc2 := &model.AnchoredCommit{TreeOID: rootOID2, Parents: []model.OID{pc1.OID(model.SHA1)},
		Author: model.Identity{Name: "v", Email: "v@x", When: when}, Committer: model.Identity{Name: "v", Email: "v@x", When: when}, Message: "two\n"}
	c1, c2 = pc1.OID(model.SHA1), pc2.OID(model.SHA1)
	svc.BeginSynthBatch("r")
	svc.PutSynthetic("r", blob1, model.BlobType, []byte("lib v1"))
	svc.PutSynthetic("r", blob2, model.BlobType, []byte("lib v2"))
	svc.PutSynthetic("r", libOID1, model.TreeType, libRaw1)
	svc.PutSynthetic("r", libOID2, model.TreeType, libRaw2)
	svc.PutSynthetic("r", rootOID1, model.TreeType, rootRaw1)
	svc.PutSynthetic("r", rootOID2, model.TreeType, rootRaw2)
	svc.PutSynthetic("r", c1, model.CommitType, pc1.Encode())
	svc.PutSynthetic("r", c2, model.CommitType, pc2.Encode())
	svc.EndSynthBatch("r")
	return c1, c2
}

// HeadsForMany answers several branches from one walk, and from the rows
// afterwards: a cold process reads what the first one derived — an empty
// object store proves no walk ran. A directory no history of a derived
// branch ever had is a final nothing there, and a branch whose tip cannot be
// read is left out for the caller to weave.
func TestHeadsForManyAnswersFromTheRowsAfterOneWalk(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(t.Context(), "r", model.SHA1))
	svc := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "n1", Local: true}}, model.SHA1)
	s := New(ms, svc, model.SHA1)
	c1, c2 := twoCommits(t, svc)
	ctx := context.Background()
	roots := map[string]model.OID{"main": c2, "dev": c2, "rel": c1}
	tips, err := s.ReadTips(ctx, "r")
	require.NoError(t, err)

	got := s.HeadsForMany(ctx, "r", roots, []string{"lib"}, tips)
	assert.Equal(t, got["main"], got["dev"], "one tip is one answer")
	assert.Equal(t, map[string]model.OID{"lib": s.HeadsFor("r", "later", c2)["lib"]}, got["main"])
	assert.Equal(t, map[string]model.OID{"lib": s.HeadsFor("r", "earlier", c1)["lib"]}, got["rel"])
	for branch, root := range roots {
		assert.Equal(t, got[branch]["lib"], s.SnapshotHeads(ctx, "r", branch, root, []string{"lib"})["lib"],
			"%s: the row holds the derived head", branch)
	}

	// A cold process: nothing in its memo, and nothing to walk with.
	empty := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "n1", Local: true}}, model.SHA1)
	cold := New(ms, empty, model.SHA1)
	tips, err = cold.ReadTips(ctx, "r")
	require.NoError(t, err)
	assert.Equal(t, got, cold.HeadsForMany(ctx, "r", roots, []string{"lib"}, tips), "answered from the rows")

	// A directory no history ever had is derived as nothing. The entry says
	// so, and a row says so too: a cold process reads it and walks for
	// nothing.
	both := s.HeadsForMany(ctx, "r", roots, []string{"lib", "docs"}, tips)
	entry, named := both["main"]["docs"]
	assert.True(t, named, "the directory is named")
	assert.Zero(t, entry, "no history of main had docs")
	tips, err = cold.ReadTips(ctx, "r")
	require.NoError(t, err)
	assert.Equal(t, both, cold.HeadsForMany(ctx, "r", roots, []string{"lib", "docs"}, tips), "answered from the rows, the nothing included")
	// A memo entry that does not name the directory is no coverage either.
	s.HeadsFor("r", "solo", c2)
	more := s.HeadsForMany(ctx, "r", map[string]model.OID{"solo": c2}, []string{"lib/sub"}, tips)
	_, named = more["solo"]["lib/sub"]
	assert.True(t, named, "the directory is asked for and answered, not skipped over a memo that never held it")

	// A branch that moves to a history without the directory: the row of its
	// earlier tip — a head — gives way to nothing, and so does a nothing
	// recorded for another tip.
	emptyRaw, err := (&model.Tree{}).Encode()
	require.NoError(t, err)
	emptyTree := model.ObjectOID(model.TreeType, emptyRaw, model.SHA1)
	svc.PutSynthetic("r", emptyTree, model.TreeType, emptyRaw)
	lonely := func(message string) model.OID {
		pc := &model.AnchoredCommit{TreeOID: emptyTree, Author: model.Identity{Name: "v", Email: "v@x"}, Committer: model.Identity{Name: "v", Email: "v@x"}, Message: message}
		oid := pc.OID(model.SHA1)
		svc.PutSynthetic("r", oid, model.CommitType, pc.Encode())
		return oid
	}
	x1, x2 := lonely("no lib here\n"), lonely("nor here\n")
	reading := func() *Tips {
		tr, err := s.ReadTips(ctx, "r")
		require.NoError(t, err)
		return tr
	}
	first := s.HeadsForMany(ctx, "r", map[string]model.OID{"x": c2}, []string{"lib"}, reading())
	require.NotZero(t, first["x"]["lib"], "x had lib at its first tip")
	for _, tip := range []model.OID{x1, x2} {
		moved := s.HeadsForMany(ctx, "r", map[string]model.OID{"x": tip}, []string{"lib"}, reading())
		entry, named = moved["x"]["lib"]
		assert.True(t, named)
		assert.Zero(t, entry)
		rows := s.SnapshotHeadsFrom(reading(), "r", "x", tip, []string{"lib"})
		require.NotNil(t, rows, "nothing there is on record for this tip")
		assert.Zero(t, rows["lib"])
	}

	// A tip that is no stored commit is left out.
	ghost := model.ObjectOID(model.CommitType, []byte("nowhere"), model.SHA1)
	_, answered := s.HeadsForMany(ctx, "r", map[string]model.OID{"ghost": ghost}, []string{"lib"}, reading())["ghost"]
	assert.False(t, answered, "a tip that cannot be read derives nothing")
}

// commitGraph stores a commit graph over one empty tree and answers the
// commits by name. A spec "name<parent,parent" names a commit and its
// parents; a leading "!" leaves that commit out of the store — its id
// still exists, for the children to name.
func commitGraph(t *testing.T, spec ...string) (*Service, map[string]model.OID) {
	t.Helper()
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(t.Context(), "r", model.SHA1))
	svc := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "n1", Local: true}}, model.SHA1)
	treeRaw, err := (&model.Tree{}).Encode()
	require.NoError(t, err)
	tree := model.ObjectOID(model.TreeType, treeRaw, model.SHA1)
	when := time.Unix(1770000000, 0).UTC()
	who := model.Identity{Name: "v", Email: "v@x", When: when}
	oids := map[string]model.OID{}
	commits := map[string]*model.AnchoredCommit{}
	absent := map[string]bool{}
	for _, line := range spec {
		name, parents, _ := strings.Cut(line, "<")
		absent[name] = strings.HasPrefix(name, "!")
		name = strings.TrimPrefix(name, "!")
		commit := &model.AnchoredCommit{TreeOID: tree, Author: who, Committer: who, Message: name + "\n"}
		if parents != "" {
			for _, p := range strings.Split(parents, ",") {
				oid, ok := oids[p]
				require.True(t, ok, "the spec names %s before %s", p, name)
				commit.Parents = append(commit.Parents, oid)
			}
		}
		oids[name] = commit.OID(model.SHA1)
		commits[name] = commit
	}
	svc.BeginSynthBatch("r")
	svc.PutSynthetic("r", tree, model.TreeType, treeRaw)
	for name, commit := range commits {
		if !absent["!"+name] {
			svc.PutSynthetic("r", oids[name], model.CommitType, commit.Encode())
		}
	}
	svc.EndSynthBatch("r")
	return New(ms, svc, model.SHA1), oids
}

// StandingOf proves a commit below a withheld tip alone (T213), and nothing
// else: not a shown tip, not the shared history a withheld branch forks
// from, not a commit below no tip at all.
func TestStandingOfProvesWhatAWithheldTipReaches(t *testing.T) {
	//   r — s — m            the shown tip
	//         ├— h1 — h2     the withheld tip
	//         └— d           below no tip
	s, c := commitGraph(t, "r", "s<r", "m<s", "h1<s", "h2<h1", "d<s")
	shown, withheld := []model.OID{c["m"]}, []model.OID{c["h2"]}
	standing := func(name string) Standing { return s.StandingOf("r", shown, withheld, c[name]) }

	assert.Equal(t, Hidden, standing("h2"), "the withheld tip")
	assert.Equal(t, Hidden, standing("h1"), "a commit below the withheld tip")
	assert.Equal(t, Shown, standing("m"), "a shown tip")
	assert.Equal(t, Shown, standing("s"), "the shared history the withheld branch forks from")
	assert.Equal(t, Shown, standing("r"), "the root")
	assert.Equal(t, Loose, standing("d"), "a commit below no tip: a deleted branch's history")
	assert.Equal(t, Loose, s.StandingOf("r", shown, nil, c["h2"]), "nothing withheld: below no shown tip")
	assert.Equal(t, Loose, s.StandingOf("r", shown, withheld, model.OID("0123456789012345678901234567890123456789")), "an id the repository does not hold")
	assert.Equal(t, Loose, s.StandingOf("r", shown, withheld, ""), "no id")
}

// The walk stops at ancestryWalkLimit, and what it did not reach is not
// proven: with one commit's room the withheld tip and the commit under it
// are still proven, the commit two steps down is not.
func TestStandingOfStopsShortOfItsLimit(t *testing.T) {
	s, c := commitGraph(t, "a", "w1", "w2<w1", "w3<w2")
	limit := ancestryWalkLimit
	t.Cleanup(func() { ancestryWalkLimit = limit })

	ancestryWalkLimit = 1
	standing := func(name string) Standing {
		return s.StandingOf("r", []model.OID{c["a"]}, []model.OID{c["w3"]}, c[name])
	}
	assert.Equal(t, Hidden, standing("w3"), "the withheld tip itself")
	assert.Equal(t, Hidden, standing("w2"), "the commit under it")
	assert.Equal(t, Loose, standing("w1"), "two steps down: beyond the walk")

	ancestryWalkLimit = limit
	assert.Equal(t, Hidden, standing("w1"), "with room the walk proves it")
}

// A commit the walk cannot read may be the way down to the target, so the
// walk is unfinished there and the target is not proven hidden. With that
// commit stored the same target is proven: it is a sibling of the shown
// tip, not below it.
func TestStandingOfReadsTheWholeWay(t *testing.T) {
	shownTip, target, withheldTip := "x", "t", "u"
	missing, c := commitGraph(t, "!m", "x<m", "t<m", "u<t")
	assert.Equal(t, Loose, missing.StandingOf("r", []model.OID{c[shownTip]}, []model.OID{c[withheldTip]}, c[target]), "the shown tip's parent is not stored")

	whole, c := commitGraph(t, "m", "x<m", "t<m", "u<t")
	assert.Equal(t, Hidden, whole.StandingOf("r", []model.OID{c[shownTip]}, []model.OID{c[withheldTip]}, c[target]), "stored: the way down is known, and the target is not on it")
}
