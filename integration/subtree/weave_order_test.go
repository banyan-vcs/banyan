// The weave order inside one batch, pinned with committer dates.
package subtree

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// A root commit and a subtree commit that land in one receive-pack keep
// both changes in the root view. The client commits in /app first (A), then
// at the root (R) on a view that does not contain A yet, and pushes both
// together. A weave batch folds by committer time, so A comes first and R
// second; R's own tree predates A, and taking it as the whole root tree
// would drop A's change. T84 meets that only when the two commits straddle
// a second; the dates here leave nothing to scheduling.
func TestMixedPushKeepsTheEarlierSubtreeChange(t *testing.T) {
	support.NeedGit(t)
	var gw *gitwire.Server
	s := support.NewServerTuned(t, func(g *gitwire.Server, _ *storage.ObjectService) { gw = g })

	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "readme-v1\n")
	support.Write(t, filepath.Join(src, "app", "x.go"), "package app\n")
	support.Git(t, src, "add", "-A")
	support.GitDated(t, src, 1_699_999_000, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", s.RepoURL("order"), "main")

	work := support.CloneRepo(t, s, s.RepoURL("order"))
	support.Git(t, work, "fetch", "-q", "origin", "refs/banyan/tree/app:refs/heads/app-proj")
	support.Git(t, work, "checkout", "-q", "app-proj")
	support.AppendLine(t, filepath.Join(work, "x.go"), "// touch\n")
	support.GitDated(t, work, 1_700_000_000, "commit", "-qam", "app change")
	support.Git(t, work, "checkout", "-q", "main")
	support.Write(t, filepath.Join(work, "README.md"), "readme-v2\n")
	support.GitDated(t, work, 1_700_000_060, "commit", "-qam", "root change")
	out, err := support.GitTry(work, "push", "-q", "origin", "app-proj:refs/banyan/tree/app", "main")
	require.NoError(t, err, "mixed push must land both refs:\n%s", out)

	bothChanges := func(label string) {
		fresh := support.CloneRepo(t, s, s.RepoURL("order"))
		x := support.ReadFile(t, filepath.Join(fresh, "app", "x.go"))
		readme := support.ReadFile(t, filepath.Join(fresh, "README.md"))
		assert.Contains(t, x, "touch", "%s: the root commit's whole tree undid the earlier subtree change", label)
		assert.Contains(t, readme, "readme-v2", label)
	}
	// Whichever way the warm-up weaves after the push, the view carries both.
	bothChanges("after the push")
	// The same two commits in one batch, without a race: the weave rebuilds
	// from the source chains.
	require.NoError(t, gw.Views.ResetWoven(context.Background(), "order", "main"))
	bothChanges("after a rebuild")
}

// A directory's history dated before the root's first commit rebuilds in
// the right order. Committer time does not know that the directory's
// timeline forked from the root's commit: a batch that folded the older
// history first would graft it onto the empty tree — an object git never
// stores — and the graft used to fail there. The failure was swallowed, and
// ls-remote listed nothing.
func TestRebuildFoldsADirectoryAfterItsForkPoint(t *testing.T) {
	support.NeedGit(t)
	var gw *gitwire.Server
	s := support.NewServerTuned(t, func(g *gitwire.Server, _ *storage.ObjectService) { gw = g })

	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "readme-v1\n")
	support.Write(t, filepath.Join(src, "app", "x.go"), "package app\n")
	support.Git(t, src, "add", "-A")
	support.GitDated(t, src, 1_700_000_900, "commit", "-qm", "root begins")
	support.Git(t, src, "push", "-q", s.RepoURL("dated"), "main")

	work := support.CloneRepo(t, s, s.RepoURL("dated"))
	support.Git(t, work, "fetch", "-q", "origin", "refs/banyan/tree/app:refs/heads/app-proj")
	support.Git(t, work, "checkout", "-q", "app-proj")
	support.AppendLine(t, filepath.Join(work, "x.go"), "// touch\n")
	support.GitDated(t, work, 1_700_000_000, "commit", "-qam", "an older commit in the directory")
	support.Git(t, work, "push", "-q", "origin", "app-proj:refs/banyan/tree/app")

	require.NoError(t, gw.Views.ResetWoven(context.Background(), "dated", "main"))
	out := support.Git(t, "", "ls-remote", s.RepoURL("dated"))
	assert.Contains(t, out, "refs/heads/main", "the rebuilt view must still be advertised")
	fresh := support.CloneRepo(t, s, s.RepoURL("dated"))
	assert.Contains(t, support.ReadFile(t, filepath.Join(fresh, "README.md")), "readme-v1")
	assert.Contains(t, support.ReadFile(t, filepath.Join(fresh, "app", "x.go")), "touch",
		"the rebuild must fold the directory after the commit it forked from")
}
