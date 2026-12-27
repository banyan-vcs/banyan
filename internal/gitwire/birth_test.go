package gitwire

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// Two first pushes of one branch the root lacks race on the create
// (docs/design/subtree-parity.md §2): the first lands and the other is told
// to fetch — its chain is not the branch's, and it must not be told the push
// went through. A client that names a tip for a branch that is not there
// hears the same.
func TestABranchIsBornOnce(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	s := NewServer(ms, objects, model.SHA1)
	ctx := context.Background()
	require.NoError(t, ms.CreateRepo(ctx, "r", model.SHA1))
	vr := VirtualRepo{Repo: "r", Sub: "/lib"}
	first := model.OID("1111111111111111111111111111111111111111")
	second := model.OID("2222222222222222222222222222222222222222")
	tl := model.Timeline{Repo: "r", Anchor: "/lib", Name: "topic"}

	require.NoError(t, s.birthSubtreeBranch(ctx, vr, "topic", "", first))
	// The other first push, arriving once the first has landed: the create
	// finds the timeline there and leaves it, and the push is declined.
	assert.ErrorIs(t, s.birthSubtreeBranch(ctx, vr, "topic", "", second), meta.ErrNonFastForward)
	st, err := ms.Timeline(ctx, tl)
	require.NoError(t, err)
	assert.Equal(t, first, st.Head, "the first one stands")

	// A client naming a tip that is not there is told the same, and nothing
	// is born for it.
	assert.ErrorIs(t, s.birthSubtreeBranch(ctx, vr, "late", first, second), meta.ErrNonFastForward)
	_, err = ms.Timeline(ctx, model.Timeline{Repo: "r", Anchor: "/lib", Name: "late"})
	assert.ErrorIs(t, err, meta.ErrTimelineUnknown)
}
