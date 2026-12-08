// mergerequest_review_test.go — T139 (docs/operations/testing.md): the
// merge-request family on the API lane, end to end and with no working
// tree. Three accounts — the author, a reviewer and an admin — drive two
// merge requests from opening to merge through their tokens; the landed
// result is what a real git client sees. The same run covers `branch
// rule`, the gate the merge is counted against.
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
	"github.com/banyan-vcs/banyan/internal/rpc"
	"github.com/banyan-vcs/banyan/internal/storage"
)

func TestCLIMergeRequestReview(t *testing.T) {
	support.NeedGit(t)

	ms := meta.NewMemoryMetaStore()
	// The production shape of the static topology's base (cmd/banyand wires
	// the metadata plane in): the policy can tell the repository's owner.
	policy := &auth.TokenPolicy{
		Inner:  &auth.StaticPolicy{Users: map[string]string{"alice": "pw", "bob": "pw", "boss": "pw"}, Admins: []string{"boss"}, RepoState: ms},
		Tokens: ms,
	}
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(support.TempDirQuiet(t)), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	gw := gitwire.NewServer(ms, objects, model.SHA1)
	gw.Auth = policy
	srv := rpc.NewServer(ms, objects, model.SHA1)
	srv.Auth = policy
	mux := http.NewServeMux()
	gw.Register(mux)
	srv.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)

	// No login, no config file with a session: each account acts through
	// a token in the environment.
	t.Setenv("BANYAN_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("BANYAN_HOME", t.TempDir())
	t.Setenv("BANYAN_SERVER", hs.URL)
	t.Setenv("BANYAN_USER", "")
	as := func(user, scope string) string {
		t.Helper()
		body := fmt.Sprintf(`{"name":"t139","scope":%q}`, scope)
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
		return out.Token
	}
	// on runs a command against the demo repository, with no workspace.
	on := func(args ...string) (string, string, int) {
		return runCLI(t, append([]string{"-R", "demo"}, args...)...)
	}
	mr := func(args ...string) (string, string, int) {
		return on(append([]string{"merge-request"}, args...)...)
	}

	// The repository and its two branches go in over git, the way a
	// developer puts them; the family itself never needs a working tree.
	as("alice", "write")
	_, errb, code := runCLI(t, "api", "-X", "POST", "repos", "-f", "name=demo")
	require.Zero(t, code, errb)
	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "demo\nsecond line\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	pushURL := strings.Replace(hs.URL, "http://", "http://alice:"+os.Getenv("BANYAN_TOKEN")+"@", 1) + "/r/demo.git"
	support.Git(t, src, "push", "-q", pushURL, "main")
	support.Git(t, src, "checkout", "-q", "-b", "feat")
	support.Write(t, filepath.Join(src, "README.md"), "demo\nsecond line, fixed\n")
	support.Write(t, filepath.Join(src, "feat.txt"), "feature\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "feat")
	support.Git(t, src, "push", "-q", pushURL, "feat")

	// --- opening, with a description; --json is the server's 201 ---
	out, errb, code := mr("open", "feat", "main", "feat into main", "-d", "please review")
	require.Zero(t, code, errb)
	assert.Equal(t, "!1 "+hs.URL+"/r/demo/-/merge_requests/1\n", out)
	out, errb, code = mr("open", "feat", "main", "again", "--json", "--jq", "[.iid, .description, .source_head != \"\"]")
	require.Zero(t, code, errb)
	assert.Equal(t, "[2,null,true]\n", out)

	// --- listing: the repository's, and every repository's without -R ---
	out, errb, code = mr("ls", "open")
	require.Zero(t, code, errb)
	assert.Equal(t, "!2   open    again                    feat → main (alice)\n"+
		"!1   open    feat into main           feat → main (alice)\n", out, "newest first")
	out, _, code = mr("ls", "merged")
	require.Zero(t, code)
	assert.Empty(t, out)
	out, errb, code = runCLI(t, "merge-request", "ls", "open", "--jq", ".merge_requests[].repo")
	require.Zero(t, code, errb)
	assert.Equal(t, "demo\ndemo\n", out, "without a repository every one is listed")
	_, errb, code = mr("ls", "bogus")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "want open, merged or closed")

	// --- the detail, as text and as the server's view ---
	out, errb, code = mr("show", "1")
	require.Zero(t, code, errb)
	assert.Equal(t, "!1 feat into main [open]\nfeat → main · opened by alice\nmergeable: no conflicts\n", out)
	out, errb, code = mr("show", "1", "--json", "--jq", "[.mergeable, .source_tip != \"\", .merge_base != \"\"]")
	require.Zero(t, code, errb)
	assert.Equal(t, "[true,true,true]\n", out)

	// --- the gate: a rule on main, and the approvals are counted ---
	as("boss", "admin")
	out, errb, code = on("branch", "rule", "set", "main", "--level", "merge-request-only")
	require.Zero(t, code, errb)
	assert.Equal(t, "/\tmain\tdirect push none\tdelete none\tforce push off\tapprovals 1\n", out, "approvals left out are the rule's default, one")
	out, errb, code = on("branch", "rule", "ls", "--json", "--jq", ".rules[0] | [.branch, .level, .approvals]")
	require.Zero(t, code, errb)
	assert.Equal(t, `["main","merge-request-only",1]`+"\n", out)

	as("alice", "write")
	out, errb, code = mr("show", "1")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "target rule: merge-request-only · direct push none, delete none, force push off, approvals 0/1\n")
	_, errb, code = mr("approve", "1")
	assert.Equal(t, 2, code, "the author cannot approve their own merge request")
	assert.Contains(t, errb, "author")
	_, errb, code = mr("merge", "1")
	assert.Equal(t, 1, code, "below the approval count is a conflict")
	assert.Contains(t, errb, "CONFLICT_MERGE_REQUEST")
	assert.Contains(t, errb, "approval")

	// --- the reviewer: a blocking review, an anchored comment ---
	as("bob", "write")
	out, errb, code = mr("review", "1", "request-changes", "the second line reads wrong")
	require.Zero(t, code, errb)
	assert.Equal(t, "#1 review request-changes on !1\n", out)
	out, errb, code = mr("comment", "1", "typo here", "--path", "README.md", "--side", "new", "--line", "2")
	require.Zero(t, code, errb)
	assert.Equal(t, "#2 on !1\n", out)

	as("alice", "write")
	out, errb, code = mr("show", "1")
	require.Zero(t, code, errb)
	assert.Equal(t, "!1 feat into main [open]\nfeat → main · opened by alice\n"+
		"mergeable: no conflicts\ntarget rule: merge-request-only · direct push none, delete none, force push off, approvals 0/1\nblocking: bob\n", out)
	out, errb, code = mr("comment", "1", "fixed on the next push", "--reply", "2")
	require.Zero(t, code, errb)
	assert.Equal(t, "#3 on !1\n", out)

	// --- the discussion as text: threads with their replies, then the
	// approvals in order ---
	out, errb, code = mr("comments", "1")
	require.Zero(t, code, errb)
	assert.Regexp(t, `(?m)^#1 bob \d{4}-\d{2}-\d{2} \d{2}:\d{2} \[request-changes\]\n    the second line reads wrong\n`, out)
	assert.Regexp(t, `(?m)^#2 bob \d{4}-\d{2}-\d{2} \d{2}:\d{2} README\.md new:2\n    typo here\n    #3 alice \d{4}-\d{2}-\d{2} \d{2}:\d{2}\n        fixed on the next push\n`, out)
	out, errb, code = mr("comments", "1", "--json", "--jq", "[.comments[].id] | sort")
	require.Zero(t, code, errb)
	assert.Equal(t, "[1,2,3]\n", out)

	// --- resolve and unresolve a thread; a reply is not a thread ---
	out, errb, code = mr("resolve", "1", "2")
	require.Zero(t, code, errb)
	assert.Equal(t, "resolved #2 on !1\n", out)
	out, errb, code = mr("comments", "1")
	require.Zero(t, code, errb)
	assert.Regexp(t, `(?m)^    typo here\n    \(resolved by alice\)\n`, out)
	_, errb, code = mr("resolve", "1", "3")
	assert.Equal(t, 2, code, "a reply cannot be resolved")
	assert.Contains(t, errb, "error: INVALID_ARG: merge request comment unknown")
	out, errb, code = mr("unresolve", "1", "2")
	require.Zero(t, code, errb)
	assert.Equal(t, "unresolved #2 on !1\n", out)
	out, errb, code = mr("comments", "1")
	require.Zero(t, code, errb)
	assert.NotContains(t, out, "(resolved")

	// --- the diff: what the merge would change, from the merge base to
	// the source tip ---
	out, errb, code = mr("diff", "1")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "+second line, fixed\n")
	assert.Contains(t, out, "+feature\n")
	out, errb, code = mr("diff", "1", "--path", "README.md")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "+second line, fixed\n")
	assert.NotContains(t, out, "+feature\n")
	out, errb, code = mr("diff", "1", "--path", "nope.txt")
	require.Zero(t, code, errb)
	assert.Empty(t, out)

	// --- approval, its withdrawal, and the merge that lands ---
	as("bob", "write")
	out, errb, code = mr("approve", "1")
	require.Zero(t, code, errb)
	assert.Equal(t, "approved !1\n", out)
	out, errb, code = mr("show", "1", "--json", "--jq", ".approvals")
	require.Zero(t, code, errb)
	assert.Equal(t, `["bob"]`+"\n", out)
	out, errb, code = mr("unapprove", "1")
	require.Zero(t, code, errb)
	assert.Equal(t, "approval withdrawn on !1\n", out)
	out, errb, code = mr("show", "1", "--json", "--jq", ".approvals")
	require.Zero(t, code, errb)
	assert.Equal(t, "[]\n", out)
	_, _, code = mr("merge", "1")
	assert.Equal(t, 1, code, "the withdrawal puts the gate back")
	out, errb, code = mr("review", "1", "approve", "ship it")
	require.Zero(t, code, errb)
	assert.Equal(t, "#4 review approve on !1\n", out)
	out, errb, code = mr("comments", "1")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "approved: bob ")

	as("alice", "write")
	out, errb, code = mr("merge", "1", "-m", "merge feat")
	require.Zero(t, code, errb)
	assert.Regexp(t, `^!1 merged as [0-9a-f]{40}\n$`, out)
	mergeOID := strings.Fields(out)[3]
	remote := support.Git(t, t.TempDir(), "ls-remote", pushURL, "refs/heads/main")
	assert.Contains(t, remote, mergeOID, "the advertised main is the recorded merge commit")
	g := t.TempDir()
	support.Git(t, "", "clone", "-q", pushURL, g)
	assert.Equal(t, "feature\n", support.ReadFile(t, filepath.Join(g, "feat.txt")))
	assert.Equal(t, "demo\nsecond line, fixed\n", support.ReadFile(t, filepath.Join(g, "README.md")))
	out, errb, code = mr("show", "1")
	require.Zero(t, code, errb)
	assert.Equal(t, "merged as "+mergeOID+" by alice\n", lastLine(out))
	out, errb, code = mr("ls", "merged", "--jq", ".merge_requests[].iid")
	require.Zero(t, code, errb)
	assert.Equal(t, "1\n", out)

	// --- close and reopen ---
	out, errb, code = mr("close", "2")
	require.Zero(t, code, errb)
	assert.Equal(t, "!2 closed\n", out)
	_, errb, code = mr("merge", "2")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "closed")
	out, errb, code = mr("reopen", "2")
	require.Zero(t, code, errb)
	assert.Equal(t, "!2 reopened\n", out)

	// --- a body from stdin, for the long ones; its lines stay as written ---
	r, w, err := os.Pipe()
	require.NoError(t, err)
	_, err = w.WriteString("a long body,\nand another line\n")
	require.NoError(t, err)
	require.NoError(t, w.Close())
	oldStdin := os.Stdin
	os.Stdin = r
	out, errb, code = mr("comment", "2", "-")
	os.Stdin = oldStdin
	require.Zero(t, code, errb)
	assert.Equal(t, "#1 on !2\n", out)
	out, errb, code = mr("comments", "2")
	require.Zero(t, code, errb)
	assert.Regexp(t, `^#1 alice \d{4}-\d{2}-\d{2} \d{2}:\d{2}\n    a long body,\n    and another line\n$`, out)

	// --- the link sits on the web console the server advertises, and on
	// the server talked to when it advertises none (as every open above) ---
	srv.WebURL = "http://console.example:3000/" // configured with a slash; the link joins with one
	out, errb, code = mr("open", "feat", "main", "linked")
	require.Zero(t, code, errb)
	assert.Equal(t, "!3 http://console.example:3000/r/demo/-/merge_requests/3\n", out)
	srv.WebURL = ""

	// --- the rule is the owner's to remove: alice opened the repository, so
	// her write token does; a developer's does not (docs/design/branch-protection.md
	// §6) ---
	as("bob", "write")
	_, errb, code = on("branch", "rule", "delete", "main")
	assert.Equal(t, 2, code, "a developer who is not the owner changes no rule")
	assert.Contains(t, errb, "FORBIDDEN")
	as("alice", "write")
	out, errb, code = on("branch", "rule", "delete", "main")
	require.Zero(t, code, errb)
	assert.Equal(t, "removed the rule on main\n", out)
	out, errb, code = on("branch", "rule", "ls", "--json")
	require.Zero(t, code, errb)
	assert.JSONEq(t, `{"repo":"demo","rules":[]}`, out)

	// --- the usage errors stay in the client ---
	for _, args := range [][]string{
		{"comment", "1"},
		{"comment", "1", "   "},
		{"comment", "1", "x", "--path", "a.txt"},
		{"comment", "1", "x", "--line", "3"},
		{"review", "1", "bogus"},
		{"resolve", "1", "abc"},
		{"resolve", "1"},
		{"show", "abc"},
		{"diff"},
	} {
		_, errb, code = mr(args...)
		assert.Equal(t, 2, code, "merge-request %v\n%s", args, errb)
		assert.NotEmpty(t, errb)
	}
	_, errb, code = on("branch", "rule", "set", "main", "--approvals", "12", "--level", "protected")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "0 to 9")
}

// lastLine is the final line of a text answer.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	return lines[len(lines)-1] + "\n"
}
