// T269 (docs/operations/testing.md): `repo force-push` and `repo placement`
// read and turn two settings of one repository, against a real server. The
// repository is the positional, or -R's.
package cli

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
)

func TestCLIRepoSwitches(t *testing.T) {
	support.NeedGit(t)
	s := support.NewServer(t)
	src := support.SeedRepo(t, s, "switches")
	support.Git(t, src, "push", "-q", s.RepoURL("switches"), "main")
	t.Setenv("BANYAN_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("BANYAN_HOME", t.TempDir())
	t.Setenv("BANYAN_SERVER", s.URL)
	t.Setenv("BANYAN_TOKEN", "")
	t.Setenv("BANYAN_USER", "")

	// force-push: off where every repository starts; --on turns it, --off
	// turns it back, and a read sees each turn.
	stdout, stderr, code := runCLI(t, "repo", "force-push", "switches")
	require.Zero(t, code, stderr)
	assert.Equal(t, "force push off\n", stdout)
	stdout, stderr, code = runCLI(t, "repo", "force-push", "switches", "--on")
	require.Zero(t, code, stderr)
	assert.Equal(t, "force push on\n", stdout)
	stdout, stderr, code = runCLI(t, "repo", "force-push", "switches", "--json")
	require.Zero(t, code, stderr)
	assert.JSONEq(t, `{"repo":"switches","enabled":true}`, stdout)
	_, stderr, code = runCLI(t, "repo", "force-push", "switches", "--on", "--off")
	assert.Equal(t, 2, code, "two directions at once is a usage error, sent nowhere")
	assert.Contains(t, stderr, "--on and --off disagree")
	stdout, stderr, code = runCLI(t, "repo", "force-push", "switches", "--off")
	require.Zero(t, code, stderr)
	assert.Equal(t, "force push off\n", stdout)
	stdout, stderr, code = runCLI(t, "-R", "switches", "repo", "force-push")
	require.Zero(t, code, stderr)
	assert.Equal(t, "force push off\n", stdout, "-R names the repository as well as the positional does")

	// placement: the cluster's default where every repository starts;
	// --replicas sets the target, and 0 is the default again.
	stdout, stderr, code = runCLI(t, "repo", "placement", "switches")
	require.Zero(t, code, stderr)
	assert.Equal(t, "replicas 0 (the cluster's default)\n", stdout)
	stdout, stderr, code = runCLI(t, "repo", "placement", "switches", "--replicas", "2")
	require.Zero(t, code, stderr)
	assert.Equal(t, "replicas 2\n", stdout)
	stdout, stderr, code = runCLI(t, "repo", "placement", "switches", "--json")
	require.Zero(t, code, stderr)
	assert.JSONEq(t, `{"repo":"switches","replicas":2}`, stdout)
	stdout, stderr, code = runCLI(t, "repo", "placement", "switches", "--replicas", "0")
	require.Zero(t, code, stderr)
	assert.Equal(t, "replicas 0 (the cluster's default)\n", stdout)
	_, stderr, code = runCLI(t, "repo", "placement", "switches", "--replicas", "-1")
	assert.Equal(t, 2, code)
	assert.Contains(t, stderr, "want 0")
}
