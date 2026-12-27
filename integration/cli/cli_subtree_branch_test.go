// cli_subtree_branch_test.go — T255 (docs/operations/testing.md): the
// branch family on a subtree (docs/design/subtree-parity.md §5). --subtree
// picks the directory's branches — or the workspace's subtree does, inside a
// subtree clone — and what the CLI writes is read back by a REAL git client
// at /tree/<dir>.
package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
)

func TestCLIBranchesOnASubtree(t *testing.T) {
	support.NeedGit(t)
	s := support.NewServer(t)
	t.Setenv("BANYAN_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("BANYAN_HOME", t.TempDir())
	t.Setenv("BANYAN_SERVER", s.URL)
	t.Setenv("BANYAN_TOKEN", "")
	t.Setenv("BANYAN_USER", "")

	src := support.SeedRepo(t, s, "demo") // README.md + lib/a.txt + lib/nested/SHARED.txt
	support.Git(t, src, "checkout", "-qb", "feature")
	support.AppendLine(t, filepath.Join(src, "lib", "a.txt"), "from the root\n")
	support.Git(t, src, "commit", "-qam", "feature changes lib")
	support.Git(t, src, "push", "-q", s.RepoURL("demo"), "feature")
	support.Git(t, src, "checkout", "-q", "main")
	lsRemote := func(url string) map[string]string {
		t.Helper()
		refs := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(support.Git(t, src, "ls-remote", url)), "\n") {
			if f := strings.Fields(line); len(f) == 2 {
				refs[f[1]] = f[0]
			}
		}
		return refs
	}
	libURL, rootURL := s.TreeURL("demo", "lib"), s.RepoURL("demo")
	lib, roots := func() map[string]string { return lsRemote(libURL) }, func() map[string]string { return lsRemote(rootURL) }
	// onLib runs the CLI on the demo repository's lib directory, with no
	// workspace around.
	onLib := func(args ...string) (string, string, int) {
		return runCLI(t, append([]string{"-R", "demo", "--subtree", "/lib"}, args...)...)
	}

	// The listing is the directory's: every root branch's view at the path.
	out, errb, code := onLib("branch", "ls")
	require.Zero(t, code, errb)
	assert.ElementsMatch(t, []string{lib()["refs/heads/feature"][:8] + " feature", lib()["refs/heads/main"][:8] + " main"},
		strings.Split(strings.TrimRight(out, "\n"), "\n"))

	// A branch of the directory's own, from the default branch's view and
	// from a named one; the root does not have either.
	out, errb, code = onLib("branch", "create", "topic")
	require.Zero(t, code, errb)
	assert.Equal(t, "created refs/heads/topic at "+lib()["refs/heads/main"][:8]+" (from HEAD)\n", out)
	assert.Equal(t, lib()["refs/heads/main"], lib()["refs/heads/topic"])
	_, errb, code = onLib("branch", "create", "feat-lib", "--from", "feature")
	require.Zero(t, code, errb)
	assert.Equal(t, lib()["refs/heads/feature"], lib()["refs/heads/feat-lib"])
	for _, name := range []string{"topic", "feat-lib"} {
		assert.NotContains(t, roots(), "refs/heads/"+name, "%s is the directory's own", name)
	}

	// The CAS: the same name again is the server's conflict.
	_, errb, code = onLib("branch", "create", "topic")
	assert.Equal(t, 1, code, "stderr:%s", errb)
	assert.Contains(t, errb, "CONFLICT_REF_CAS")
	// A name the root has is the whole repository's.
	featureLib := lib()["refs/heads/feature"]
	_, errb, code = onLib("branch", "create", "feature")
	assert.Equal(t, 2, code, "stderr:%s", errb)
	assert.Contains(t, errb, "SHARED_BRANCH")
	assert.Equal(t, featureLib, lib()["refs/heads/feature"], "the branch did not move")

	// Rename is two writes on the directory; a root branch is refused
	// before either is made.
	out, errb, code = onLib("branch", "rename", "topic", "renamed")
	require.Zero(t, code, errb)
	assert.Equal(t, "renamed refs/heads/topic -> refs/heads/renamed ("+lib()["refs/heads/main"][:8]+")\n", out)
	_, has := lib()["refs/heads/topic"]
	assert.False(t, has)
	assert.Equal(t, lib()["refs/heads/main"], lib()["refs/heads/renamed"])
	_, errb, code = onLib("branch", "rename", "feature", "feat2")
	assert.Equal(t, 2, code, "stderr:%s", errb)
	assert.Contains(t, errb, "whole repository")
	assert.Contains(t, lib(), "refs/heads/feature", "nothing was written")
	assert.NotContains(t, lib(), "refs/heads/feat2")

	// Delete by the advertised head; a root branch is the root's to delete,
	// and the message says where.
	out, errb, code = onLib("branch", "delete", "renamed")
	require.Zero(t, code, errb)
	assert.Regexp(t, `^deleted refs/heads/renamed \(was [0-9a-f]{8}\)\n$`, out)
	assert.NotContains(t, lib(), "refs/heads/renamed")
	_, errb, code = onLib("branch", "delete", "feature")
	assert.Equal(t, 2, code, "stderr:%s", errb)
	assert.Contains(t, errb, "delete it in the root repository")
	assert.Contains(t, lib(), "refs/heads/feature")
	assert.Contains(t, roots(), "refs/heads/feature")

	// Tags are the root's.
	_, errb, code = onLib("tag", "create", "v1")
	assert.Equal(t, 2, code, "stderr:%s", errb)
	assert.Contains(t, errb, "root repository")

	// A commit onto a branch that does not exist yet makes the directory's
	// own branch first, at the default branch's view — not a root branch at
	// a subtree commit.
	local := filepath.Join(t.TempDir(), "a.txt")
	require.NoError(t, os.WriteFile(local, []byte("fresh in lib\n"), 0o644))
	_, errb, code = onLib("file", "commit", "-b", "fresh", "-m", "fresh", "--put", "a.txt="+local)
	require.Zero(t, code, errb)
	g := support.CloneRepo(t, s, libURL)
	assert.Equal(t, "fresh in lib\n", support.Git(t, g, "show", "origin/fresh:a.txt"))
	assert.NotContains(t, roots(), "refs/heads/fresh", "the root does not have it")

	// --json answers the family as an array; bare branch lists too.
	out, errb, code = onLib("branch", "--json")
	require.Zero(t, code, errb)
	var refs []struct {
		Name string `json:"name"`
		Head string `json:"head"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &refs))
	var names []string
	for _, r := range refs {
		names = append(names, strings.TrimPrefix(r.Name, "refs/heads/"))
	}
	sort.Strings(names)
	assert.Equal(t, []string{"feat-lib", "feature", "fresh", "main"}, names)

	// Inside a subtree clone the workspace's subtree is the one meant.
	ws := filepath.Join(t.TempDir(), "lib")
	_, errb, code = runCLI(t, "clone", libURL, ws)
	require.Zero(t, code, errb)
	out, errb, code = runCLI(t, "-C", ws, "branch", "delete", "feat-lib")
	require.Zero(t, code, errb)
	assert.NotContains(t, lib(), "refs/heads/feat-lib")
}
