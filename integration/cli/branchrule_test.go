// branchrule_test.go — T167 on the CLI (docs/design/branch-protection.md
// §8): `branch rule` speaks the rule's four settings — set writes the whole
// rule, edit only what its flags name, --sub picks the timeline — a rename
// carries the rule to the new name, the repository owner is shown and
// transferred, and a rule's refusal reaches the caller with its own code.
package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

func TestCLIBranchRules(t *testing.T) {
	support.NeedGit(t)

	// The static topology's production shape (cmd/banyand wires it): the
	// policy can tell the repository's owner. Alice opens the repository.
	ms := meta.NewMemoryMetaStore()
	policy := &auth.TokenPolicy{
		Inner:  &auth.StaticPolicy{Users: map[string]string{"alice": "pw", "bob": "pw", "boss": "pw"}, Admins: []string{"boss"}, RepoState: ms},
		Tokens: ms,
	}
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(support.TempDirQuiet(t)), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	gw := gitwire.NewServer(ms, objects, model.SHA1)
	gw.Auth = policy
	srv := support.NewAPI(ms, objects)
	srv.Auth = policy
	mux := http.NewServeMux()
	gw.Register(mux)
	srv.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)

	t.Setenv("BANYAN_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("BANYAN_HOME", t.TempDir())
	t.Setenv("BANYAN_SERVER", hs.URL)
	t.Setenv("BANYAN_USER", "")
	as := func(user, scope string) {
		t.Helper()
		body := fmt.Sprintf(`{"name":"t167","scope":%q}`, scope)
		req, _ := http.NewRequest(http.MethodPost, hs.URL+"/api/v1/auth/tokens", strings.NewReader(body))
		req.SetBasicAuth(user, "pw")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var out struct {
			Token string `json:"token"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		t.Setenv("BANYAN_TOKEN", out.Token)
	}
	on := func(args ...string) (string, string, int) {
		t.Helper()
		return runCLI(t, append([]string{"-R", "demo"}, args...)...)
	}
	rule := func(args ...string) (string, string, int) {
		t.Helper()
		return on(append([]string{"branch", "rule"}, args...)...)
	}
	// line is one rule as the CLI prints it.
	line := func(anchor, branch, push, del, force string, approvals int) string {
		return fmt.Sprintf("%s\t%s\tdirect push %s\tdelete %s\tforce push %s\tapprovals %d\n",
			anchor, branch, push, del, force, approvals)
	}

	as("alice", "write")
	_, errb, code := runCLI(t, "api", "-X", "POST", "repos", "-f", "name=demo")
	require.Zero(t, code, errb)
	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "demo\n")
	support.Write(t, filepath.Join(src, "lib", "a.txt"), "a\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	pushURL := strings.Replace(hs.URL, "http://", "http://alice:"+os.Getenv("BANYAN_TOKEN")+"@", 1) + "/r/demo.git"
	support.Git(t, src, "push", "-q", pushURL, "main")
	for _, branch := range []string{"feat", "plain"} {
		support.Git(t, src, "checkout", "-q", "-b", branch, "main")
		support.Git(t, src, "push", "-q", pushURL, branch)
	}

	// --- set: the whole rule; what a flag leaves out is the default ---
	out, errb, code := rule("set", "main", "--direct-push", "developer", "--delete", "owner", "--force-push", "--approvals", "2")
	require.Zero(t, code, errb)
	assert.Equal(t, line("/", "main", "developer", "owner", "on", 2), out)
	out, errb, code = rule("set", "main")
	require.Zero(t, code, errb)
	assert.Equal(t, line("/", "main", "owner", "none", "off", 1), out, "a rule set with no setting is the default rule")
	out, errb, code = rule("set", "main", "--level", "merge-request-only")
	require.Zero(t, code, errb)
	assert.Equal(t, line("/", "main", "none", "none", "off", 1), out, "the two-level shorthand still works")
	out, errb, code = rule("set", "main", "--level", "protected", "--approvals", "0")
	require.Zero(t, code, errb)
	assert.Equal(t, line("/", "main", "owner", "none", "off", 0), out, "a stated 0 is no approval gate")

	// --- edit: only what its flags name ---
	_, errb, code = rule("set", "release/v1", "--direct-push", "developer", "--approvals", "3")
	require.Zero(t, code, errb)
	out, errb, code = rule("edit", "release/v1", "--force-push")
	require.Zero(t, code, errb)
	assert.Equal(t, line("/", "release/v1", "developer", "none", "on", 3), out)
	out, errb, code = rule("edit", "release/v1", "--force-push=false", "--delete", "developer")
	require.Zero(t, code, errb)
	assert.Equal(t, line("/", "release/v1", "developer", "developer", "off", 3), out, "--force-push=false is a change too")
	_, errb, code = rule("edit", "release/v1")
	assert.Equal(t, 2, code, errb)
	assert.Contains(t, errb, "nothing to change")
	_, errb, code = rule("edit", "nope", "--delete", "owner")
	assert.Equal(t, 2, code, errb)
	assert.Contains(t, errb, "NOT_FOUND")

	// --- ls, and --sub picks the timeline ---
	out, errb, code = rule("set", "release/v1", "--sub", "/lib", "--direct-push", "owner")
	require.Zero(t, code, errb)
	assert.Equal(t, line("/lib", "release/v1", "owner", "none", "off", 1), out)
	out, errb, code = rule("ls")
	require.Zero(t, code, errb)
	assert.Equal(t, line("/", "main", "owner", "none", "off", 0)+
		line("/", "release/v1", "developer", "developer", "off", 3)+
		line("/lib", "release/v1", "owner", "none", "off", 1), out)
	out, errb, code = rule("ls", "--sub", "/lib")
	require.Zero(t, code, errb)
	assert.Equal(t, line("/lib", "release/v1", "owner", "none", "off", 1), out)
	out, errb, code = rule("delete", "release/v1", "--sub", "/lib")
	require.Zero(t, code, errb)
	assert.Equal(t, "removed the rule on release/v1 on /lib\n", out)
	out, errb, code = rule("ls", "--json", "--jq", "[.rules[].anchor]")
	require.Zero(t, code, errb)
	assert.Equal(t, `["/","/"]`+"\n", out)

	// --- the settings are the owner's or a service administrator's: an
	// administrator's token, the scope being the ceiling ---
	as("bob", "write")
	_, errb, code = rule("set", "main")
	assert.Equal(t, 2, code, errb)
	assert.Contains(t, errb, "FORBIDDEN")
	as("boss", "admin")
	out, errb, code = rule("set", "main")
	require.Zero(t, code, errb)
	assert.Equal(t, line("/", "main", "owner", "none", "off", 1), out, "an administrator changes any rule")

	// --- a rule's refusal reaches the caller with its own code ---
	as("bob", "write")
	note := filepath.Join(t.TempDir(), "note.txt")
	support.Write(t, note, "direct\n")
	_, errb, code = on("file", "commit", "-b", "main", "-m", "direct", "--put", "note.txt="+note)
	assert.Equal(t, 2, code, errb)
	assert.Contains(t, errb, "BRANCH_PROTECTED")
	assert.Contains(t, errb, "protected branch: open a merge request")

	// --- rename: the rule follows the branch ---
	as("alice", "write")
	_, errb, code = rule("set", "feat")
	require.Zero(t, code, errb)
	_, errb, code = rule("set", "feat", "--sub", "/lib", "--direct-push", "developer")
	require.Zero(t, code, errb)
	// The developer is told before anything moves.
	as("bob", "write")
	_, errb, code = on("branch", "rename", "feat", "feature")
	assert.Equal(t, 2, code, errb)
	assert.Contains(t, errb, "has a rule")
	assert.Contains(t, errb, "developer")
	// An unruled branch is anybody's to rename.
	out, errb, code = on("branch", "rename", "plain", "simple")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "renamed refs/heads/plain -> refs/heads/simple")
	// The owner: the rule is set on the new name on every timeline, the
	// branch stands, and the old name loses both.
	as("alice", "write")
	out, errb, code = rule("ls", "--json", "--jq", `[.rules[] | select(.branch == "feat" or .branch == "feature") | [.anchor, .branch, .direct_push]]`)
	require.Zero(t, code, errb)
	assert.Equal(t, `[["/","feat","owner"],["/lib","feat","developer"]]`+"\n", out)
	out, errb, code = on("branch", "rename", "feat", "feature", "--json")
	require.Zero(t, code, errb)
	var renamed struct {
		From  string `json:"from"`
		To    string `json:"to"`
		Head  string `json:"head"`
		Rules int    `json:"rules"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &renamed))
	assert.Equal(t, "feat", renamed.From)
	assert.Equal(t, "feature", renamed.To)
	assert.NotEmpty(t, renamed.Head)
	assert.Equal(t, 2, renamed.Rules, "one rule per timeline followed")
	out, errb, code = rule("ls", "--json", "--jq", `[.rules[] | select(.branch == "feat" or .branch == "feature") | [.anchor, .branch, .direct_push]]`)
	require.Zero(t, code, errb)
	assert.Equal(t, `[["/","feature","owner"],["/lib","feature","developer"]]`+"\n", out)
	out, errb, code = on("branch", "ls")
	require.Zero(t, code, errb)
	assert.NotContains(t, out, "feat\n", "the old name is gone")
	assert.Contains(t, out, "feature\n")
	// An unruled rename reports no rule.
	out, errb, code = on("branch", "rename", "simple", "plain", "--json")
	require.Zero(t, code, errb)
	assert.Contains(t, out, `"rules": 0`)

	// A rule on the new name is not overwritten — the carried one would
	// replace it, and the name may be ruled before any branch exists: the
	// rename is refused before anything moves.
	_, errb, code = rule("set", "landing", "--direct-push", "none")
	require.Zero(t, code, errb)
	_, errb, code = on("branch", "rename", "feature", "landing")
	assert.Equal(t, 2, code, errb)
	assert.Contains(t, errb, "landing already has a rule")
	out, errb, code = rule("ls", "--json", "--jq", `[.rules[] | select(.branch == "landing") | .direct_push]`)
	require.Zero(t, code, errb)
	assert.Equal(t, `["none"]`+"\n", out, "the rule on the new name is as it was")
	out, errb, code = on("branch", "ls")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "feature\n", "the old name is as it was")
	_, errb, code = rule("delete", "landing")
	require.Zero(t, code, errb)

	// --- the owner: shown with the repository, transferred with repo edit ---
	out, errb, code = on("repo", "show", "demo")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "owner\talice\n")
	out, errb, code = on("repo", "edit", "demo", "--owner", "bob")
	require.Zero(t, code, errb)
	assert.Equal(t, "demo: owner set to bob\n", out)
	out, errb, code = on("repo", "show", "demo")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "owner\tbob\n")
	// Alice stands as a developer of the repository from there.
	_, errb, code = rule("delete", "main")
	assert.Equal(t, 2, code, errb)
	assert.Contains(t, errb, "FORBIDDEN")
	as("bob", "write")
	out, errb, code = on("repo", "edit", "demo", "--owner", "alice")
	require.Zero(t, code, errb)
	assert.Equal(t, "demo: owner set to alice\n", out)
	_, errb, code = on("repo", "edit", "demo")
	assert.Equal(t, 2, code, errb)
	assert.Contains(t, errb, "--owner")

	// --- the usage errors stay in the client ---
	for _, args := range [][]string{
		{"set", "main", "--level", "merge-request-only", "--direct-push", "developer"},
		{"set", "main", "--direct-push", "everybody"},
		{"set", "main", "--delete", "root"},
		{"set", "main", "--level", "loose"},
		{"set", "main", "--approvals", "12"},
		{"edit", "main", "--approvals", "-1"},
		{"delete"},
		{"ls", "extra"},
	} {
		_, errb, code = rule(args...)
		assert.Equal(t, 2, code, "branch rule %v\n%s", args, errb)
		assert.NotEmpty(t, errb)
	}

	// The gate is the root's alone, and the client says so before a request
	// goes out — the usage error, not the server's refusal.
	for _, args := range [][]string{
		{"set", "main", "--sub", "/lib", "--direct-push", "none"},
		{"set", "main", "--sub", "/lib", "--level", "merge-request-only"},
		{"edit", "release/v1", "--sub", "/lib", "--direct-push", "none"},
	} {
		_, errb, code = rule(args...)
		assert.Equal(t, 2, code, "branch rule %v\n%s", args, errb)
		assert.Contains(t, errb, "branch rule "+args[0]+" "+args[1]+": --sub /lib with direct push none", "branch rule %v", args)
		assert.NotContains(t, errb, "belongs at the root", "branch rule %v: the client said it, not the server", args)
	}

	// The root spelled as a directory still takes the gate — as the owner,
	// the repository being alice's again — and the server's own refusal
	// reaches a client that sends the rule all the same.
	as("alice", "write")
	out, errb, code = rule("set", "main", "--sub", "/", "--direct-push", "none")
	require.Zero(t, code, errb)
	assert.Equal(t, line("/", "main", "none", "none", "off", 1), out)
	resp, err := http.DefaultClient.Do(mustRequest(t, http.MethodPut, hs.URL+"/api/v1/repos/demo/branch-rules/gate?sub=/lib",
		os.Getenv("BANYAN_TOKEN"), `{"direct_push":"none","approvals":1}`))
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "the server's own refusal")
}

// mustRequest builds a token-authenticated JSON request for the raw wire.
func mustRequest(t *testing.T, method, url, token, body string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	require.NoError(t, err)
	req.SetBasicAuth("", token)
	req.Header.Set("Content-Type", "application/json")
	return req
}
