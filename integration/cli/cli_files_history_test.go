// cli_files_history_test.go — T137 (docs/operations/testing.md): files and
// history over the REST contract with no working tree (docs/client/cli.md
// §5b). Every write is a commit whose base is the advertised head; the
// results are read back by a REAL git client — a clone for contents,
// modes and authors, git's own log for the order.
package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
)

func TestCLIFilesAndHistory(t *testing.T) {
	support.NeedGit(t)
	s := support.NewServer(t)
	t.Setenv("BANYAN_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("BANYAN_HOME", t.TempDir())
	t.Setenv("BANYAN_SERVER", s.URL)
	t.Setenv("BANYAN_TOKEN", "")
	t.Setenv("BANYAN_USER", "")

	// on runs the CLI against the demo repository, with no workspace around.
	on := func(args ...string) (string, string, int) {
		return runCLI(t, append([]string{"-R", "demo"}, args...)...)
	}
	// local writes a file to upload and answers its path.
	local := func(name, content string) string {
		p := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
		return p
	}
	// cloned fetches a fresh clone and answers git log "short subject" lines.
	cloned := func() (string, []string) {
		g := support.CloneRepo(t, s, s.RepoURL("demo"))
		return g, strings.Split(strings.TrimSpace(support.Git(t, g, "log", "--format=%h %s")), "\n")
	}
	heads := func() []string { // "short subject", newest first, through the CLI
		out, errb, code := on("log", "-n", "1000", "--json", "--jq", `.entries[] | .oid[0:8] + " " + .subject`)
		require.Zero(t, code, errb)
		return strings.Split(strings.TrimRight(out, "\n"), "\n")
	}

	// --- an empty repository takes its first commit over the lane ---
	_, errb, code := runCLI(t, "repo", "create", "demo")
	require.Zero(t, code, errb)
	out, _, code := on("file", "ls")
	require.Zero(t, code, "ls of an empty repository")
	assert.Empty(t, out)
	out, errb, code = on("file", "commit", "-m", "first", "--put", "README.md="+local("r.txt", "readme\n"))
	require.Zero(t, code, errb)
	assert.Regexp(t, `^committed [0-9a-f]{8} on main \(1 change\(s\)\)\n$`, out)
	g, logLines := cloned()
	require.Len(t, logLines, 1)
	assert.Equal(t, "readme\n", support.ReadFile(t, filepath.Join(g, "README.md")))

	// --- put, with a directory that does not exist yet ---
	aFile := local("a.txt", "a one\n")
	_, errb, code = on("file", "put", "lib/a.txt="+aFile, "-m", "add a")
	require.Zero(t, code, errb)
	g, logLines = cloned()
	assert.Equal(t, []string{"add a", "first"}, subjectsOf(logLines))
	assert.Equal(t, "a one\n", support.ReadFile(t, filepath.Join(g, "lib", "a.txt")))

	// --- ls and cat ---
	out, errb, code = on("file", "ls")
	require.Zero(t, code, errb)
	assert.Regexp(t, `(?m)^100644 blob [0-9a-f]{40} +7 README\.md$`, out)
	assert.Regexp(t, `(?m)^40000 tree [0-9a-f]{40} +- lib$`, out, "a directory's mode as git stores it in the tree")
	out, _, code = on("file", "ls", "lib")
	require.Zero(t, code)
	assert.Regexp(t, `^100644 blob [0-9a-f]{40} +6 a\.txt\n$`, out)
	out, errb, code = on("file", "cat", "lib/a.txt")
	require.Zero(t, code, errb)
	assert.Equal(t, "a one\n", out, "the bytes as they are, nothing added")
	_, errb, code = on("file", "cat", "nope.txt")
	assert.Equal(t, 2, code, errb)
	out, errb, code = on("file", "ls", "--json", "--jq", "[.entries[].name] | sort | join(\",\")")
	require.Zero(t, code, errb)
	assert.Equal(t, "README.md,lib\n", out, "a string result prints raw")

	// --- one commit, several changes: add, remove, move ---
	out, errb, code = on("file", "commit", "-m", "bundle",
		"--put", "top.txt="+local("t.txt", "top\n"),
		"--rm", "README.md",
		"--mv", "lib/a.txt=lib/b.txt")
	require.Zero(t, code, errb)
	assert.Regexp(t, `on main \(3 change\(s\)\)`, out)
	g, logLines = cloned()
	assert.Equal(t, []string{"bundle", "add a", "first"}, subjectsOf(logLines))
	assert.Equal(t, "top\n", support.ReadFile(t, filepath.Join(g, "top.txt")))
	assert.Equal(t, "a one\n", support.ReadFile(t, filepath.Join(g, "lib", "b.txt")))
	assert.NoFileExists(t, filepath.Join(g, "README.md"))
	assert.NoFileExists(t, filepath.Join(g, "lib", "a.txt"))

	// --- the single-change verbs ---
	_, errb, code = on("file", "mv", "lib/b.txt=renamed.txt", "-m", "move")
	require.Zero(t, code, errb)
	_, errb, code = on("file", "rm", "top.txt", "-m", "remove")
	require.Zero(t, code, errb)
	g, logLines = cloned()
	assert.Equal(t, []string{"remove", "move", "bundle", "add a", "first"}, subjectsOf(logLines))
	assert.Equal(t, "a one\n", support.ReadFile(t, filepath.Join(g, "renamed.txt")))
	support.FsckClean(t, g)

	// What cannot move: a directory. A move is the blob copied to the new
	// path and the old one deleted, and a directory is a tree, not a blob.
	// (Moving lib/b.txt out left no lib behind — an empty directory is not
	// one in git — so one is put back first.)
	_, errb, code = on("file", "put", "lib/keep.txt="+aFile, "-m", "keep")
	require.Zero(t, code, errb)
	_, errb, code = on("file", "mv", "lib=lib2", "-m", "dir")
	assert.Equal(t, 2, code, errb)
	assert.Contains(t, errb, "is a directory")

	// Removing what is not there is refused — as `git rm` refuses. The
	// commit used to land, empty, with the message.
	_, before := cloned()
	_, errb, code = on("file", "commit", "-m", "nothing happened", "--rm", "missing.txt")
	assert.Equal(t, 2, code, errb)
	assert.Contains(t, errb, "error: INVALID_ARG: change missing.txt: no such path")
	_, after := cloned()
	assert.Equal(t, before, after, "nothing landed")

	// The usage errors go no further than the client.
	_, errb, code = on("file", "put", "x.txt="+aFile)
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "-m <message> is required")
	_, errb, code = on("file", "commit", "-m", "empty")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "nothing to commit")
	_, errb, code = on("file", "put", "x.txt")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "want <path>=<local file>")
	_, _, code = on("file", "mv", "a=b=c")
	assert.Equal(t, 2, code)

	// A path is cleaned into the repository: ".." at the root is the root.
	_, errb, code = on("file", "put", "../x.txt="+aFile, "-m", "cleaned")
	require.Zero(t, code, errb)
	out, errb, code = on("file", "ls", "--json", "--jq", "[.entries[].name] | index(\"x.txt\") != null")
	require.Zero(t, code, errb)
	assert.Equal(t, "true\n", out)

	// --- the author, and an executable ---
	script := local("run.sh", "#!/bin/sh\necho hi\n")
	_, errb, code = on("file", "put", "run.sh="+script, "-m", "script", "--mode", "100755", "--name", "Lane Author", "--email", "lane@example.org")
	require.Zero(t, code, errb)
	g, _ = cloned()
	assert.Equal(t, "100755", strings.Fields(support.Git(t, g, "ls-tree", "HEAD", "run.sh"))[0])
	assert.Equal(t, "Lane Author <lane@example.org>", strings.TrimSpace(support.Git(t, g, "log", "-1", "--format=%an <%ae>")))

	// --- a -b branch that does not exist is created at the default head ---
	out, errb, code = on("file", "put", "feat.txt="+local("f.txt", "feat\n"), "-m", "on feat", "-b", "feat")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "on feat (1 change(s))")
	assert.Contains(t, errb, "note: created branch feat at ")
	_, logLines = cloned() // the default branch did not move
	assert.Contains(t, subjectsOf(logLines), "script")
	assert.NotContains(t, subjectsOf(logLines), "on feat")
	out, errb, code = on("branch", "ls", "--jq", ".[].name")
	require.Zero(t, code, errb)
	assert.Equal(t, "refs/heads/feat\nrefs/heads/main\n", out)
	out, errb, code = on("file", "ls", "--rev", "feat", "--json", "--jq", ".entries[].name")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "feat.txt")

	// --- the base is a compare-and-swap: a stale head is a 409 ---
	// The lane reads the head and commits at once, so the race is shown on
	// the operation it rides: the head a reader saw, a real push moving it
	// behind the reader's back, then a commit against the stale base.
	tip := heads()[0]
	pusher, _ := cloned()
	support.Write(t, filepath.Join(pusher, "seed.txt"), "seed\n")
	support.Git(t, pusher, "add", "-A")
	support.Git(t, pusher, "commit", "-qm", "pushed behind")
	support.Git(t, pusher, "push", "-q", s.RepoURL("demo"), "main")
	_, errb, code = on("api", "-X", "POST", "commit", "-f", "repo=demo", "-f", "base="+tip, "-f", "message=stale",
		"-F", `changes=[{"path":"stale.txt","blob":"`+strings.Repeat("0", 40)+`"}]`)
	assert.Equal(t, 1, code, errb)
	assert.Contains(t, errb, "CONFLICT_BASE_MOVED")
	require.GreaterOrEqual(t, len(heads()), 2, "the log still reads")
	assert.Equal(t, tip, heads()[1], "the stale commit landed nowhere")
	out, errb, code = on("log", "--json", "--jq", "[.entries[].subject] | index(\"stale\")")
	require.Zero(t, code, errb)
	assert.Equal(t, "null\n", out)

	// --- a subtree view: paths root at the directory ---
	_, errb, code = runCLI(t, "-R", "demo", "--subtree", "/lib", "file", "commit", "-m", "in lib",
		"--put", "c.txt="+local("c.txt", "see\n"))
	require.Zero(t, code, errb)
	out, errb, code = runCLI(t, "-R", "demo", "--subtree", "/lib", "file", "cat", "c.txt")
	require.Zero(t, code, errb)
	assert.Equal(t, "see\n", out)
	out, errb, code = runCLI(t, "-R", "demo", "--subtree", "/lib", "file", "ls", "--json", "--jq", ".entries[].name")
	require.Zero(t, code, errb)
	assert.Equal(t, "c.txt\nkeep.txt\n", out, "the listing is rooted at the directory: keep.txt went into lib earlier")
	g, _ = cloned()
	assert.Equal(t, "see\n", support.ReadFile(t, filepath.Join(g, "lib", "c.txt")))

	// --- history: log, show, diff, blame, cat ---
	out, errb, code = on("log")
	require.Zero(t, code, errb)
	_, logLines = cloned()
	cliLines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	assert.Equal(t, subjectsOf(logLines), subjectsOf(cliLines), "the CLI's log is git's log, newest first")
	out, errb, code = on("log", "-n", "2", "--json", "--jq", ".count")
	require.Zero(t, code, errb)
	assert.Equal(t, "2\n", out)

	// A file's history is the commits that changed it — under a name it
	// left, under a name it took, and after it was deleted.
	out, errb, code = on("log", "renamed.txt", "--json", "--jq", ".entries[].subject")
	require.Zero(t, code, errb)
	assert.Equal(t, "move\n", out)
	out, errb, code = on("log", "lib/b.txt", "--json", "--jq", "[.entries[].subject] | join(\",\")")
	require.Zero(t, code, errb)
	assert.Equal(t, "move,bundle\n", out)
	out, errb, code = on("log", "README.md", "--json", "--jq", "[.entries[].subject] | join(\",\")")
	require.Zero(t, code, errb)
	assert.Equal(t, "bundle,first\n", out)

	// show: the default branch's tip, with the patch against its parent.
	tip = oidOf(heads()[0])
	out, errb, code = on("show")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "commit "+fullOf(t, on, tip)+"\n")
	assert.Contains(t, out, "Author: ")
	assert.Contains(t, out, "    in lib\n")
	assert.Contains(t, out, "+++ b/lib/c.txt")
	assert.Contains(t, out, "+see\n")
	out, errb, code = on("show", tip, "--json", "--jq", "{message, parents: (.parents | length)}")
	require.Zero(t, code, errb)
	assert.JSONEq(t, `{"message":"in lib\n","parents":1}`, out)
	root := fullOf(t, on, oidOf(heads()[len(heads())-1]))
	out, _, code = on("show", root)
	require.Zero(t, code)
	assert.Contains(t, out, "(a root commit: nothing to diff against)")
	_, errb, code = on("show", "no-such-rev")
	assert.Equal(t, 2, code, errb)

	// A tag is a revision everywhere. show prints an annotated tag above
	// the commit it names, and log, file ls and file cat read as of a tag:
	// README.md is gone from the tip, and back at the first release.
	_, errb, code = on("tag", "create", "v1", "--at", root)
	require.Zero(t, code, errb)
	_, errb, code = on("tag", "create", "v2", "-m", "the second release", "--at", fullOf(t, on, tip))
	require.Zero(t, code, errb)
	out, errb, code = on("show", "v2")
	require.Zero(t, code, errb)
	assert.Regexp(t, `(?s)^tag v2\nTagger: .+ <[^>]+>\nDate:   \w{3} \w{3} +\d+ \d{2}:\d{2}:\d{2} \d{4} [+-]\d{4}\n\n    the second release\n\ncommit `+fullOf(t, on, tip)+`\nAuthor: `, out)
	out, errb, code = on("show", "v2", "--json", "--jq", `[.tag.name, .tag.message, .tag.tagger != "", .oid]`)
	require.Zero(t, code, errb)
	assert.Equal(t, `["v2","the second release\n",true,"`+fullOf(t, on, tip)+`"]`+"\n", out)
	out, errb, code = on("show", "v1")
	require.Zero(t, code, errb)
	assert.True(t, strings.HasPrefix(out, "commit "+root+"\n"), "a lightweight tag prints no tag block:\n%s", out)
	out, errb, code = on("show", "v1", "--json", "--jq", "has(\"tag\")")
	require.Zero(t, code, errb)
	assert.Equal(t, "false\n", out)
	out, errb, code = on("log", "--rev", "v1", "--json", "--jq", "[.entries[].subject] | join(\",\")")
	require.Zero(t, code, errb)
	assert.Equal(t, "first\n", out, "the log as of the tag, not of the branch")
	out, errb, code = on("file", "ls", "--rev", "v1", "--json", "--jq", "[.entries[].name] | join(\",\")")
	require.Zero(t, code, errb)
	assert.Equal(t, "README.md\n", out)
	out, errb, code = on("file", "cat", "README.md", "--rev", "v1")
	require.Zero(t, code, errb)
	assert.Equal(t, "readme\n", out)
	out, errb, code = on("cat", "v1:README.md")
	require.Zero(t, code, errb)
	assert.Equal(t, "readme\n", out)
	_, errb, code = on("file", "cat", "README.md")
	assert.Equal(t, 2, code, "and gone from the tip, as it was: %s", errb)

	// diff: two revisions by either spelling, or one against its parent.
	parent := fullOf(t, on, oidOf(heads()[1]))
	out, errb, code = on("diff", parent+".."+tip)
	require.Zero(t, code, errb)
	assert.Contains(t, out, "+see\n")
	out, errb, code = on("diff", parent, tip)
	require.Zero(t, code, errb)
	assert.Contains(t, out, "+see\n")
	out, errb, code = on("diff", tip)
	require.Zero(t, code, errb)
	assert.Contains(t, out, "+see\n", "one revision diffs against its first parent")
	out, errb, code = on("diff", tip, "--path", "lib/")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "+see\n", "a directory is named by its trailing slash")
	out, errb, code = on("diff", tip, "--path", "/lib/c.txt")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "+see\n", "a file exactly; a leading slash is the user's")
	out, errb, code = on("diff", tip, "--path", "renamed.txt")
	require.Zero(t, code, errb)
	assert.Empty(t, out, "a path outside the change")
	out, errb, code = on("diff", root)
	require.Zero(t, code, errb)
	assert.Contains(t, out, "root commit: nothing to diff against")
	_, _, code = on("diff")
	assert.Equal(t, 2, code, "the revisions are required")

	// blame: one line, attributed; and the server's bytes on request.
	out, errb, code = on("blame", "renamed.txt")
	require.Zero(t, code, errb)
	assert.Regexp(t, `^[0-9a-f]{8} \(.+ +\d{4}-\d{2}-\d{2} +1\) a one\n$`, out)
	out, errb, code = on("blame", "renamed.txt", "--json", "--jq", ".[0] | [.line, .content] | @tsv")
	require.Zero(t, code, errb)
	assert.Equal(t, "1\ta one\n", out)
	out, errb, code = on("blame", "renamed.txt", "--raw")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "author-time ")

	// cat with -R reads the server; without a repository it is a usage error.
	out, errb, code = on("cat", "run.sh")
	require.Zero(t, code, errb)
	assert.Equal(t, "#!/bin/sh\necho hi\n", out)
	_, _, code = on("cat", root+":run.sh")
	assert.Equal(t, 2, code, "run.sh did not exist at the root commit")
	_, errb, code = runCLI(t, "cat", "README.md")
	assert.Equal(t, 2, code, "no workspace and no -R")
	assert.Contains(t, errb, "no repository")
}

func TestCatSubtreeFlagInWorkspace(t *testing.T) {
	s := support.NewServer(t)
	t.Setenv("BANYAN_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("BANYAN_HOME", t.TempDir())
	t.Setenv("BANYAN_SERVER", s.URL)
	t.Setenv("BANYAN_TOKEN", "")
	t.Setenv("BANYAN_USER", "")

	_, errb, code := runCLI(t, "repo", "create", "demo")
	require.Zero(t, code, errb)

	fx := filepath.Join(t.TempDir(), "x.txt")
	fy := filepath.Join(t.TempDir(), "y.txt")
	require.NoError(t, os.WriteFile(fx, []byte("from x\n"), 0o644))
	require.NoError(t, os.WriteFile(fy, []byte("from y\n"), 0o644))

	_, errb, code = runCLI(t, "-R", "demo", "file", "commit", "-m", "seed",
		"--put", "x/f.txt="+fx,
		"--put", "y/f.txt="+fy)
	require.Zero(t, code, errb)

	ws := filepath.Join(t.TempDir(), "ws")
	_, errb, code = runCLI(t, "clone", s.TreeURL("demo", "y"), ws)
	require.Zero(t, code, errb)

	out, errb, code := runCLI(t, "-C", ws, "cat", "f.txt")
	require.Zero(t, code, errb)
	assert.Equal(t, "from y\n", out, "default cat reads the workspace subtree")

	out, errb, code = runCLI(t, "-C", ws, "--subtree", "/x", "cat", "f.txt")
	require.Zero(t, code, errb)
	assert.Equal(t, "from x\n", out, "--subtree flag must override the workspace subtree")
}

// oidOf is the short oid of a "short subject" line from the CLI's log.
func oidOf(line string) string { return strings.SplitN(line, " ", 2)[0] }

// subjectsOf drops the short oid from git log's "short subject" lines.
func subjectsOf(lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		_, out[i], _ = strings.Cut(l, " ")
	}
	return out
}

// fullOf resolves a short oid to the full one through the CLI's log.
func fullOf(t *testing.T, on func(...string) (string, string, int), short string) string {
	t.Helper()
	out, errb, code := on("log", "-n", "1000", "--json", "--jq", `.entries[] | select(.oid | startswith("`+short+`")) | .oid`)
	require.Zero(t, code, errb)
	return strings.TrimSpace(out)
}
