// sweep_loop_test.go — T235: the fleet sweep runs on its own
// (docs/storage/ha.md §8.7). Orphan bytes, and the registration a push that
// died between staging and landing leaves behind, have no other reclamation
// path; before this they waited for an operator's call.
package ha

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/refs"
	"github.com/banyan-vcs/banyan/internal/storage"
)

func TestHAFleetSweepRunsOnItsOwn(t *testing.T) {
	support.NeedGit(t)
	c := startHAClusterWith(t, 3, "", "", func(o *refs.Options) { o.SweepInterval = 200 * time.Millisecond })
	s := c.asServer()
	ctx := context.Background()
	seed := support.SeedRepo(t, s, "t46")

	// An unregistered pack on a node, past the grace.
	var liveOID model.OID
	var holder string
	for oid, nodes := range c.everyPackHolders(t, "t46") {
		liveOID, holder = model.OID(oid), nodes[0]
		break
	}
	require.NotZero(t, liveOID)
	raw, err := os.ReadFile(nodePackPath(c, holder, "t46", liveOID))
	require.NoError(t, err)
	orphanOID := model.OID("dddddddddddddddddddddddddddddddddddddddd")
	orphanPath := nodePackPath(c, holder, "t46", orphanOID)
	require.NoError(t, os.MkdirAll(filepath.Dir(orphanPath), 0o755))
	require.NoError(t, os.WriteFile(orphanPath, raw, 0o644))
	ageFile(t, orphanPath, 2*time.Hour)

	// A staged registration nobody will settle, its files past the grace
	// as well — the shape of a gateway that died mid-push.
	landed := support.HeadOf(t, seed) // what main holds: everything pushed
	support.Write(t, filepath.Join(seed, "orphan.txt"), "staged, never landed\n")
	support.Git(t, seed, "add", "-A")
	support.Git(t, seed, "commit", "-qm", "t46: never pushed")
	orphanHead := support.HeadOf(t, seed)
	support.Git(t, seed, "repack", "-a", "-d", "-q")
	matches, err := filepath.Glob(filepath.Join(seed, ".git", "objects", "pack", "pack-*.pack"))
	require.NoError(t, err)
	require.Len(t, matches, 1)
	st, err := os.Stat(matches[0])
	require.NoError(t, err)
	rmeta, backend := c.gatewayClients()
	objects := storage.NewObjectServiceWithBackend(rmeta, backend, model.SHA1)
	staged, err := objects.StagePackFile(ctx, "t46", matches[0], st.Size())
	require.NoError(t, err)
	ghost := staged.OID()
	info, err := c.Meta.GetPack(ctx, "t46", ghost)
	require.NoError(t, err)
	for _, h := range info.Nodes {
		ageFile(t, nodePackPath(c, h, "t46", ghost), 2*time.Hour)
	}

	// Nobody calls the sweep: the loop takes both.
	require.Eventually(t, func() bool {
		_, serr := os.Stat(orphanPath)
		left, err := c.Meta.StagedPacks(ctx, "t46")
		return os.IsNotExist(serr) && err == nil && len(left) == 0
	}, 20*time.Second, 100*time.Millisecond, "the sweep loop reclaims an orphan pack and a stale staged registration")

	// What is live stays; the commit that never landed is not on offer.
	fresh := support.CloneRepo(t, s, c.gwURL()+"/r/t46.git")
	support.FsckClean(t, fresh)
	require.True(t, support.HasCommit(t, fresh, landed))
	require.False(t, support.HasCommit(t, fresh, orphanHead))
}
