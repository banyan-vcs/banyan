// local_sweep_test.go — T243: the all-in-one role runs the fleet sweep on
// its own (docs/storage/distribution.md §5). The warehouse is the process's
// own, so the sweep asks it in-process; the registry it judges by is the one
// the gateway front writes.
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

func TestTheAllInOneSweepRunsOnItsOwn(t *testing.T) {
	support.NeedGit(t)
	root := t.TempDir()
	s, objects := support.NewStack(t, root, "", false)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	seed := support.SeedRepo(t, s, "t243")
	const repo = "t243"
	packPath := func(oid model.OID) string {
		return filepath.Join(root, repo, "packs", string(oid[:2]), "pack-"+string(oid)+".pack")
	}

	// An unregistered pack on the node, past the grace.
	orphanOID := model.OID("dddddddddddddddddddddddddddddddddddddddd")
	require.NoError(t, os.MkdirAll(filepath.Dir(packPath(orphanOID)), 0o755))
	require.NoError(t, os.WriteFile(packPath(orphanOID), []byte("a pack no registry row vouches for"), 0o644))
	ageFile(t, packPath(orphanOID), 2*time.Hour)

	// A staged registration nobody will settle, its file past the grace as
	// well — the shape of a push that died between staging and landing.
	landed := support.HeadOf(t, seed)
	support.Write(t, filepath.Join(seed, "orphan.txt"), "staged, never landed\n")
	support.Git(t, seed, "add", "-A")
	support.Git(t, seed, "commit", "-qm", "t243: never pushed")
	orphanHead := support.HeadOf(t, seed)
	support.Git(t, seed, "repack", "-a", "-d", "-q")
	matches, err := filepath.Glob(filepath.Join(seed, ".git", "objects", "pack", "pack-*.pack"))
	require.NoError(t, err)
	require.Len(t, matches, 1)
	st, err := os.Stat(matches[0])
	require.NoError(t, err)
	staged, err := objects.StagePackFile(ctx, repo, matches[0], st.Size())
	require.NoError(t, err)
	ghost := staged.OID()
	ageFile(t, packPath(ghost), 2*time.Hour)

	// Nobody calls the sweep: the loop takes both, as on refs (T235).
	sweeper := refs.NewLocalSweeper(objects.Meta, storage.NewLocalShardStore(root), "t1",
		refs.Options{SweepInterval: 200 * time.Millisecond})
	sweeper.RunSweep(ctx)
	require.Eventually(t, func() bool {
		_, serr := os.Stat(packPath(orphanOID))
		_, gerr := os.Stat(packPath(ghost))
		left, err := objects.Meta.StagedPacks(ctx, repo)
		return os.IsNotExist(serr) && os.IsNotExist(gerr) && err == nil && len(left) == 0
	}, 20*time.Second, 100*time.Millisecond, "the sweep loop reclaims an orphan pack and a stale staged registration")

	// What is live stays; the commit that never landed is not on offer.
	fresh := support.CloneRepo(t, s, s.RepoURL(repo))
	support.FsckClean(t, fresh)
	require.True(t, support.HasCommit(t, fresh, landed))
	require.False(t, support.HasCommit(t, fresh, orphanHead))
}
