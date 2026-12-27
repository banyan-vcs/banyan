package view

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// A branch the root does not have is a directory's own
// (docs/design/subtree-parity.md §2): its view is the local segment's where
// the directory keeps a timeline of that name, empty at a directory that
// does not, and the root has no view of it at all. The view used to be empty
// everywhere, the root branch being the first thing it asked for.
func TestABranchTheRootLacksIsTheDirectorysOwn(t *testing.T) {
	s, oids := commitGraph(t, "m1", "m2<m1", "l1", "l2<l1")
	ms := s.Meta.(*meta.MemoryMetaStore)
	ctx := context.Background()
	require.NoError(t, ms.EnsureTimeline(ctx, model.Timeline{Repo: "r", Anchor: model.RootAnchor, Name: "main"}, oids["m2"], ""))
	require.NoError(t, ms.EnsureTimeline(ctx, model.Timeline{Repo: "r", Anchor: "/lib", Name: "own"}, oids["l2"], oids["m2"]))
	tips, err := s.ReadTips(ctx, "r")
	require.NoError(t, err)

	head, rootLocal, err := s.SubtreeHeadFrom(ctx, "r", "/lib", "own", tips)
	require.NoError(t, err)
	assert.Equal(t, oids["l2"], head, "the view is the local segment's")
	assert.Zero(t, rootLocal, "the root has no such branch")

	head, _, err = s.SubtreeHeadFrom(ctx, "r", "/app", "own", tips)
	require.NoError(t, err)
	assert.Zero(t, head, "another directory keeps no such timeline")

	head, _, err = s.SubtreeHeadFrom(ctx, "r", "/lib", "nobody", tips)
	require.NoError(t, err)
	assert.Zero(t, head, "a name no timeline carries")

	got, err := s.RootTip(ctx, "r", "own")
	require.NoError(t, err)
	assert.Zero(t, got, "it does not appear in the root")

	// A shared branch answers as before: by its root-local head.
	head, rootLocal, err = s.SubtreeHeadFrom(ctx, "r", "/lib", "main", tips)
	require.NoError(t, err)
	assert.Equal(t, oids["m2"], rootLocal)
	assert.Zero(t, head, "the fixture's trees are empty: nothing projects into lib")
}
