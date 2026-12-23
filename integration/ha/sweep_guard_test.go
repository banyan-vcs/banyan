// sweep_guard_test.go — T234: a sweep that cannot see the whole registry
// deletes nothing (docs/storage/ha.md §8.7). Under hashed addressing a
// repository's storage key is resolved through the registry; when that
// lookup fails the pass must not read the repository as no live repo's and
// remove its whole key.
package ha

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/refs"
)

// blindRepo is a registry that cannot say where one repository lives.
type blindRepo struct {
	meta.MetaStore
	name string
}

func (b *blindRepo) GetRepo(ctx context.Context, repo string) (meta.RepoInfo, error) {
	if repo == b.name {
		return meta.RepoInfo{}, errors.New("meta: connection reset by peer")
	}
	return b.MetaStore.GetRepo(ctx, repo)
}

// ageEveryPack backdates every pack file on every node past the grace.
func ageEveryPack(t *testing.T, c *haCluster, d time.Duration) {
	t.Helper()
	for _, root := range c.Roots {
		_ = filepath.WalkDir(root, func(path string, f os.DirEntry, err error) error {
			if err == nil && !f.IsDir() && strings.HasPrefix(f.Name(), "pack-") {
				ageFile(t, path, d)
			}
			return nil
		})
	}
}

func TestHAFleetSweepStopsOnAnUnresolvedKey(t *testing.T) {
	support.NeedGit(t)
	c := startHAClusterMode(t, 3, "hashed")
	s := c.asServer()
	ctx := context.Background()
	support.SeedRepo(t, s, "t45k")
	src := support.SeedRepo(t, s, "t45k-stays")
	head := support.HeadOf(t, src)
	liveKey, err := meta.NewAddressing("hashed", c.Meta).Key(ctx, "t45k-stays")
	require.NoError(t, err)
	held := func() map[string]bool {
		out := map[string]bool{}
		for id, root := range c.Roots {
			_, serr := os.Stat(filepath.Join(root, filepath.FromSlash(liveKey), "packs"))
			out[id] = serr == nil
		}
		return out
	}
	require.Len(t, held(), 3)
	for id, ok := range held() {
		require.True(t, ok, "node %s holds the repository's key", id)
	}

	// Every file old enough to be a candidate, and a registry that cannot
	// say where one of the two repositories lives.
	ageEveryPack(t, c, 2*time.Hour)
	seeing := c.RefsSrv.Recon.Addressing
	c.RefsSrv.Recon.Addressing = meta.NewAddressing("hashed", &blindRepo{MetaStore: c.Meta, name: "t45k-stays"})
	t.Cleanup(func() { c.RefsSrv.Recon.Addressing = seeing })

	for _, dry := range []bool{true, false} {
		res := c.RefsSrv.Recon.SweepOnce(ctx, refs.SweepOptions{MinAge: time.Hour, DryRun: dry})
		assert.Equal(t, refs.SweepResult{Failed: 1}, res, "the pass stops and says so (dry run %v)", dry)
	}
	for id, ok := range held() {
		assert.True(t, ok, "node %s still holds the repository's key", id)
	}

	// With the registry answering again there is nothing to reclaim: both
	// keys are live repositories'.
	c.RefsSrv.Recon.Addressing = seeing
	assert.Equal(t, refs.SweepResult{}, c.RefsSrv.Recon.SweepOnce(ctx, refs.SweepOptions{MinAge: time.Hour}))
	fresh := support.CloneRepo(t, s, c.gwURL()+"/r/t45k-stays.git")
	support.FsckClean(t, fresh)
	require.True(t, support.HasCommit(t, fresh, head))
}
