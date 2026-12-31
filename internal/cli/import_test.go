package cli

// The import command's two waits on the line (docs/client/cli.md §5c):
// planning, counted in commits, and each push, with git's own last word as
// its detail.

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gitIn runs git in dir and fails the test when it does.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir,
		"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...).CombinedOutput()
	require.NoError(t, err, "git %s: %s", strings.Join(args, " "), out)
	return string(out)
}

// Planning counts the commits it has covered and says how many segments
// that made, each time a segment is decided.
func TestPlanSegmentsMovesTheLine(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	noTicker(t)
	oldProg, oldRefresh := prog, detailRefresh
	detailRefresh = 0 // a decided segment is on the page at once
	t.Cleanup(func() { prog, detailRefresh = oldProg, oldRefresh })
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q", "-b", "main", ".")
	for i := 0; i < 4; i++ {
		blob := make([]byte, 20<<10) // incompressible: the budget is met by the blobs
		_, _ = rand.Read(blob)
		require.NoError(t, os.WriteFile(filepath.Join(repo, fmt.Sprintf("f%d.bin", i)), blob, 0o644))
		gitIn(t, repo, "add", ".")
		gitIn(t, repo, "commit", "-q", "-m", fmt.Sprintf("c%d", i))
	}
	commits := strings.Fields(gitIn(t, repo, "rev-list", "--reverse", "--topo-order", "HEAD"))
	require.Len(t, commits, 4)

	w := &line{}
	r, _ := newTestReporter(progressAlways, false, w)
	prog = r
	r.commandIs("banyan import")
	plan := r.startCount("planning segments", "planned", "commits", int64(len(commits)))
	segs, err := planSegments(repo, "", commits, 50<<10, plan)
	require.NoError(t, err)
	plan.done()
	require.Len(t, segs, 2, "two blobs a segment under the budget: %v", segs)
	assert.Equal(t, "import: planning segments 0 of 4 commits (0%) · 0s\n"+
		"import: planning segments 2 of 4 commits (50%) · 1 segment so far · 0s\n"+
		"import: planning segments 4 of 4 commits (100%) · 2 segments so far · 0s\n"+
		"import: planned 4 commits in 0s\n", w.text())
}

func TestLinePieces(t *testing.T) {
	const stream = "Enumerating objects:  10% (1/10)\rEnumerating objects: 100% (10/10), done.\r\n" +
		"Counting objects:   0% \r\n" +
		"remote: hello\n" +
		"\n" +
		"To http://srv/r/demo.git\n   abc1234..def5678  main -> main\n"
	want := []string{
		"Enumerating objects:  10% (1/10)",
		"Enumerating objects: 100% (10/10), done.",
		"Counting objects:   0%",
		"remote: hello",
		"To http://srv/r/demo.git",
		"abc1234..def5678  main -> main",
	}
	for name, r := range map[string]interface{ Read([]byte) (int, error) }{
		"whole":     strings.NewReader(stream),
		"byte wise": iotest.OneByteReader(strings.NewReader(stream)), // a piece cut across reads
	} {
		var sink bytes.Buffer
		var got []string
		err := linePieces(r, &sink, func(s string) { got = append(got, s) })
		require.NoError(t, err, name)
		assert.Equal(t, stream, sink.String(), name+": everything is kept for the dump")
		assert.Equal(t, want, got, name)
	}
}

func TestProgressStepClosesWithItsPast(t *testing.T) {
	noTicker(t)
	w := &line{}
	r, clk := newTestReporter(progressAlways, false, w)
	r.commandIs("banyan import")
	r.began = clk.at() // the invocation began when this clock did

	push := r.startStep("pushing segment 1 of 2", "pushed segment 1 of 2")
	assert.Equal(t, "import: pushing segment 1 of 2 · 0s\n", w.text(), "a step has no limit to name")
	clk.after(3 * time.Second)
	push.say("Writing objects:  45% (900/2000)")
	assert.Equal(t, "import: pushing segment 1 of 2 · 0s\n"+
		"import: pushing segment 1 of 2 · Writing objects:  45% (900/2000) · 3s\n", w.text(),
		"git's last word is the detail")
	clk.after(2 * time.Minute)
	push.done()
	assert.Equal(t, "import: pushed segment 1 of 2 in 2:03\n", lastLines(w, 1))
	assert.Equal(t, " — 2:03", r.took(), "the command's own time, no bytes: git carried them")
	r.setMode(progressNever)
	assert.Empty(t, r.took())
}
