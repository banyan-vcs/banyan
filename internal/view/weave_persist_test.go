package view

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// refusingPacks is a backend that takes no pack while switched on: the shape
// of a storage outage seen from a weave's flush.
type refusingPacks struct {
	storage.ShardBackend
	on atomic.Bool
}

func (b *refusingPacks) PutPack(ctx context.Context, repo string, packOID model.OID, packBytes, idxBytes []byte) ([]string, error) {
	if b.on.Load() {
		return nil, errors.New("storage unavailable")
	}
	return b.ShardBackend.PutPack(ctx, repo, packOID, packBytes, idxBytes)
}

// wovenHeads counts the /.woven family rows of the branch that carry a head.
func wovenHeads(t *testing.T, ms meta.MetaStore, branch string) int {
	t.Helper()
	all, err := ms.ListAllTimelines(t.Context(), "r")
	require.NoError(t, err)
	n := 0
	for _, tl := range all {
		if tl.Name != branch || !IsWovenFamily(tl.Anchor) {
			continue
		}
		if st, err := ms.Timeline(t.Context(), tl); err == nil && !st.Head.IsZero() {
			n++
		}
	}
	return n
}

// A weave that cannot persist its objects answers the error: no woven
// anchor, no marker, no cached tip. It used to log the failure and return
// the tip all the same, so the advertisement named objects that existed
// only in this process, and the cache kept every later read on that tip.
func TestAWeaveThatCannotPersistAnswersAnError(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(t.Context(), "r", model.SHA1))
	svc := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "n1", Local: true}}, model.SHA1)
	s := New(ms, svc, model.SHA1)
	who := model.Identity{Name: "v", Email: "v@x", When: time.Unix(1760000000, 0).UTC()}

	// One root commit, and a directory commit inside /lib: the weave folds
	// the root commit in as it is and grafts the directory's change, which
	// is a synthesized commit.
	rootTree := &model.Tree{Entries: []model.TreeEntry{{Name: "README", Mode: "100644",
		Target: model.ObjectOID(model.BlobType, []byte("readme"), model.SHA1)}}}
	libTree := &model.Tree{Entries: []model.TreeEntry{{Name: "a.txt", Mode: "100644",
		Target: model.ObjectOID(model.BlobType, []byte("lib v1"), model.SHA1)}}}
	rootRaw, err := rootTree.Encode()
	require.NoError(t, err)
	libRaw, err := libTree.Encode()
	require.NoError(t, err)
	rootTreeOID := model.ObjectOID(model.TreeType, rootRaw, model.SHA1)
	libTreeOID := model.ObjectOID(model.TreeType, libRaw, model.SHA1)
	rootCommit := &model.AnchoredCommit{TreeOID: rootTreeOID, Author: who, Committer: who, Message: "root\n"}
	libCommit := &model.AnchoredCommit{TreeOID: libTreeOID, Author: who, Committer: who, Message: "lib\n"}
	root, lib := rootCommit.OID(model.SHA1), libCommit.OID(model.SHA1)
	svc.PutSynthetic("r", rootTree.Entries[0].Target, model.BlobType, []byte("readme"))
	svc.PutSynthetic("r", libTree.Entries[0].Target, model.BlobType, []byte("lib v1"))
	svc.PutSynthetic("r", rootTreeOID, model.TreeType, rootRaw)
	svc.PutSynthetic("r", libTreeOID, model.TreeType, libRaw)
	svc.PutSynthetic("r", root, model.CommitType, rootCommit.Encode())
	svc.PutSynthetic("r", lib, model.CommitType, libCommit.Encode())
	require.NoError(t, ms.EnsureTimeline(t.Context(), model.Timeline{Repo: "r", Anchor: model.RootAnchor, Name: "main"}, root, model.OID("")))
	require.NoError(t, ms.EnsureTimeline(t.Context(), model.Timeline{Repo: "r", Anchor: "/lib", Name: "main"}, lib, root))

	refuse := &refusingPacks{ShardBackend: svc.Backend}
	svc.Backend = refuse
	refuse.on.Store(true)

	_, err = s.RootTip(t.Context(), "r", "main")
	require.Error(t, err, "the read fails instead of naming an unstored tip")
	assert.Zero(t, wovenHeads(t, ms, "main"), "no anchor and no marker moved")
	s.mu.Lock()
	cached := len(s.rootCache)
	s.mu.Unlock()
	assert.Zero(t, cached, "the tip is not cached")

	refuse.on.Store(false)
	tip, err := s.RootTip(t.Context(), "r", "main")
	require.NoError(t, err)
	assert.NotEqual(t, root, tip, "the directory's change is folded in")
	anchor, err := ms.Timeline(t.Context(), model.Timeline{Repo: "r", Anchor: wovenAnchorFor(model.RootAnchor), Name: "main"})
	require.NoError(t, err)
	assert.Equal(t, tip, anchor.Head)
	locs, err := ms.LocateObjects(t.Context(), "r", []model.OID{tip})
	require.NoError(t, err)
	_, stored := locs[tip]
	assert.True(t, stored, "the tip is registered")
	assert.Positive(t, wovenHeads(t, ms, "main"))
}

// Projection heads name synthesized chains, and the snapshot rows that carry
// them outlive the process. A flush that fails writes no row and memoizes
// nothing: a row over an unstored chain would advertise a ref nobody can
// fetch, from every gateway, until the tip moved.
func TestProjectionHeadsWaitForTheirChains(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(t.Context(), "r", model.SHA1))
	svc := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "n1", Local: true}}, model.SHA1)
	s := New(ms, svc, model.SHA1)
	who := model.Identity{Name: "v", Email: "v@x", When: time.Unix(1760000000, 0).UTC()}

	blob := model.ObjectOID(model.BlobType, []byte("readme"), model.SHA1)
	libA := model.ObjectOID(model.BlobType, []byte("lib v1"), model.SHA1)
	libB := model.ObjectOID(model.BlobType, []byte("lib v2"), model.SHA1)
	lib1 := &model.Tree{Entries: []model.TreeEntry{{Name: "a.txt", Mode: "100644", Target: libA}}}
	lib2 := &model.Tree{Entries: []model.TreeEntry{{Name: "a.txt", Mode: "100644", Target: libB}}}
	root1 := &model.Tree{Entries: []model.TreeEntry{{Name: "lib", Mode: "40000", Target: model.ObjectOID(model.TreeType, mustEncode(t, lib1), model.SHA1), IsDir: true}, {Name: "README", Mode: "100644", Target: blob}}}
	root2 := &model.Tree{Entries: []model.TreeEntry{{Name: "lib", Mode: "40000", Target: model.ObjectOID(model.TreeType, mustEncode(t, lib2), model.SHA1), IsDir: true}, {Name: "README", Mode: "100644", Target: blob}}}
	c1 := &model.AnchoredCommit{TreeOID: model.ObjectOID(model.TreeType, mustEncode(t, root1), model.SHA1), Author: who, Committer: who, Message: "one\n"}
	c2 := &model.AnchoredCommit{TreeOID: model.ObjectOID(model.TreeType, mustEncode(t, root2), model.SHA1), Parents: []model.OID{c1.OID(model.SHA1)}, Author: who, Committer: who, Message: "two\n"}
	tip := c2.OID(model.SHA1)
	svc.PutSynthetic("r", blob, model.BlobType, []byte("readme"))
	svc.PutSynthetic("r", libA, model.BlobType, []byte("lib v1"))
	svc.PutSynthetic("r", libB, model.BlobType, []byte("lib v2"))
	svc.PutSynthetic("r", root1.Entries[0].Target, model.TreeType, mustEncode(t, lib1))
	svc.PutSynthetic("r", root2.Entries[0].Target, model.TreeType, mustEncode(t, lib2))
	svc.PutSynthetic("r", c1.TreeOID, model.TreeType, mustEncode(t, root1))
	svc.PutSynthetic("r", c2.TreeOID, model.TreeType, mustEncode(t, root2))
	svc.PutSynthetic("r", c1.OID(model.SHA1), model.CommitType, c1.Encode())
	svc.PutSynthetic("r", tip, model.CommitType, c2.Encode())

	refuse := &refusingPacks{ShardBackend: svc.Backend}
	svc.Backend = refuse
	refuse.on.Store(true)

	assert.Nil(t, s.HeadsFor("r", "main", tip), "no heads while the chains cannot be stored")
	assert.Nil(t, s.SnapshotHeads(t.Context(), "r", "main", tip, []string{"lib"}), "no snapshot row was written")
	s.mu.Lock()
	_, memoized := s.headsCache[headsKey{repo: "r", branch: "main", root: tip}]
	s.mu.Unlock()
	assert.False(t, memoized)

	refuse.on.Store(false)
	heads := s.HeadsFor("r", "main", tip)
	require.NotEmpty(t, heads)
	snap := s.SnapshotHeads(t.Context(), "r", "main", tip, []string{"lib"})
	assert.Equal(t, heads["lib"], snap["lib"])
}

func mustEncode(t *testing.T, tree *model.Tree) []byte {
	t.Helper()
	raw, err := tree.Encode()
	require.NoError(t, err)
	return raw
}
