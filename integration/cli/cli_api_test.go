// cli_api_test.go — T135 (docs/operations/testing.md): the API lane on a
// real stack. BANYAN_TOKEN is a personal access token carried without a
// login — the non-interactive lane for agents and CI — and `banyan api`
// reaches the REST contract with nothing but that. The stack here is the
// production auth composition (static table under TokenPolicy), so the
// scope ceiling and the account check are the server's, not a mock's.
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

	"github.com/banyan-vcs/banyan/api"
	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/rpc"
	"github.com/banyan-vcs/banyan/internal/storage"
)

func TestCLIApiLane(t *testing.T) {
	support.NeedGit(t)

	ms := meta.NewMemoryMetaStore()
	policy := &auth.TokenPolicy{
		Inner:  &auth.StaticPolicy{Users: map[string]string{"alice": "pw", "bob": "pw", "boss": "pw"}, Admins: []string{"boss"}},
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

	// No login, no config: the environment is the only credential channel.
	t.Setenv("BANYAN_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("BANYAN_HOME", t.TempDir())
	t.Setenv("BANYAN_SERVER", hs.URL)
	t.Setenv("BANYAN_TOKEN", "")
	t.Setenv("BANYAN_USER", "")

	// mint hands alice a personal access token over the API, the way an
	// administrator would with curl: the plaintext appears once.
	mint := func(scope string) string {
		t.Helper()
		body := fmt.Sprintf(`{"name":"t135","scope":%q}`, scope)
		req, _ := http.NewRequest(http.MethodPost, hs.URL+"/api/v1/auth/tokens", strings.NewReader(body))
		req.SetBasicAuth("alice", "pw")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var out struct {
			Token string `json:"token"`
			Scope string `json:"scope"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		require.True(t, strings.HasPrefix(out.Token, "banyan_"))
		return out.Token
	}
	write := mint("write")

	// ① Anonymous: the contract is public, the account is not.
	out, errb, code := runCLI(t, "api", "openapi.json", "--jq", ".info.title")
	require.Zero(t, code, errb)
	var served struct {
		Info struct {
			Title string `json:"title"`
		} `json:"info"`
	}
	require.NoError(t, json.Unmarshal(api.OpenAPIJSON(), &served))
	assert.Equal(t, served.Info.Title+"\n", out)
	_, errb, code = runCLI(t, "api", "auth/whoami")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "error: HTTP_401: authentication required")

	// ② The token names its account; BANYAN_USER only pins it, and a pin
	// that disagrees with the token is a rejection, not a downgrade.
	t.Setenv("BANYAN_TOKEN", write)
	out, errb, code = runCLI(t, "whoami")
	require.Zero(t, code, errb)
	assert.Equal(t, "alice\n", out)
	t.Setenv("BANYAN_USER", "alice")
	out, _, code = runCLI(t, "--json", "whoami")
	require.Zero(t, code)
	assert.JSONEq(t, `{"user":"alice","mustChange":false}`, out)
	t.Setenv("BANYAN_USER", "bob")
	_, errb, code = runCLI(t, "whoami")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "BANYAN_TOKEN was rejected")
	t.Setenv("BANYAN_USER", "")
	t.Setenv("BANYAN_TOKEN", "banyan_not_a_token")
	_, errb, code = runCLI(t, "whoami")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "error: HTTP_401: authentication required")
	t.Setenv("BANYAN_TOKEN", write)

	// A path no handler knows is a failure with the server's own words,
	// whichever plane answers it.
	_, errb, code = runCLI(t, "api", "definitely/not/registered")
	assert.Equal(t, 2, code)
	assert.True(t, strings.HasPrefix(errb, "error: HTTP_404: ") || strings.HasPrefix(errb, "error: NOT_FOUND"), errb)

	// ③ The lane drives the repo: create over the API, seed over git with
	// the same token as the password, then read back through the API.
	t.Setenv("BANYAN_TOKEN", write)
	out, errb, code = runCLI(t, "api", "-X", "POST", "repos", "-f", "name=demo", "-f", "description=from the lane")
	require.Zero(t, code, errb)
	assert.JSONEq(t, `{"name":"demo","parent":""}`, out)
	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "t135 seed\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	pushURL := strings.Replace(hs.URL, "http://", "http://alice:"+write+"@", 1) + "/r/demo.git"
	support.Git(t, src, "push", "-q", pushURL, "main")
	support.Git(t, src, "checkout", "-q", "-b", "feat")
	support.Write(t, filepath.Join(src, "feat.txt"), "feature\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "feat")
	support.Git(t, src, "push", "-q", pushURL, "feat")

	out, errb, code = runCLI(t, "api", "repos/demo/merge-requests")
	require.Zero(t, code, errb)
	assert.JSONEq(t, `{"repo":"demo","merge_requests":[]}`, out)
	out, errb, code = runCLI(t, "api", "-X", "GET", "refs", "-f", "repo=demo", "--jq", ".refs[].name")
	require.Zero(t, code, errb)
	assert.Equal(t, "HEAD\nrefs/heads/feat\nrefs/heads/main\n", out)

	// ④ A merge request opened through the lane: 201, and --jq picks the
	// number out for the script that follows.
	out, errb, code = runCLI(t, "api", "-X", "POST", "repos/demo/merge-requests",
		"-f", "source=feat", "-f", "target=main", "-f", "title=lane: feat", "--jq", ".iid")
	require.Zero(t, code, errb)
	assert.Equal(t, "1\n", out)
	out, _, code = runCLI(t, "api", "repos/demo/merge-requests/1", "-i")
	require.Zero(t, code)
	assert.Contains(t, out, "HTTP/1.1 200 OK\r\n")
	assert.Contains(t, out, `"title": "lane: feat"`)

	// ⑤ The scope ceiling is the server's: a read token reads and is
	// refused on the write, with the gateway's own code.
	read := mint("read")
	t.Setenv("BANYAN_TOKEN", read)
	_, errb, code = runCLI(t, "api", "repos")
	require.Zero(t, code, errb)
	_, errb, code = runCLI(t, "api", "-X", "POST", "repos", "-f", "name=nope")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "error: FORBIDDEN")

	// ⑥ version: the client's build, and the server's protocol from the
	// same lane.
	out, errb, code = runCLI(t, "version")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "banyand proto 2 at "+hs.URL)
	assert.Contains(t, out, "objects-batch")
	out, _, code = runCLI(t, "version", "--json", "--jq", ".server.proto")
	require.Zero(t, code)
	assert.Equal(t, "2\n", out)

	// ⑦ A dead server is a network error (3), never a usage error.
	t.Setenv("BANYAN_SERVER", "http://127.0.0.1:1")
	_, errb, code = runCLI(t, "api", "repos")
	assert.Equal(t, 3, code)
	assert.Contains(t, errb, "network error:")

	// ⑧ The token never reached the config on disk.
	raw, err := os.ReadFile(os.Getenv("BANYAN_CONFIG"))
	if err == nil {
		assert.NotContains(t, string(raw), write)
		assert.NotContains(t, string(raw), read)
	}
}
