package streaming

// T59 (docs/operations/testing.md): banyan import — bulk migration of an existing git
// repository, segment by segment (docs/storage/storage.md §5 分批导入). A six-commit repo of
// incompressible 40 KiB blobs under a 60 KiB segment budget must arrive as
// ≥2 segments (each push its own pack — the fragments are first-class, no
// repack), the imported history must be byte-faithful to the source, and a
// rerun must resume to a no-op. This closes the "way in" half of the
// large-repository story: one command, bounded server memory at any scale.

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/cli"
)

// importPlanLine is the import's own line on stderr, as against the detail
// a slow push adds to it (docs/client/cli.md §5c). A step may take a
// second on a loaded machine — and then a detail line joins in between,
// which does not match here — so the durations are any number of seconds;
// importSeconds stands that number out before the lines are compared.
var (
	importPlanLine = regexp.MustCompile(`^import: (planning segments 0 of 6 commits \(0%\) · \d+s|planned 6 commits in \d+s|pushing segment \d+ of \d+ · \d+s|pushed segment \d+ of \d+ in \d+s)$`)
	importSeconds  = regexp.MustCompile(`\d+s$`)
)

func TestImportSegmented(t *testing.T) {
	support.NeedGit(t)
	srv := support.NewServer(t)
	t.Setenv("BANYAN_PROGRESS", "always") // the line on: planning and every push are on stderr

	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	for i := 0; i < 6; i++ {
		blob := make([]byte, 40<<10)
		_, _ = rand.Read(blob)
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%d.bin", i)), blob, 0o644))
		support.Git(t, src, "add", ".")
		support.Git(t, src, "commit", "-q", "-m", fmt.Sprintf("c%d", i))
	}

	var out, errb bytes.Buffer
	code := cli.Run([]string{"import", src, srv.RepoURL("t59"), "--branch", "main", "--segment-bytes", "60KiB"}, &out, &errb)
	require.Equal(t, 0, code, "import exit code\nstdout:\n%s\nstderr:\n%s", out.String(), errb.String())
	require.Contains(t, out.String(), "6 commits", "plan line: %s", out.String())
	require.Contains(t, out.String(), "segment 2/", "the budget must force multiple segments: %s", out.String())
	// Planning opens with no commit covered and closes with all six; each
	// push opens and closes in step with the stdout plan; the result line
	// ends with the command's own time. (A push slow enough to show git's
	// word adds lines in between; the plan's own lines are these.)
	pushes := strings.Count(out.String(), ": pushing…\n")
	want := []string{
		"import: planning segments 0 of 6 commits (0%) · Ns",
		"import: planned 6 commits in Ns",
	}
	for i := 1; i <= pushes; i++ {
		want = append(want,
			fmt.Sprintf("import: pushing segment %d of %d · Ns", i, pushes),
			fmt.Sprintf("import: pushed segment %d of %d in Ns", i, pushes))
	}
	var plan []string
	for _, l := range strings.Split(errb.String(), "\n") {
		if importPlanLine.MatchString(l) {
			plan = append(plan, importSeconds.ReplaceAllString(l, "Ns"))
		}
	}
	require.Equal(t, want, plan, "stderr:\n%s", errb.String())
	require.Regexp(t, `imported: \S+ → [0-9a-f]+ \(\d+ segments\) — \S+`, out.String())

	// The imported history is byte-faithful and complete.
	dst := t.TempDir()
	support.Git(t, dst, "clone", "-q", srv.RepoURL("t59"), "r")
	c := filepath.Join(dst, "r")
	require.Equal(t, "6", strings.TrimSpace(support.Git(t, c, "rev-list", "--count", "HEAD")))
	support.Git(t, c, "fsck", "--no-dangling")
	for i := 0; i < 6; i++ {
		want, err := os.ReadFile(filepath.Join(src, fmt.Sprintf("f%d.bin", i)))
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(c, fmt.Sprintf("f%d.bin", i)))
		require.NoError(t, err)
		require.Equal(t, want, got, "f%d.bin byte-identical", i)
	}

	// Segments are real server-side fragments: each push its own pack.
	resp, err := http.Get(srv.URL + "/api/v1/repos/t59/size")
	require.NoError(t, err)
	defer resp.Body.Close()
	var size struct {
		Packs int `json:"packs"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&size))
	require.GreaterOrEqual(t, size.Packs, 2, "segmented import must leave multi-pack state, got %d", size.Packs)
	t.Logf("imported 6 commits as %d packs", size.Packs)

	// A rerun resumes to a no-op.
	out.Reset()
	errb.Reset()
	code = cli.Run([]string{"import", src, srv.RepoURL("t59"), "--branch", "main", "--segment-bytes", "60KiB"}, &out, &errb)
	require.Equal(t, 0, code, "rerun exit code\n%s", errb.String())
	require.Contains(t, out.String(), "up to date", "rerun: %s", out.String())

	// Dry-run reports the plan and pushes nothing.
	more := t.TempDir()
	support.Git(t, more, "init", "-q", "-b", "main", ".")
	blob := make([]byte, 40<<10)
	_, _ = rand.Read(blob)
	require.NoError(t, os.WriteFile(filepath.Join(more, "extra.bin"), blob, 0o644))
	support.Git(t, more, "add", ".")
	support.Git(t, more, "commit", "-q", "-m", "extra")
	out.Reset()
	errb.Reset()
	code = cli.Run([]string{"import", more, srv.RepoURL("t59x"), "--segment-bytes", "1MiB", "--dry-run"}, &out, &errb)
	require.Equal(t, 0, code, "dry-run exit\n%s", errb.String())
	require.Contains(t, out.String(), "1 commits, 1 segments", "dry-run plan: %s", out.String())
	dry, err := http.Get(srv.URL + "/api/v1/repos/t59x/size")
	require.NoError(t, err)
	defer dry.Body.Close()
	require.Equal(t, http.StatusNotFound, dry.StatusCode, "dry-run must not create the repo")
}
