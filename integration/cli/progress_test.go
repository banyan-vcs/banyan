// progress_test.go — the progress line on a real stack (docs/client/cli.md
// §5c): a clone, a pull and a fetch-objects report what they receive, and
// their result lines end with what moved. Every test here opts in with
// BANYAN_PROGRESS=always — each phase prints at once, whatever the clock —
// and asserts the lines that do not depend on time.
package cli

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/cliproto"
)

// frameTotals is what the server announces for a repo's full frame: the
// objects it carries and the trees among them.
func frameTotals(t *testing.T, s *support.Server, repo string) (objects, trees int) {
	t.Helper()
	resp, err := http.Post(s.URL+"/api/v1/fetch-trees", "application/json",
		strings.NewReader(fmt.Sprintf(`{"repo":%q,"format":"binz"}`, repo)))
	require.NoError(t, err)
	defer resp.Body.Close()
	_, err = cliproto.ParseProgress(resp.Body, &cliproto.Progress{
		Header: func(tr, bl, de, _ int, _ int64) { objects, trees = tr+bl+de, tr },
	})
	require.NoError(t, err)
	return objects, trees
}

func stderrLines(stderr string) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSuffix(stderr, "\n"), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// oneLine requires exactly one line matching the pattern.
func oneLine(t *testing.T, lines []string, pattern string) string {
	t.Helper()
	re := regexp.MustCompile(pattern)
	var hits []string
	for _, l := range lines {
		if re.MatchString(l) {
			hits = append(hits, l)
		}
	}
	require.Len(t, hits, 1, "want one line matching %q in %q", pattern, lines)
	return hits[0]
}

func TestCLIProgressCloneAndPull(t *testing.T) {
	support.NeedGit(t)
	t.Setenv("BANYAN_PROGRESS", "always")
	s := support.NewServer(t)
	src := support.SeedRepo(t, s, "prog")
	// One file well past the delta threshold, so the pull sends a delta.
	big := strings.Repeat("payload line for the progress test\n", 4096)
	support.Write(t, filepath.Join(src, "big.txt"), big)
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "prog: a file to receive")
	support.Git(t, src, "push", "-q", s.RepoURL("prog"), "main")
	objects, trees := frameTotals(t, s, "prog")

	ws := filepath.Join(t.TempDir(), "ws")
	stdout, stderr, code := runCLI(t, "clone", s.RepoURL("prog"), ws)
	require.Zero(t, code, "clone failed: %s %s", stdout, stderr)
	lines := stderrLines(stderr)
	// The line opens before the server answers, with no total yet; every
	// phase is a start line and a closing one, and nothing else leaks.
	oneLine(t, lines, `^clone: receiving objects 0 objects · 0s$`)
	oneLine(t, lines, fmt.Sprintf(`^clone: received %d objects · .+ in \d+s$`, objects))
	oneLine(t, lines, `^clone: walking tree 0 trees · 0s$`)
	oneLine(t, lines, fmt.Sprintf(`^clone: walked %d trees in \d+s$`, trees))
	files := regexp.MustCompile(`^cloned prog \(branch main, (\d+) files, head [0-9a-f]{8}\) — .+ in \d+s$`)
	result := strings.TrimSuffix(stdout, "\n")
	m := files.FindStringSubmatch(result)
	require.NotNil(t, m, "stdout: %q", stdout)
	oneLine(t, lines, fmt.Sprintf(`^clone: writing files 0 of %s files \(0%%\) · 0s$`, m[1]))
	oneLine(t, lines, fmt.Sprintf(`^clone: wrote %s files in \d+s$`, m[1]))
	assert.Len(t, lines, 6, "stderr: %q", lines)

	// A pull receives the delta and writes the one changed file.
	support.Write(t, filepath.Join(src, "big.txt"), big+"one more line\n")
	support.Git(t, src, "commit", "-qam", "prog: edit big")
	support.Git(t, src, "push", "-q", s.RepoURL("prog"), "main")
	stdout, stderr, code = runCLI(t, "-C", ws, "pull")
	require.Zero(t, code, "pull failed: %s %s", stdout, stderr)
	lines = stderrLines(stderr)
	oneLine(t, lines, `^pull: resolving deltas 0 of 1 delta \(0%\) · 0s$`)
	oneLine(t, lines, `^pull: resolved 1 delta in \d+s$`)
	oneLine(t, lines, `^pull: writing files 0 of 1 file \(0%\) · 0s$`)
	oneLine(t, lines, `^pull: wrote 1 file in \d+s$`)
	oneLine(t, lines, `^pull: walked \d+ trees in \d+s$`)
	oneLine(t, lines, `^pull: received \d+ objects · .+ in \d+s$`)
	assert.Len(t, lines, 8, "stderr: %q", lines)
	assert.Regexp(t, `^updated to [0-9a-f]{8} \(1 changed, 0 added, 0 deleted\) — .+ in \d+s$`, strings.TrimSuffix(stdout, "\n"))

	// Nothing to receive: the result line is the old one, byte for byte.
	stdout, stderr, code = runCLI(t, "-C", ws, "pull")
	require.Zero(t, code, "pull failed: %s %s", stdout, stderr)
	assert.Equal(t, "Already up to date.", strings.TrimSuffix(stdout, "\n"))
	for _, l := range stderrLines(stderr) {
		assert.Regexp(t, `^pull: (receiving objects 0 objects|received 0 objects|walked \d+ trees)`, l)
	}

	// fetch-objects counts what it was asked for.
	head := strings.TrimSpace(support.Git(t, src, "rev-parse", "HEAD:big.txt"))
	tree := strings.TrimSpace(support.Git(t, src, "rev-parse", "HEAD^{tree}"))
	stdout, stderr, code = runCLI(t, "-C", ws, "fetch-objects", head, tree)
	require.Zero(t, code, "fetch-objects failed: %s %s", stdout, stderr)
	lines = stderrLines(stderr)
	assert.Equal(t, []string{
		"fetch-objects: fetching objects 0 of 2 objects (0%) · 0s",
	}, lines[:1], "stderr: %q", lines)
	oneLine(t, lines, `^fetch-objects: fetched 2 objects · .+ in \d+s$`)
	assert.Len(t, lines, 2, "stderr: %q", lines)
	assert.Regexp(t, `^fetched 2 objects — .+ in \d+s$`, strings.TrimSuffix(stdout, "\n"))
}

func TestCLIProgressCommit(t *testing.T) {
	support.NeedGit(t)
	t.Setenv("BANYAN_PROGRESS", "always")
	s := support.NewServer(t)
	src := support.SeedRepo(t, s, "commits")
	support.Git(t, src, "push", "-q", s.RepoURL("commits"), "main")
	ws := filepath.Join(t.TempDir(), "ws")
	_, _, code := runCLI(t, "clone", s.RepoURL("commits"), ws)
	require.Zero(t, code)

	// A new file and an edited one: read whole, then uploaded as one frame.
	support.Write(t, filepath.Join(ws, "notes.txt"), strings.Repeat("a line of notes\n", 300))
	support.Write(t, filepath.Join(ws, "README.md"), "edited\n")
	stdout, stderr, code := runCLI(t, "-C", ws, "commit", "-m", "two files")
	require.Zero(t, code, "commit failed: %s %s", stdout, stderr)
	lines := stderrLines(stderr)
	oneLine(t, lines, `^commit: reading changes 0 of 2 files \(0%\) · 0s$`)
	oneLine(t, lines, `^commit: read 2 files · .+ in 0s$`)
	oneLine(t, lines, `^commit: uploading 0 B · 0s$`)
	uploaded := regexp.MustCompile(`^commit: uploaded (.+) in 0s$`).FindStringSubmatch(oneLine(t, lines, `^commit: uploaded .+ in 0s$`))
	require.NotNil(t, uploaded)
	assert.Len(t, lines, 4, "stderr: %q", lines)
	// The result line ends with what left the process — the same figure.
	assert.Regexp(t, fmt.Sprintf(`^committed [0-9a-f]{8} \(2 changes\) — %s in \d+s$`, regexp.QuoteMeta(uploaded[1])),
		strings.TrimSuffix(stdout, "\n"))

	// A commit of removes sends nothing: no phase, no suffix.
	require.NoError(t, os.Remove(filepath.Join(ws, "notes.txt")))
	stdout, stderr, code = runCLI(t, "-C", ws, "commit", "-m", "remove")
	require.Zero(t, code, "commit failed: %s %s", stdout, stderr)
	assert.Regexp(t, `^committed [0-9a-f]{8} \(1 changes\)$`, strings.TrimSuffix(stdout, "\n"))
	assert.Empty(t, stderrLines(stderr), "stderr: %q", stderr)

	// Over the API lane, file commit reads what it was told to put.
	t.Setenv("BANYAN_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("BANYAN_HOME", t.TempDir())
	t.Setenv("BANYAN_SERVER", s.URL)
	note := filepath.Join(t.TempDir(), "api.txt")
	support.Write(t, note, strings.Repeat("over the API\n", 400))
	stdout, stderr, code = runCLI(t, "-R", "commits", "file", "commit", "-m", "over the API", "--put", "api.txt="+note)
	require.Zero(t, code, "file commit failed: %s %s", stdout, stderr)
	lines = stderrLines(stderr)
	oneLine(t, lines, `^file commit: reading files 0 of 1 file \(0%\) · 0s$`)
	oneLine(t, lines, `^file commit: read 1 file · .+ in 0s$`)
	oneLine(t, lines, `^file commit: uploading 0 B · 0s$`)
	uploaded = regexp.MustCompile(`^file commit: uploaded (.+) in 0s$`).FindStringSubmatch(oneLine(t, lines, `^file commit: uploaded .+ in 0s$`))
	require.NotNil(t, uploaded)
	assert.Len(t, lines, 4, "stderr: %q", lines)
	assert.Regexp(t, fmt.Sprintf(`^committed [0-9a-f]{8} on main \(1 change\(s\)\) — %s in \d+s$`, regexp.QuoteMeta(uploaded[1])),
		strings.TrimSuffix(stdout, "\n"))
}

func TestCLIProgressQuietByDefault(t *testing.T) {
	// The package default is never: the same clone leaves stderr empty and
	// the result line carries no suffix — what every other test asserts.
	support.NeedGit(t)
	s := support.NewServer(t)
	src := support.SeedRepo(t, s, "quiet")
	support.Git(t, src, "push", "-q", s.RepoURL("quiet"), "main")
	ws := filepath.Join(t.TempDir(), "ws")
	stdout, stderr, code := runCLI(t, "clone", s.RepoURL("quiet"), ws)
	require.Zero(t, code, "clone failed: %s %s", stdout, stderr)
	assert.Empty(t, stderr)
	assert.Regexp(t, `^cloned quiet \(branch main, \d+ files, head [0-9a-f]{8}\)$`, strings.TrimSuffix(stdout, "\n"))
}
