package subtree

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/model"
)

// lsRemoteNames lists the ref names a URL advertises.
func lsRemoteNames(t *testing.T, url string) []string {
	t.Helper()
	var names []string
	for _, line := range strings.Split(support.Git(t, "", "ls-remote", url), "\n") {
		if f := strings.Fields(strings.TrimSpace(line)); len(f) == 2 {
			names = append(names, f[1])
		}
	}
	return names
}

// A directory advertises every branch (docs/design/subtree-parity.md §2):
// each root branch's view at the path, and each branch the root does not
// have that keeps a timeline of its own there. It advertised HEAD and the
// default branch alone (T251), so a subtree clone could not see — let alone
// work on — another branch. A branch whose history never had the path is
// left out, HEAD stays on the default branch, and the root's list is not
// touched.
func TestASubtreeAdvertisesEveryBranch(t *testing.T) {
	support.NeedGit(t)
	s, ms, _ := support.NewServerPlane(t)
	const repo = "branches"
	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "readme-v1\n")
	support.Write(t, filepath.Join(src, "lib", "a.txt"), "a-v1\n")
	support.Write(t, filepath.Join(src, "app", "x.go"), "package app\n")
	support.Write(t, filepath.Join(src, "app", "lib", "y.go"), "package lib\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", s.RepoURL(repo), "main")

	// Two more root branches: one changes the directory, one does not; and
	// an unrelated history that never had the directory.
	work := support.CloneRepo(t, s, s.RepoURL(repo))
	support.Git(t, work, "checkout", "-qb", "feature")
	support.AppendLine(t, filepath.Join(work, "lib", "a.txt"), "a-v2 from feature\n")
	support.Git(t, work, "commit", "-qam", "feature changes lib")
	support.Git(t, work, "push", "-q", "origin", "feature")
	support.Git(t, work, "checkout", "-qb", "docs", "main")
	support.AppendLine(t, filepath.Join(work, "README.md"), "readme-v2\n")
	support.Git(t, work, "commit", "-qam", "docs only")
	support.Git(t, work, "push", "-q", "origin", "docs")
	orphan := support.CloneRepo(t, s, s.RepoURL(repo))
	support.Git(t, orphan, "checkout", "-q", "--orphan", "fresh")
	support.Git(t, orphan, "rm", "-rq", "--cached", "README.md", "lib")
	support.Git(t, orphan, "commit", "-qm", "fresh: app only")
	support.Git(t, orphan, "push", "-q", "origin", "fresh")

	libURL := s.TreeURL(repo, "lib")
	assert.ElementsMatch(t, []string{"HEAD", "refs/heads/main", "refs/heads/feature", "refs/heads/docs"}, lsRemoteNames(t, libURL),
		"every root branch's view at the path; the unrelated history never had it")
	assert.Equal(t, lsRemoteRef(t, libURL, "refs/heads/main"), lsRemoteRef(t, libURL, "HEAD"), "HEAD stays on the default branch")

	// Each is that branch's view of the directory: the clone carries all
	// three, and each shows what its branch has there.
	lib := support.CloneRepo(t, s, libURL)
	out := support.Git(t, lib, "for-each-ref", "--format=%(refname:short)", "--exclude=refs/remotes/origin/HEAD", "refs/remotes/origin/")
	assert.ElementsMatch(t, []string{"origin/docs", "origin/feature", "origin/main"}, strings.Fields(out))
	assert.Equal(t, "a-v1\na-v2 from feature\n", support.Git(t, lib, "show", "origin/feature:a.txt"))
	assert.Equal(t, "a-v1\n", support.Git(t, lib, "show", "origin/docs:a.txt"))
	assert.Equal(t, "a-v1\n", support.Git(t, lib, "show", "origin/main:a.txt"))
	support.FsckClean(t, lib)

	// A branch the root does not have, on a timeline of the directory's own:
	// advertised there, absent from the root.
	require.NoError(t, ms.EnsureTimeline(context.Background(),
		model.Timeline{Repo: repo, Anchor: "/lib", Name: "local"}, model.OID(support.HeadOf(t, lib)), ""))
	assert.ElementsMatch(t, []string{"HEAD", "refs/heads/docs", "refs/heads/feature", "refs/heads/local", "refs/heads/main"},
		lsRemoteNames(t, libURL))
	var roots []string // the root also advertises its projection refs; the branches are what matter here
	for _, name := range lsRemoteNames(t, s.RepoURL(repo)) {
		if !strings.HasPrefix(name, "refs/banyan/") {
			roots = append(roots, name)
		}
	}
	assert.ElementsMatch(t, []string{"HEAD", "refs/heads/docs", "refs/heads/feature", "refs/heads/fresh", "refs/heads/main"},
		roots, "the root's list is the root's")

	// A directory below the top level advertises the same way — the
	// unrelated history carries this one.
	deepURL := s.TreeURL(repo, "app/lib")
	assert.ElementsMatch(t, []string{"HEAD", "refs/heads/docs", "refs/heads/feature", "refs/heads/fresh", "refs/heads/main"}, lsRemoteNames(t, deepURL))
	assert.Equal(t, lsRemoteRef(t, deepURL, "refs/heads/main"), lsRemoteRef(t, deepURL, "HEAD"))
	assert.Equal(t, "package lib\n", support.Git(t, support.CloneRepo(t, s, deepURL), "show", "origin/feature:y.go"))
}
