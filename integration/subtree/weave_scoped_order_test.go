package subtree

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// A subtree view appends three families of entries after its prefix, and
// two of them used to land as a whole scoped tree — a projection of a
// root-local commit (kind 0) and an ancestor-scope commit (kind 2) — where
// the root weave folds a root commit as its change since T227. A root
// commit made beside a directory's earlier change therefore undid that
// change in the directory's own view while the root view kept it (T249).
// The entries now land as their change against their first parent.
func TestASubtreeViewKeepsWhatFoldedBeforeAProjection(t *testing.T) {
	support.NeedGit(t)
	for _, tc := range []struct {
		name string
		lib  bool // a deeper directory's local, dated before the other two
	}{
		{"own local, then the root beside it", false},
		{"a deeper local too", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gw *gitwire.Server
			s := support.NewServerTuned(t, func(g *gitwire.Server, _ *storage.ObjectService) { gw = g })
			const repo = "scoped"
			src := t.TempDir()
			support.Git(t, src, "init", "-q", "-b", "main", ".")
			support.Write(t, filepath.Join(src, "README.md"), "readme-v1\n")
			support.Write(t, filepath.Join(src, "app", "x.go"), "package app\n")
			support.Write(t, filepath.Join(src, "app", "lib", "y.go"), "package lib\n")
			support.Git(t, src, "add", "-A")
			support.GitDated(t, src, 1_699_999_000, "commit", "-qm", "seed")
			support.Git(t, src, "push", "-q", s.RepoURL(repo), "main")

			work := support.CloneRepo(t, s, s.RepoURL(repo))
			if tc.lib {
				// The deeper directory lands its own change first.
				lib := support.CloneRepo(t, s, s.TreeURL(repo, "app/lib"))
				support.AppendLine(t, filepath.Join(lib, "y.go"), "// l1\n")
				support.GitDated(t, lib, 1_700_000_000, "commit", "-qam", "l1 in app/lib")
				support.Git(t, lib, "push", "-q", "origin", "main")
			}

			// The directory commits (X1) on the app projection and lands it;
			// then the root commits beside it (R1, on a main that has neither
			// change). One receive-pack orders the root ref first, and R1
			// moves the directory's view, so the two go as two pushes: the
			// root's with force, which the root face takes as it always did.
			support.Git(t, work, "fetch", "-q", "origin", "refs/banyan/tree/app:refs/heads/app-proj")
			support.Git(t, work, "checkout", "-q", "app-proj")
			support.AppendLine(t, filepath.Join(work, "x.go"), "// x1\n")
			support.GitDated(t, work, 1_700_000_020, "commit", "-qam", "x1 in app")
			support.Git(t, work, "push", "-q", "origin", "app-proj:refs/banyan/tree/app")
			support.Git(t, work, "checkout", "-q", "main")
			support.Write(t, filepath.Join(work, "app", "z.go"), "package app\n")
			support.Git(t, work, "add", "-A")
			support.GitDated(t, work, 1_700_000_060, "commit", "-qm", "r1 at the root")
			support.Git(t, work, "fetch", "-q", "origin") // tracking refs catch up; local main stays on the seed
			out, err := support.GitTry(work, "push", "--force", "-q", "origin", "main")
			require.NoError(t, err, "the root push must land:\n%s", out)

			allThree := func(label string) {
				fresh := support.CloneRepo(t, s, s.TreeURL(repo, "app"))
				assert.Contains(t, support.ReadFile(t, filepath.Join(fresh, "x.go")), "x1",
					"%s: the root commit's whole scoped tree undid the directory's own change", label)
				assert.Equal(t, "package app\n", support.ReadFile(t, filepath.Join(fresh, "z.go")), label)
				if tc.lib {
					assert.Contains(t, support.ReadFile(t, filepath.Join(fresh, "lib", "y.go")), "l1",
						"%s: the deeper directory's change was undone too", label)
				}
				// The root view keeps every change; the directory's view is
				// not allowed to know less about its own path.
				top := support.CloneRepo(t, s, s.RepoURL(repo))
				assert.Contains(t, support.ReadFile(t, filepath.Join(top, "app", "x.go")), "x1", label)
				assert.Equal(t, "package app\n", support.ReadFile(t, filepath.Join(top, "app", "z.go")), label)
				if tc.lib {
					assert.Contains(t, support.ReadFile(t, filepath.Join(top, "app", "lib", "y.go")), "l1", label)
				}
			}
			allThree("after the push")
			// The same commits in one batch, without a race.
			require.NoError(t, gw.Views.ResetWoven(context.Background(), repo, "main"))
			allThree("after a rebuild")
		})
	}
}

// The other whole-tree entry was an ancestor-scope commit (kind 2): a
// directory changes a path a deeper directory had already changed into,
// and the view in between undid the deeper change (T249). The content guard
// refuses such a push into a directory unless the repository's force-push
// switch is on, so the test opens it.
func TestASubtreeViewKeepsWhatFoldedBeforeAnAncestorCommit(t *testing.T) {
	support.NeedGit(t)
	var gw *gitwire.Server
	s := support.NewServerTuned(t, func(g *gitwire.Server, _ *storage.ObjectService) { gw = g })
	const repo = "ancestor"
	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "readme-v1\n")
	support.Write(t, filepath.Join(src, "a", "b", "c", "x.go"), "package c\n")
	support.Write(t, filepath.Join(src, "a", "b", "c", "d", "y.go"), "package d\n")
	support.Git(t, src, "add", "-A")
	support.GitDated(t, src, 1_699_999_000, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", s.RepoURL(repo), "main")

	// Both clones are taken on the seed, so each commits beside the other.
	up := support.CloneRepo(t, s, s.TreeURL(repo, "a/b"))
	deep := support.CloneRepo(t, s, s.TreeURL(repo, "a/b/c/d"))
	support.AppendLine(t, filepath.Join(deep, "y.go"), "// l1\n")
	support.GitDated(t, deep, 1_700_000_000, "commit", "-qam", "l1 in a/b/c/d")
	support.Git(t, deep, "push", "-q", "origin", "main")

	support.AppendLine(t, filepath.Join(up, "c", "x.go"), "// a1\n")
	support.GitDated(t, up, 1_700_000_060, "commit", "-qam", "a1 in a/b")
	req, err := http.NewRequest(http.MethodPut, s.URL+"/api/v1/repos/"+repo+"/force-push",
		strings.NewReader(`{"enabled":true}`))
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	out, err := support.GitTry(up, "push", "--force", "-q", "origin", "main")
	require.NoError(t, err, "the rewound directory push must land:\n%s", out)

	both := func(label string) {
		fresh := support.CloneRepo(t, s, s.TreeURL(repo, "a/b/c"))
		assert.Contains(t, support.ReadFile(t, filepath.Join(fresh, "x.go")), "a1", label)
		assert.Contains(t, support.ReadFile(t, filepath.Join(fresh, "d", "y.go")), "l1",
			"%s: the ancestor commit's whole scoped tree undid the deeper directory's change", label)
	}
	both("after the push")
	require.NoError(t, gw.Views.ResetWoven(context.Background(), repo, "main"))
	both("after a rebuild")
}
