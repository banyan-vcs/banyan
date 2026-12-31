// T270 (docs/operations/testing.md): `hook ls|set|delete` and
// `access ls|set|delete` against a real server — a hook registered, listed
// without its secret, replaced, removed; a directory rule set, listed,
// opened again.
package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
)

func TestCLIHooksAndAccess(t *testing.T) {
	support.NeedGit(t)
	s := support.NewServer(t)
	src := support.SeedRepo(t, s, "hooks")
	support.Git(t, src, "push", "-q", s.RepoURL("hooks"), "main")
	t.Setenv("BANYAN_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("BANYAN_HOME", t.TempDir())
	t.Setenv("BANYAN_SERVER", s.URL)
	t.Setenv("BANYAN_TOKEN", "")
	t.Setenv("BANYAN_USER", "")

	// A hook the server will call at push time: it counts the calls and
	// allows everything.
	var calls int
	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		fmt.Fprint(w, "ok")
	}))
	defer callback.Close()

	// set registers, ls lists without the secret, set again replaces.
	stdout, stderr, code := runCLI(t, "hook", "set", "hooks", "ci", "--url", callback.URL, "--dir", "/lib", "--secret", "s3cr3t")
	require.Zero(t, code, stderr)
	assert.Equal(t, "ci\tlib\tpre-receive\t"+callback.URL+"\n", stdout)
	stdout, stderr, code = runCLI(t, "hook", "ls", "hooks")
	require.Zero(t, code, stderr)
	assert.Equal(t, "ci\tlib\tpre-receive\t"+callback.URL+"\n", stdout, "the secret stays off the line")
	stdout, stderr, code = runCLI(t, "hook", "ls", "hooks", "--jq", ".hooks[0].secret")
	require.Zero(t, code, stderr)
	assert.Equal(t, "s3cr3t\n", stdout, "the server's answer carries it; the text does not")
	stdout, stderr, code = runCLI(t, "hook", "set", "hooks", "ci", "--url", callback.URL, "--event", "update,post-receive", "--timeout-ms", "1500")
	require.Zero(t, code, stderr)
	assert.Equal(t, "ci\t/\tupdate,post-receive\t"+callback.URL+"\n", stdout, "replaced whole: the directory is gone")
	// One positional: the repository comes from -R; the default event is
	// pre-receive.
	stdout, stderr, code = runCLI(t, "-R", "hooks", "hook", "set", "lint", "--url", callback.URL)
	require.Zero(t, code, stderr)
	assert.Equal(t, "lint\t/\tpre-receive\t"+callback.URL+"\n", stdout)
	stdout, stderr, code = runCLI(t, "hook", "ls", "hooks")
	require.Zero(t, code, stderr)
	assert.Equal(t, "ci\t/\tupdate,post-receive\t"+callback.URL+"\nlint\t/\tpre-receive\t"+callback.URL+"\n", stdout)
	// The hook is live: a push calls the callback.
	before := calls
	support.Write(t, filepath.Join(src, "lib", "a.txt"), "a-v2\n")
	support.Git(t, src, "commit", "-qam", "hooks: a push the hooks see")
	support.Git(t, src, "push", "-q", s.RepoURL("hooks"), "main")
	assert.Greater(t, calls, before, "the registered hooks were called")
	// What the CLI refuses before sending anything.
	for _, bad := range []struct {
		args []string
		want string
	}{
		{[]string{"hook", "set", "hooks", "a/b", "--url", callback.URL}, "one token"},
		{[]string{"hook", "set", "hooks", "ci", "--url", "ftp://x"}, "http(s) URL"},
		{[]string{"hook", "set", "hooks", "ci", "--url", callback.URL, "--event", "pre-push"}, "pre-receive, update or post-receive"},
		{[]string{"hook", "set", "hooks", "ci", "--url", callback.URL, "--dir", "../lib"}, "no . or .. in it"},
	} {
		_, stderr, code = runCLI(t, bad.args...)
		assert.Equal(t, 2, code, "%v", bad.args)
		assert.Contains(t, stderr, bad.want, "%v", bad.args)
	}
	stdout, stderr, code = runCLI(t, "hook", "delete", "hooks", "ci")
	require.Zero(t, code, stderr)
	assert.Equal(t, "removed hook ci\n", stdout)
	stdout, stderr, code = runCLI(t, "hook", "ls", "hooks", "--json")
	require.Zero(t, code, stderr)
	assert.Regexp(t, `"id":\s*"lint"`, stdout)
	assert.NotRegexp(t, `"id":\s*"ci"`, stdout)

	// A directory access rule: set names who may use the directory, ls
	// lists it, delete opens the directory again.
	stdout, stderr, code = runCLI(t, "access", "set", "hooks", "/lib/nested", "alice", "bob")
	require.Zero(t, code, stderr)
	assert.Equal(t, "/lib/nested\talice,bob\n", stdout)
	stdout, stderr, code = runCLI(t, "access", "ls", "hooks")
	require.Zero(t, code, stderr)
	assert.Equal(t, "/lib/nested\talice,bob\n", stdout)
	// One user: the repository may come from -R; a bare name is anchored.
	stdout, stderr, code = runCLI(t, "-R", "hooks", "access", "set", "lib", "carol")
	require.Zero(t, code, stderr)
	assert.Equal(t, "/lib\tcarol\n", stdout)
	stdout, stderr, code = runCLI(t, "access", "ls", "hooks", "--json")
	require.Zero(t, code, stderr)
	assert.JSONEq(t, `{"repo":"hooks","rules":[{"path":"/lib","users":["carol"]},{"path":"/lib/nested","users":["alice","bob"]}]}`, stdout)
	_, stderr, code = runCLI(t, "access", "set", "hooks", "/lib", "carol", "carol")
	assert.Equal(t, 2, code, "a user named twice is refused here")
	assert.Contains(t, stderr, "named once")
	stdout, stderr, code = runCLI(t, "access", "delete", "hooks", "/lib")
	require.Zero(t, code, stderr)
	assert.Equal(t, "removed the access rule on /lib\n", stdout)
	stdout, stderr, code = runCLI(t, "access", "ls", "hooks")
	require.Zero(t, code, stderr)
	assert.Equal(t, "/lib/nested\talice,bob\n", stdout)
	// delete takes the bare name too, anchored like set's (the server
	// answers a rule that is not there the same way: removed).
	_, stderr, code = runCLI(t, "access", "delete", "hooks", "nested")
	require.Zero(t, code, stderr)
	stdout, stderr, code = runCLI(t, "access", "delete", "hooks", "/lib/nested")
	require.Zero(t, code, stderr)
	assert.Equal(t, "removed the access rule on /lib/nested\n", stdout)
	stdout, stderr, code = runCLI(t, "access", "ls", "hooks", "--json")
	require.Zero(t, code, stderr)
	assert.JSONEq(t, `{"repo":"hooks","rules":[]}`, stdout)
}
