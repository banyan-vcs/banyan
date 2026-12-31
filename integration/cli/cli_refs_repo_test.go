// cli_refs_repo_test.go — T136 (docs/operations/testing.md): the branch,
// tag, repository and group families over the REST contract, with no
// workspace anywhere (docs/client/cli.md §5b). Ref writes are read back by
// a REAL git client: ls-remote for the advertisement, a clone for the
// annotated tag's object.
package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
)

func TestCLIRefsReposGroups(t *testing.T) {
	support.NeedGit(t)
	s := support.NewServer(t)
	t.Setenv("BANYAN_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("BANYAN_HOME", t.TempDir())
	t.Setenv("BANYAN_SERVER", s.URL)
	t.Setenv("BANYAN_TOKEN", "")
	t.Setenv("BANYAN_USER", "")

	// A seed with two commits on main; the push auto-creates the repo.
	src := support.SeedRepo(t, s, "demo")
	support.Write(t, filepath.Join(src, "second.txt"), "second\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "second")
	support.Git(t, src, "push", "-q", s.RepoURL("demo"), "main")
	head := support.HeadOf(t, src)
	lsRemote := func() map[string]string {
		t.Helper()
		out := support.Git(t, src, "ls-remote", s.RepoURL("demo"))
		refs := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 {
				refs[fields[1]] = fields[0]
			}
		}
		return refs
	}

	// onDemo runs the CLI against the demo repository with no workspace around.
	onDemo := func(args ...string) (string, string, int) {
		return runCLI(t, append([]string{"-R", "demo"}, args...)...)
	}

	// --- branches ---
	// Bare and ls list the same lines, without a workspace.
	out, errb, code := runCLI(t, "-R", "demo", "branch")
	require.Zero(t, code, errb)
	lsOut, errb, code := onDemo("branch", "ls")
	require.Zero(t, code, errb)
	assert.Equal(t, out, lsOut)
	assert.Equal(t, head[:8]+" main\n", out)

	// From a named branch, from the default branch, from an object id.
	out, errb, code = onDemo("branch", "create", "feat", "--from", "main")
	require.Zero(t, code, errb)
	assert.Equal(t, "created refs/heads/feat at "+head[:8]+" (from main)\n", out)
	assert.Equal(t, head, lsRemote()["refs/heads/feat"], "git's advertisement shows the new branch at main's head")
	out, errb, code = onDemo("branch", "create", "other")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "created refs/heads/other at "+head[:8]+" (from HEAD)")
	_, errb, code = onDemo("branch", "create", "by-oid", "--from", head)
	require.Zero(t, code, errb)
	assert.Equal(t, head, lsRemote()["refs/heads/by-oid"])
	// An abbreviated object id names the one commit it spells.
	out, errb, code = onDemo("tag", "create", "v-short", "--at", head[:8])
	require.Zero(t, code, errb)
	assert.Equal(t, "created refs/tags/v-short at "+head[:8]+" (from "+head[:8]+")\n", out)
	assert.Equal(t, head, lsRemote()["refs/tags/v-short"])
	_, errb, code = onDemo("tag", "delete", "v-short")
	require.Zero(t, code, errb)

	// The CAS: an existing name is a conflict (exit 1), not a move.
	_, errb, code = onDemo("branch", "create", "feat", "--from", "main")
	assert.Equal(t, 1, code, "stderr:%s", errb)
	assert.Contains(t, errb, "error: CONFLICT_REF_CAS:")
	assert.Equal(t, head, lsRemote()["refs/heads/feat"], "the existing branch did not move")

	// Usage errors go no further than the client: a blank name, an unknown
	// revision, the same name twice.
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"branch", "create", "a b"}, "not a name"},
		{[]string{"branch", "create", "x", "--from", "nope"}, "unknown revision"},
		{[]string{"branch", "rename", "a\tb", "c"}, "not a name"},
		{[]string{"branch", "rename", "feat", "feat"}, "the same"},
		{[]string{"branch", "delete", "never-existed"}, "does not exist"},
	} {
		_, errb, code = onDemo(tc.args...)
		assert.Equal(t, 2, code, "%v: stderr:%s", tc.args, errb)
		assert.Contains(t, errb, tc.want)
	}

	// A name with slashes is a branch like any other (T275): created at
	// main's head, advertised under its full name, renamed and deleted.
	_, errb, code = onDemo("branch", "create", "feature/x", "--from", "main")
	require.Zero(t, code, errb)
	assert.Equal(t, head, lsRemote()["refs/heads/feature/x"], "git's advertisement shows it")
	out, errb, code = onDemo("branch", "rename", "feature/x", "feature/y")
	require.Zero(t, code, errb)
	assert.Equal(t, "renamed refs/heads/feature/x -> refs/heads/feature/y ("+head[:8]+")\n", out)
	_, errb, code = onDemo("branch", "delete", "feature/y")
	require.Zero(t, code, errb)
	_, errb, code = onDemo("tag", "create", "release/v2", "--at", "main")
	require.Zero(t, code, errb)
	assert.Equal(t, head, lsRemote()["refs/tags/release/v2"])
	_, errb, code = onDemo("tag", "delete", "release/v2")
	require.Zero(t, code, errb)
	// What git would not let through is refused by the server.
	_, errb, code = onDemo("branch", "create", "a//b", "--from", "main")
	assert.Equal(t, 2, code, errb)
	assert.Contains(t, errb, "INVALID_ARG")

	// Rename is two writes; a target that exists is the server's 409.
	out, errb, code = onDemo("branch", "rename", "feat", "feat2")
	require.Zero(t, code, errb)
	assert.Equal(t, "renamed refs/heads/feat -> refs/heads/feat2 ("+head[:8]+")\n", out)
	_, ok1 := lsRemote()["refs/heads/feat"]
	assert.False(t, ok1, "the old name is gone")
	assert.Equal(t, head, lsRemote()["refs/heads/feat2"])
	_, errb, code = onDemo("branch", "rename", "other", "feat2")
	assert.Equal(t, 1, code, errb)
	assert.Contains(t, lsRemote(), "refs/heads/other", "the failed rename left the source alone")

	// Delete by the advertised head; a stale head is the server's 409.
	stale := lsRemote()["refs/heads/other"]
	support.Git(t, src, "checkout", "-q", "-b", "other")
	support.Write(t, filepath.Join(src, "third.txt"), "third\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "third")
	support.Git(t, src, "push", "-q", s.RepoURL("demo"), "other")
	moved := lsRemote()["refs/heads/other"]
	require.NotEqual(t, stale, moved)
	_, errb, code = onDemo("api", "-X", "POST", "refs", "-f", "repo=demo", "-f", "name=refs/heads/other", "-f", "old="+stale, "-f", "new=")
	assert.Equal(t, 1, code, errb)
	assert.Equal(t, moved, lsRemote()["refs/heads/other"], "a stale head deleted nothing")
	out, errb, code = onDemo("branch", "delete", "other")
	require.Zero(t, code, errb)
	assert.Equal(t, "deleted refs/heads/other (was "+moved[:8]+")\n", out)
	_, ok2 := lsRemote()["refs/heads/other"]
	assert.False(t, ok2)
	// The default branch needs --force. The server says so — with an auth
	// service or without; the CLI only hands the flag on. (On the first run
	// of this test the CLI's own check was all that stood there.)
	_, errb, code = onDemo("branch", "delete", "main")
	assert.Equal(t, 2, code, errb)
	assert.Contains(t, errb, "is the default branch")
	assert.Contains(t, lsRemote(), "refs/heads/main")
	_, errb, code = onDemo("api", "-X", "POST", "refs", "-f", "repo=demo", "-f", "name=refs/heads/main", "-f", "old="+head, "-f", "new=")
	assert.Equal(t, 2, code, "a request without force: %s", errb)
	assert.Contains(t, errb, "error: FORCE_REQUIRED: refs/heads/main is the default branch of demo")
	assert.Contains(t, lsRemote(), "refs/heads/main")
	// A rename of it is refused before the new branch is created.
	_, errb, code = onDemo("branch", "rename", "main", "main2")
	assert.Equal(t, 2, code, errb)
	assert.Contains(t, errb, "cannot be renamed")
	assert.NotContains(t, lsRemote(), "refs/heads/main2")

	// The JSON view is the family's refs as an array.
	out, errb, code = onDemo("branch", "ls", "--json")
	require.Zero(t, code, errb)
	var branches []map[string]string
	require.NoError(t, json.Unmarshal([]byte(out), &branches))
	names := []string{}
	for _, b := range branches {
		names = append(names, b["name"])
	}
	assert.Equal(t, []string{"refs/heads/by-oid", "refs/heads/feat2", "refs/heads/main"}, names)

	// --- tags ---
	_, errb, code = onDemo("tag", "create", "v1.0")
	require.Zero(t, code, errb)
	assert.Equal(t, head, lsRemote()["refs/tags/v1.0"], "a lightweight tag names the commit")
	out, errb, code = onDemo("tag", "create", "v1.1", "-m", "release one point one")
	require.Zero(t, code, errb)
	refs := lsRemote()
	tagOID := refs["refs/tags/v1.1"]
	require.NotEqual(t, head, tagOID, "an annotated tag is an object of its own")
	assert.Equal(t, head, refs["refs/tags/v1.1^{}"], "...that names the commit, as git's advertisement peels it")
	assert.Equal(t, "created refs/tags/v1.1 at "+tagOID[:8]+" (annotated, from HEAD)\n", out)
	out, _, code = runCLI(t, "-R", "demo", "tag") // bare tag lists, like bare branch
	require.Zero(t, code)
	assert.Equal(t, head[:8]+" v1.0\n"+tagOID[:8]+" v1.1\n", out)
	_, errb, code = onDemo("tag", "create", "v1.0")
	assert.Equal(t, 1, code, errb)

	// A real clone reads the annotated tag as git wrote it.
	g := support.CloneRepo(t, s, s.RepoURL("demo"))
	assert.Contains(t, support.Git(t, g, "cat-file", "tag", "v1.1"), "release one point one")
	assert.Equal(t, "v1.1", strings.TrimSpace(support.Git(t, g, "describe", "--tags")))
	out, errb, code = onDemo("tag", "delete", "v1.0")
	require.Zero(t, code, errb)
	assert.Equal(t, "deleted refs/tags/v1.0 (was "+head[:8]+")\n", out)
	_, ok3 := lsRemote()["refs/tags/v1.0"]
	assert.False(t, ok3)
	out, errb, code = onDemo("tag", "ls", "--jq", ".[].name")
	require.Zero(t, code, errb)
	assert.Equal(t, "refs/tags/v1.1\n", out)

	// --- repositories ---
	out, errb, code = runCLI(t, "repo")
	require.Zero(t, code, errb)
	lsOut, errb, code = runCLI(t, "repo", "ls")
	require.Zero(t, code, errb)
	assert.Equal(t, lsOut, out, "a bare repo lists")
	assert.Equal(t, "demo\tmain (sha1)\n", out)

	_, errb, code = runCLI(t, "group", "create", "platform", "-d", "the platform team")
	require.Zero(t, code, errb)
	out, errb, code = runCLI(t, "repo", "create", "app", "-d", "the app", "--parent", "demo", "--group", "platform")
	require.Zero(t, code, errb)
	assert.Equal(t, "created app under demo\n", out)
	// A name that is taken is a conflict (exit 1), not a server fault.
	_, errb, code = runCLI(t, "repo", "create", "app")
	assert.Equal(t, 1, code, errb)
	assert.Contains(t, errb, "error: CONFLICT_REPO_NAME: repo already exists: app")
	out, _, code = runCLI(t, "repo", "ls")
	require.Zero(t, code)
	assert.Equal(t, "demo\tmain (sha1)\n  app\tmain (sha1)\n", out)

	out, errb, code = runCLI(t, "repo", "show", "app")
	require.Zero(t, code, errb)
	for _, line := range []string{"app\tsha1, default branch main", "parent\tdemo", "group\tplatform", "description\tthe app"} {
		assert.Contains(t, out, line)
	}
	out, errb, code = runCLI(t, "repo", "show", "app", "--json", "--jq", "{id, group, parent}")
	require.Zero(t, code, errb)
	assert.JSONEq(t, `{"id":"app","group":"platform","parent":"demo"}`, out)

	// Each flag given is one write; an empty value clears what it names.
	out, errb, code = runCLI(t, "repo", "edit", "app", "-d", "edited", "--group", "", "--parent", "")
	require.Zero(t, code, errb)
	assert.Equal(t, "app: description set\napp: group label removed\napp: moved back to the root\n", out)
	out, _, code = runCLI(t, "repo", "show", "app", "--json", "--jq", "{description, group, parent}")
	require.Zero(t, code)
	assert.JSONEq(t, `{"description":"edited","group":"","parent":""}`, out)
	_, errb, code = runCLI(t, "repo", "edit", "app")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "nothing to change")
	_, errb, code = runCLI(t, "repo", "show", "no-such-repo")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "not registered")

	out, errb, code = runCLI(t, "repo", "rename", "app", "app2")
	require.Zero(t, code, errb)
	assert.Equal(t, "renamed app -> app2\n", out)
	_, errb, code = runCLI(t, "repo", "rename", "app", "app3")
	assert.Equal(t, 2, code, "a rename of a missing repository fails: %s", errb)
	_, errb, code = runCLI(t, "repo", "rename", "demo", "app2")
	assert.Equal(t, 1, code, "a rename onto a taken name is a conflict: %s", errb)
	assert.Contains(t, errb, "CONFLICT_REPO_NAME")

	// Delete: what the registry gives, it takes back, the rows keyed by the
	// name included. A repository created under the same name starts clean,
	// and a name that is not there is the server's 404.
	_, errb, code = runCLI(t, "repo", "create", "temp", "--parent", "demo")
	require.Zero(t, code, errb)
	_, errb, code = runCLI(t, "repo", "member", "add", "temp", "alice")
	require.Zero(t, code, errb)
	out, errb, code = runCLI(t, "repo", "delete", "temp")
	require.Zero(t, code, errb)
	assert.Equal(t, "deleted repository temp\n", out)
	_, errb, code = runCLI(t, "repo", "show", "temp")
	assert.Equal(t, 2, code, errb)
	assert.Contains(t, errb, "not registered")
	_, errb, code = runCLI(t, "repo", "delete", "temp")
	assert.Equal(t, 2, code, errb)
	assert.Contains(t, errb, "error: NOT_FOUND: repo not found: temp")
	_, errb, code = runCLI(t, "repo", "create", "temp")
	require.Zero(t, code, errb)
	out, _, code = runCLI(t, "repo", "members", "temp")
	require.Zero(t, code)
	assert.Empty(t, out, "nothing survived the deletion")
	_, errb, code = runCLI(t, "repo", "delete", "temp")
	require.Zero(t, code, errb)

	// --- membership ---
	out, errb, code = runCLI(t, "repo", "members", "demo")
	require.Zero(t, code, errb)
	assert.Empty(t, out)
	out, errb, code = runCLI(t, "repo", "member", "add", "demo", "alice", "--rank", "viewer")
	require.Zero(t, code, errb)
	assert.Equal(t, "alice is viewer of demo\n", out)
	out, errb, code = runCLI(t, "repo", "member", "add", "-R", "demo", "bob") // one positional: -R names the repo
	require.Zero(t, code, errb)
	assert.Equal(t, "bob is developer of demo\n", out)
	out, errb, code = runCLI(t, "repo", "members", "demo")
	require.Zero(t, code, errb)
	assert.Equal(t, "alice\tviewer\nbob\tdeveloper\n", out)
	out, errb, code = runCLI(t, "repo", "member", "remove", "demo", "alice")
	require.Zero(t, code, errb)
	assert.Equal(t, "removed alice from demo\n", out)

	// --- groups ---
	out, errb, code = runCLI(t, "group", "ls")
	require.Zero(t, code, errb)
	assert.Equal(t, "platform\tlocal\tthe platform team\n", out) // created by "local" on a server without auth
	bare, _, code := runCLI(t, "group")                          // bare lists, as repo and branch do
	require.Zero(t, code)
	assert.Equal(t, out, bare)
	out, errb, code = runCLI(t, "group", "members", "platform")
	require.Zero(t, code, errb)
	assert.Empty(t, out)
	_, errb, code = runCLI(t, "group", "member", "add", "platform", "alice", "--rank", "owner")
	require.Zero(t, code, errb)
	_, errb, code = runCLI(t, "group", "member", "add", "platform", "bob")
	require.Zero(t, code, errb)
	out, errb, code = runCLI(t, "group", "members", "platform")
	require.Zero(t, code, errb)
	assert.Equal(t, "alice\towner\nbob\tdeveloper\n", out)

	// A labelled repository inherits the group's table.
	_, errb, code = runCLI(t, "repo", "edit", "app2", "--group", "platform")
	require.Zero(t, code, errb)
	out, errb, code = runCLI(t, "repo", "members", "app2", "--json", "--jq", ".members[] | [.user, .rank, .viaGroup] | @tsv")
	require.Zero(t, code, errb)
	assert.Equal(t, "alice\towner\tplatform\nbob\tdeveloper\tplatform\n", out)

	_, errb, code = runCLI(t, "group", "member", "remove", "platform", "bob")
	require.Zero(t, code, errb)
	out, errb, code = runCLI(t, "group", "members", "platform")
	require.Zero(t, code, errb)
	assert.Equal(t, "alice\towner\n", out)
	_, errb, code = runCLI(t, "group", "delete", "platform")
	require.Zero(t, code, errb)
	out, _, code = runCLI(t, "group", "ls", "--json", "--jq", ".groups | length")
	require.Zero(t, code)
	assert.Equal(t, "0\n", out)
	out, _, code = runCLI(t, "repo", "members", "app2")
	require.Zero(t, code)
	assert.Empty(t, out, "the labels went with the group")
	_, errb, code = runCLI(t, "group", "bogus")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "unknown command") // cobra's own wording, as for repo

	// Last, because it leaves the repository without a default branch:
	// --force does what it says.
	out, errb, code = onDemo("branch", "delete", "main", "--force")
	require.Zero(t, code, errb)
	assert.Equal(t, "deleted refs/heads/main (was "+head[:8]+")\n", out)
	_, ok4 := lsRemote()["refs/heads/main"]
	assert.False(t, ok4)
}
