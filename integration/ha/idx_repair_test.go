// idx_repair_test.go — T238: a copy without an idx gets one
// (docs/storage/distribution.md §5). Two paths. A source that has no idx
// of its own is asked to write one before the copy is made, so the source
// is repaired and the copy carries the idx; and the fleet sweep, which
// already lists every pack on every node, has each node write the idx for
// a live copy that lacks one.
package ha

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/refs"
	"github.com/banyan-vcs/banyan/internal/storage"
)

func idxPathOf(c *haCluster, node, repo string, oid model.OID) string {
	return strings.TrimSuffix(nodePackPath(c, node, repo, oid), ".pack") + ".idx"
}

func TestHACopyWithoutAnIdxGetsOne(t *testing.T) {
	support.NeedGit(t)
	c := startHACluster(t, 4)
	support.SeedRepo(t, c.asServer(), "t44")
	ctx := context.Background()
	packs := c.everyPackHolders(t, "t44")
	require.NotEmpty(t, packs)

	// Every pack's first holder becomes a copy from before idx files.
	for oid, holders := range packs {
		require.NoError(t, os.Remove(idxPathOf(c, holders[0], "t44", model.OID(oid))))
	}

	// The reconciler's copy: trim to two, back to three. The source it
	// copies from is the holder without an idx; it is asked to write one
	// first, and the new copy arrives with it.
	c.putPlacement(t, "t44", 2)
	res := c.RefsSrv.Recon.RunOnce(ctx)
	assert.Greater(t, res.Trimmed, 0)
	c.putPlacement(t, "t44", 3)
	res = c.RefsSrv.Recon.RunOnce(ctx)
	assert.Greater(t, res.Copied, 0)
	everyHolderServesObjects(t, c, "t44")

	// The sweep's repair: one holder loses its idx again, the pack is past
	// the grace. A dry run counts it and writes nothing; a real pass has
	// the node write it.
	var packOID model.OID
	var holder string
	for oid, holders := range c.everyPackHolders(t, "t44") {
		packOID, holder = model.OID(oid), holders[0]
		break
	}
	require.NoError(t, os.Remove(idxPathOf(c, holder, "t44", packOID)))
	ageFile(t, nodePackPath(c, holder, "t44", packOID), 2*time.Hour)

	dry := c.RefsSrv.Recon.SweepOnce(ctx, refs.SweepOptions{MinAge: time.Hour, DryRun: true})
	assert.Equal(t, 1, dry.IdxBuilt, "counted, not written")
	assert.Equal(t, refs.SweepResult{IdxBuilt: 1}, dry)
	_, err := os.Stat(idxPathOf(c, holder, "t44", packOID))
	assert.True(t, os.IsNotExist(err), "a dry run writes nothing")

	real := c.RefsSrv.Recon.SweepOnce(ctx, refs.SweepOptions{MinAge: time.Hour})
	assert.Equal(t, refs.SweepResult{IdxBuilt: 1}, real)
	idx, err := os.ReadFile(idxPathOf(c, holder, "t44", packOID))
	require.NoError(t, err)
	assert.True(t, storage.IdxNamesPack(idx, model.SHA1, packOID), "the node wrote its pack's idx")
	everyHolderServesObjects(t, c, "t44")

	fresh := support.CloneRepo(t, c.asServer(), c.gwURL()+"/r/t44.git")
	support.FsckClean(t, fresh)
}
