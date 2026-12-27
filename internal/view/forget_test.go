package view

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// A deletion's reset takes the branch's woven family and the views cached
// under its name, and nothing of the other branches (T248): their views
// never depended on the deleted one, and reweaving them for nothing could
// even change what they answer — a view that sat in the cache was the one
// computed before some other write left the weave behind. A rewind's reset
// still drops the whole repository's caches.
func TestForgetBranchDropsOnlyTheBranch(t *testing.T) {
	s, oids := commitGraph(t, "m1", "m2<m1", "d1", "d2<d1", "r1")
	ms := s.Meta.(*meta.MemoryMetaStore)
	ctx := context.Background()
	tips := map[string]model.OID{"main": oids["m2"], "dev": oids["d2"], "rel": oids["r1"]}
	for name, head := range tips {
		tl := model.Timeline{Repo: "r", Anchor: model.RootAnchor, Name: name}
		require.NoError(t, ms.EnsureTimeline(ctx, tl, head, ""))
		// Reading the branch materializes its view: the family lands and
		// the caches fill under its name.
		got, err := s.RootTip(ctx, "r", name)
		require.NoError(t, err)
		require.Equal(t, head, got)
		s.HeadsFor("r", name, head)
	}
	cached := func(branch string) (roots, heads int) {
		s.mu.Lock()
		defer s.mu.Unlock()
		for k := range s.rootCache {
			if k.repo == "r" && k.branch == branch {
				roots++
			}
		}
		for k := range s.headsCache {
			if k.repo == "r" && k.branch == branch {
				heads++
			}
		}
		return roots, heads
	}
	for _, name := range []string{"main", "dev", "rel"} {
		roots, heads := cached(name)
		require.Equal(t, 1, roots, "%s has its root view cached", name)
		require.Equal(t, 1, heads, "%s has its projection heads cached", name)
		require.NotZero(t, wovenHeads(t, ms, name), "%s has a woven family", name)
	}

	dev := model.Timeline{Repo: "r", Anchor: model.RootAnchor, Name: "dev"}
	require.NoError(t, s.ForgetBranch(ctx, "r", "dev"))
	assert.Zero(t, wovenHeads(t, ms, "dev"), "the deleted branch's family is gone")
	roots, heads := cached("dev")
	assert.Zero(t, roots, "its root view is not cached")
	assert.Zero(t, heads, "its projection heads are not cached")
	for _, name := range []string{"main", "rel"} {
		roots, heads := cached(name)
		assert.Equal(t, 1, roots, "%s keeps its root view", name)
		assert.Equal(t, 1, heads, "%s keeps its projection heads", name)
		assert.NotZero(t, wovenHeads(t, ms, name), "%s keeps its family", name)
	}
	// A branch born again under the name is read from its own head.
	require.NoError(t, ms.CASHead(ctx, dev, oids["d2"], model.OID("")))
	require.NoError(t, ms.EnsureTimeline(ctx, dev, oids["d1"], ""))
	got, err := s.RootTip(ctx, "r", "dev")
	require.NoError(t, err)
	assert.Equal(t, oids["d1"], got)

	// A rewind's reset still drops every cached view of the repository.
	require.NoError(t, s.ResetWoven(ctx, "r", "main"))
	for _, name := range []string{"main", "rel"} {
		roots, heads := cached(name)
		assert.Zero(t, roots+heads, "%s: ResetWoven drops the whole repository's caches", name)
	}
	assert.Zero(t, wovenHeads(t, ms, "main"))
	assert.NotZero(t, wovenHeads(t, ms, "rel"), "ResetWoven leaves the other branches' families")
}

// A root deletion takes the branch's timeline at every directory with it
// (docs/design/subtree-parity.md §2): left behind, it would be a branch of
// the directory's own from then on, under a name the root has just deleted.
// The woven family and the cached views go as ForgetBranch takes them, and
// nothing of another name moves.
func TestARootDeletionTakesTheDirectoriesTimelines(t *testing.T) {
	s, oids := commitGraph(t, "m1", "m2<m1", "d1", "d2<d1")
	ms := s.Meta.(*meta.MemoryMetaStore)
	ctx := context.Background()
	root := model.Timeline{Repo: "r", Anchor: model.RootAnchor, Name: "dev"}
	require.NoError(t, ms.EnsureTimeline(ctx, root, oids["d2"], ""))
	dirs := []model.AnchorPath{"/lib", "/lib/sub", "/app"}
	for _, dir := range dirs {
		require.NoError(t, ms.EnsureTimeline(ctx, model.Timeline{Repo: "r", Anchor: dir, Name: "dev"}, oids["d2"], ""))
	}
	// Another name, at a directory and at the root, is not the deletion's.
	others := []model.Timeline{{Repo: "r", Anchor: "/lib", Name: "main"}, {Repo: "r", Anchor: model.RootAnchor, Name: "main"}}
	for _, tl := range others {
		require.NoError(t, ms.EnsureTimeline(ctx, tl, oids["m2"], ""))
	}
	require.NoError(t, ms.EnsureTimeline(ctx, model.Timeline{Repo: "r", Anchor: wovenAnchorFor("/lib"), Name: "dev"}, oids["d2"], ""))
	s.HeadsFor("r", "dev", oids["d2"])
	require.Equal(t, 1, wovenHeads(t, ms, "dev"), "precondition: the branch has a woven family")

	require.NoError(t, ms.CASHead(ctx, root, oids["d2"], model.OID("")))
	require.NoError(t, s.ForgetRootBranch(ctx, "r", "dev"))

	for _, dir := range dirs {
		_, err := ms.Timeline(ctx, model.Timeline{Repo: "r", Anchor: dir, Name: "dev"})
		assert.ErrorIs(t, err, meta.ErrTimelineUnknown, "%s: the directory's timeline went with the root's", dir)
	}
	assert.Zero(t, wovenHeads(t, ms, "dev"), "the woven family went with it")
	s.mu.Lock()
	cached := 0
	for k := range s.headsCache {
		if k.repo == "r" && k.branch == "dev" {
			cached++
		}
	}
	s.mu.Unlock()
	assert.Zero(t, cached, "the projection heads cached under the name went with it")
	for _, tl := range others {
		st, err := ms.Timeline(ctx, tl)
		require.NoError(t, err)
		assert.Equal(t, oids["m2"], st.Head, "%s %s stays", tl.Anchor, tl.Name)
	}
	// A branch born again at the root is read from its own head: nothing of
	// a directory's is left to weave into it.
	require.NoError(t, ms.EnsureTimeline(ctx, root, oids["d1"], ""))
	got, err := s.RootTip(ctx, "r", "dev")
	require.NoError(t, err)
	assert.Equal(t, oids["d1"], got)
}
