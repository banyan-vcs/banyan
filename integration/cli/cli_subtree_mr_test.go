// cli_subtree_mr_test.go — T258 (docs/operations/testing.md): merge
// requests on a subtree (docs/design/subtree-parity.md §4). --subtree — or
// the workspace's subtree, inside a subtree clone — opens the request at the
// directory and lists the directory's; what the CLI writes is read back over
// the API and by a REAL git client at /tree/<dir>.
package cli

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
)

func TestCLIMergeRequestsOnASubtree(t *testing.T) {
	support.NeedGit(t)
	s := support.NewServer(t)
	t.Setenv("BANYAN_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("BANYAN_HOME", t.TempDir())
	t.Setenv("BANYAN_SERVER", s.URL)
	t.Setenv("BANYAN_TOKEN", "")
	t.Setenv("BANYAN_USER", "")
	support.SeedRepo(t, s, "mr") // README.md + lib/a.txt + lib/nested/SHARED.txt
	on := func(args ...string) (string, string, int) {
		return runCLI(t, append([]string{"-R", "mr", "--subtree", "/lib"}, args...)...)
	}
	libURL := s.TreeURL("mr", "lib")
	lib := support.CloneRepo(t, s, libURL)
	support.Git(t, lib, "checkout", "-qb", "topic")
	support.Write(t, filepath.Join(lib, "a.txt"), "the topic's take\n")
	support.Git(t, lib, "commit", "-qam", "topic in lib")
	support.Git(t, lib, "push", "-q", "origin", "topic")

	// Opened at the directory: the link is the repository's, the record's
	// anchor is the directory's.
	out, errb, code := on("merge-request", "open", "topic", "main", "lib: the topic")
	require.Zero(t, code, errb)
	assert.Equal(t, "!1 "+s.URL+"/r/mr/-/merge_requests/1\n", out)
	// Listed at the directory; the repository's own list names the directory.
	out, errb, code = on("merge-request", "ls")
	require.Zero(t, code, errb)
	assert.Equal(t, "!1   open    lib: the topic           topic → main (local)\n", out)
	out, errb, code = runCLI(t, "-R", "mr", "merge-request", "ls")
	require.Zero(t, code, errb)
	assert.Equal(t, "/lib!1   open    lib: the topic           topic → main (local)\n", out, "the repository's list names the directory")
	out, errb, code = runCLI(t, "-R", "mr", "merge-request", "ls", "--subtree", "/app")
	require.Zero(t, code, errb)
	assert.Empty(t, out, "another directory's list does not have it")
	// The detail carries the anchor and reads the branches there.
	out, errb, code = on("merge-request", "show", "1", "--json")
	require.Zero(t, code, errb)
	assert.Contains(t, out, `"anchor": "/lib"`)
	assert.Contains(t, out, `"mergeable": true`)
	// Inside a subtree clone the workspace's subtree is the one meant.
	ws := filepath.Join(t.TempDir(), "lib")
	_, errb, code = runCLI(t, "clone", libURL, ws)
	require.Zero(t, code, errb)
	out, _, code = runCLI(t, "-C", ws, "merge-request", "ls")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "lib: the topic")
}
