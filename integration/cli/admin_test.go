// T271 (docs/operations/testing.md): `admin nodes | timelines | subtrees |
// repack | backup` against a real stack — SQLite-backed, so the backup has
// somewhere to go.
package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
)

func TestCLIAdmin(t *testing.T) {
	support.NeedGit(t)
	dir := t.TempDir()
	s, _ := support.NewStack(t, filepath.Join(dir, "shards"), filepath.Join(dir, "meta.db"), true)
	src := support.SeedRepo(t, s, "adm")
	support.Write(t, filepath.Join(src, "lib", "a.txt"), "a-v2\n")
	support.Git(t, src, "commit", "-qam", "adm: a second push, more fragments")
	support.Git(t, src, "push", "-q", s.RepoURL("adm"), "main")
	// A directory of its own: a push into /lib's projection creates the
	// directory timeline the inventories list.
	lib := support.CloneRepo(t, s, s.TreeURL("adm", "lib"))
	support.AppendLine(t, filepath.Join(lib, "a.txt"), "a line from lib\n")
	support.Git(t, lib, "commit", "-qam", "adm: work under lib")
	support.Git(t, lib, "push", "-q", s.TreeURL("adm", "lib"), "main")
	libHead := support.HeadOf(t, lib)
	t.Setenv("BANYAN_CONFIG", filepath.Join(dir, "config.yaml"))
	t.Setenv("BANYAN_HOME", filepath.Join(dir, "home"))
	t.Setenv("BANYAN_SERVER", s.URL)
	t.Setenv("BANYAN_TOKEN", "")
	t.Setenv("BANYAN_USER", "")

	// One process is not a cluster; the listing says so in one line.
	stdout, stderr, code := runCLI(t, "admin", "nodes")
	require.Zero(t, code, stderr)
	assert.Equal(t, "single-node deployment: no storage nodes to list\n", stdout)
	stdout, stderr, code = runCLI(t, "admin", "nodes", "--json")
	require.Zero(t, code, stderr)
	assert.JSONEq(t, `{"cluster":false,"nodes":[]}`, stdout)

	// The inventories: the root timeline under /, the directory timeline
	// under /lib — a directory's branch backs no ref — and the directory
	// as the management listing sees it, with its last commit.
	stdout, stderr, code = runCLI(t, "admin", "timelines", "adm")
	require.Zero(t, code, stderr)
	assert.Regexp(t, `(?m)^/\tmain\t[0-9a-f]{8}\trefs/heads/main$`, stdout)
	assert.Regexp(t, `(?m)^/lib\tmain\t`+regexp.QuoteMeta(libHead[:8])+`\t$`, stdout, stdout)
	stdout, stderr, code = runCLI(t, "admin", "subtrees", "adm")
	require.Zero(t, code, stderr)
	assert.Regexp(t, `(?m)^/lib \(projected\)\n  main\t`+regexp.QuoteMeta(libHead[:8])+`\t.+\tadm: work under lib$`, stdout, stdout)

	// A floor above the pack count leaves the fragments alone; without
	// one a repack folds some and says what changed, and the next round
	// starts from where this one ended.
	stdout, stderr, code = runCLI(t, "admin", "repack", "adm", "--min-packs", "1000")
	require.Zero(t, code, stderr)
	m := regexp.MustCompile(`^packs (\d+) → (\d+) · objects 0 · `).FindStringSubmatch(stdout)
	require.NotNil(t, m, stdout)
	assert.Equal(t, m[1], m[2], stdout)
	fragments, _ := strconv.Atoi(m[1])
	assert.GreaterOrEqual(t, fragments, 3, "three pushes leave as many fragments")
	_, stderr, code = runCLI(t, "admin", "repack", "adm", "--min-packs", "many")
	assert.Equal(t, 2, code)
	assert.Contains(t, stderr, "a pack count")

	stdout, stderr, code = runCLI(t, "admin", "repack", "adm")
	require.Zero(t, code, stderr)
	m = regexp.MustCompile(`^packs (\d+) → (\d+) · objects (\d+) · .+ → .+ · delta (on|off)\n$`).FindStringSubmatch(stdout)
	require.NotNil(t, m, stdout)
	assert.Equal(t, strconv.Itoa(fragments), m[1], stdout)
	after, _ := strconv.Atoi(m[2])
	assert.Less(t, after, fragments, stdout)
	assert.NotEqual(t, "0", m[3], "the merged objects are counted")
	stdout, stderr, code = runCLI(t, "admin", "repack", "adm", "--json", "--jq", ".PacksBefore")
	require.Zero(t, code, stderr)
	assert.Equal(t, m[2]+"\n", stdout)

	// The backup lands where the server is told, once.
	snap := filepath.Join(dir, "snap.db")
	stdout, stderr, code = runCLI(t, "admin", "backup", snap)
	require.Zero(t, code, stderr)
	assert.Equal(t, "backup ok: "+snap+"\n", stdout)
	info, err := os.Stat(snap)
	require.NoError(t, err)
	assert.Greater(t, info.Size(), int64(0))
	_, stderr, code = runCLI(t, "admin", "backup", snap)
	assert.Equal(t, 1, code, "a path that exists is a conflict (409), not a fault: stderr:%s", stderr)
	assert.Contains(t, stderr, "CONFLICT")
	assert.Contains(t, stderr, "already exists")
}
