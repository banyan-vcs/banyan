// cli_subtree_history_test.go — T256 (docs/operations/testing.md): the log
// and the blame of a subtree (docs/design/subtree-parity.md §5). With the
// workspace's subtree — or --subtree — they read the directory's view: the
// history a REAL git client sees in a clone of /tree/<dir>, with the same
// commit ids.
package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
)

func TestCLILogAndBlameOnASubtree(t *testing.T) {
	support.NeedGit(t)
	s := support.NewServer(t)
	t.Setenv("BANYAN_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("BANYAN_HOME", t.TempDir())
	t.Setenv("BANYAN_SERVER", s.URL)
	t.Setenv("BANYAN_TOKEN", "")
	t.Setenv("BANYAN_USER", "")

	src := support.SeedRepo(t, s, "hist") // README.md + lib/a.txt + lib/nested/SHARED.txt
	support.Git(t, src, "checkout", "-qb", "feature")
	support.AppendLine(t, filepath.Join(src, "lib", "a.txt"), "from the root\n")
	support.Git(t, src, "commit", "-qam", "feature changes lib")
	support.Git(t, src, "push", "-q", s.RepoURL("hist"), "feature")
	support.Git(t, src, "checkout", "-q", "main")
	on := func(args ...string) (string, string, int) {
		return runCLI(t, append([]string{"-R", "hist", "--subtree", "/lib"}, args...)...)
	}
	local := filepath.Join(t.TempDir(), "a.txt")
	support.Write(t, local, "a-v1\nfrom the root\nin lib\n")
	_, errb, code := on("file", "commit", "-m", "in lib", "--put", "a.txt="+local)
	require.Zero(t, code, errb)

	// The directory's log is its clone's: the same commits, newest first,
	// under the ids git shows.
	g := support.CloneRepo(t, s, s.TreeURL("hist", "lib"))
	wantIDs := strings.Fields(support.Git(t, g, "log", "--format=%H", "origin/main"))
	wantSubjects := strings.Split(strings.TrimRight(support.Git(t, g, "log", "--format=%s", "origin/main"), "\n"), "\n")
	out, errb, code := on("log", "-n", "100")
	require.Zero(t, code, errb)
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	require.Len(t, lines, len(wantSubjects))
	for i, line := range lines {
		id, subject, _ := strings.Cut(line, " ")
		assert.Equal(t, wantIDs[i][:8], id, "commit %d", i)
		assert.Equal(t, wantSubjects[i], subject, "commit %d", i)
	}
	assert.Equal(t, "in lib", wantSubjects[0], "the directory's own commit is newest")

	// A path is relative to the directory; a revision is read at the directory.
	out, _, code = on("log", "-n", "100", "nested")
	require.Zero(t, code, errb)
	assert.Len(t, strings.Split(strings.TrimRight(out, "\n"), "\n"), 1, "one commit touched nested/")
	out, _, code = on("log", "-n", "100", "--rev", "feature")
	require.Zero(t, code, errb)
	featureLines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	require.Len(t, featureLines, 2)
	assert.Contains(t, featureLines[0], "feature changes lib")
	assert.NotContains(t, out, "in lib", "the directory's commit is on main, not on feature")
	// Without --subtree the same log is the root's, where the directory's
	// commit is folded in as well.
	out, errb, code = runCLI(t, "-R", "hist", "log", "-n", "100")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "in lib")
	assert.NotEqual(t, wantIDs[0][:8]+" in lib", strings.Split(out, "\n")[0], "the root's history carries it under another id")

	// The blame of a file at the directory names the commits the directory's
	// clone shows, the directory's own commit included.
	out, errb, code = on("blame", "a.txt")
	require.Zero(t, code, errb)
	blameLines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	require.Len(t, blameLines, 3)
	assert.Contains(t, blameLines[0], " a-v1")
	assert.Contains(t, blameLines[1], "from the root")
	assert.Contains(t, blameLines[2], "in lib")
	assert.Contains(t, blameLines[2], wantIDs[0][:8], "the directory's own commit by its id")
	// Raw is git's own format.
	out, errb, code = on("blame", "a.txt", "--raw")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "author ")

	// Inside a subtree clone the workspace's subtree is the one meant, with no
	// flag said.
	ws := filepath.Join(t.TempDir(), "lib")
	_, errb, code = runCLI(t, "clone", s.TreeURL("hist", "lib"), ws)
	require.Zero(t, code, errb)
	out, _, code = runCLI(t, "-C", ws, "log", "-n", "100")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "in lib")
}
