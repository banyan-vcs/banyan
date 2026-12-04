// credentials_test.go — T140 (docs/operations/testing.md): the token,
// ssh-key and user families on the API lane. The stack is the production
// auth composition over an account table: alice and bob are managed
// accounts, boss is the admin. Every command runs with a token in the
// environment and no workspace, and what each credential may do is the
// server's rule, not the CLI's.
package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/crypto/ssh"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/rpc"
	"github.com/banyan-vcs/banyan/internal/storage"
)

func TestCLICredentials(t *testing.T) {
	support.NeedGit(t)

	// CI runner CPU: hashing at MinCost — see auth.BcryptCost.
	auth.BcryptCost = bcrypt.MinCost
	t.Cleanup(func() { auth.BcryptCost = bcrypt.DefaultCost })

	ms := meta.NewMemoryMetaStore()
	static := &auth.StaticPolicy{Users: map[string]string{"boss": "pw"}, Admins: []string{"boss"}}
	static.UserSource = ms // managed accounts answer before the config table
	policy := &auth.TokenPolicy{Inner: static, Tokens: ms}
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

	managed := func(name, password string) {
		t.Helper()
		hash, err := auth.HashPassword(password)
		require.NoError(t, err)
		require.NoError(t, ms.PutUser(t.Context(), meta.User{Name: name, Password: hash, CreatedAt: 1}))
	}
	managed("alice", "first-password")
	managed("bob", "bobs-password")

	t.Setenv("BANYAN_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("BANYAN_HOME", t.TempDir())
	t.Setenv("BANYAN_SERVER", hs.URL)
	t.Setenv("BANYAN_USER", "")
	// as mints a token for the account, with its password — the way an
	// administrator would with curl — and puts it in the environment.
	as := func(user, password, scope string) (token, hash string) {
		t.Helper()
		body := fmt.Sprintf(`{"name":"t140-%s","scope":%q}`, user, scope)
		req, _ := http.NewRequest(http.MethodPost, hs.URL+"/api/v1/auth/tokens", strings.NewReader(body))
		req.SetBasicAuth(user, password)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var out struct {
			Token string `json:"token"`
			Hash  string `json:"hash"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		t.Setenv("BANYAN_TOKEN", out.Token)
		return out.Token, out.Hash
	}
	_, seedHash := as("alice", "first-password", "write")
	login := func(user, password string) int {
		t.Helper()
		resp, err := http.Post(hs.URL+"/api/v1/auth/login", "application/json",
			strings.NewReader(fmt.Sprintf(`{"user":%q,"password":%q}`, user, password)))
		require.NoError(t, err)
		defer resp.Body.Close()
		return resp.StatusCode
	}
	hashOf := func(name string) string { // a token's hash, from the listing
		t.Helper()
		out, errb, code := runCLI(t, "token", "ls", "--jq", `.tokens[] | select(.name == "`+name+`") | .hash`)
		require.Zero(t, code, errb)
		return strings.TrimSpace(out)
	}

	// --- token create: the plaintext alone on stdout, the record on
	// stderr, and the token works ---
	out, errb, code := runCLI(t, "token", "create", "ci", "--expires-days", "30")
	require.Zero(t, code, errb)
	assert.Regexp(t, `^banyan_[A-Za-z0-9_-]+\n$`, out, "stdout is the token and nothing else")
	ci := strings.TrimSpace(out)
	assert.Contains(t, errb, "name\tci\nscope\twrite\nexpires\t")
	expiry := regexp.MustCompile(`(?m)^expires\t(\d{4}-\d{2}-\d{2})$`).FindStringSubmatch(errb)
	require.NotNil(t, expiry, errb)
	hash := regexp.MustCompile(`(?m)^hash\t([0-9a-f]{64})$`).FindStringSubmatch(errb)
	require.NotNil(t, hash, errb)
	assert.Contains(t, errb, "shown once")
	t.Setenv("BANYAN_TOKEN", ci)
	out, errb, code = runCLI(t, "whoami")
	require.Zero(t, code, errb)
	assert.Equal(t, "alice\n", out, "the minted token names the account that minted it")

	// --- the listing, and --json as the server's answer ---
	out, errb, code = runCLI(t, "token", "ls")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "ci\twrite\t"+expiry[1]+"\t"+hash[1]+"\n")
	assert.Contains(t, out, "t140-alice\twrite\tnever\t"+seedHash+"\n", "the token this run acts with is listed too")
	out, errb, code = runCLI(t, "--json", "token", "ls", "--jq", "[.tokens[].name] | sort | .[0:2]")
	require.Zero(t, code, errb)
	assert.JSONEq(t, `["ci","t140-alice"]`, out)

	// --- the ceiling: read mints nothing, write never mints admin ---
	out, errb, code = runCLI(t, "token", "create", "forever", "--scope", "read")
	require.Zero(t, code, errb)
	forever := strings.TrimSpace(out)
	_, errb, code = runCLI(t, "token", "create", "up", "--scope", "admin")
	assert.Equal(t, 2, code, "a plain account does not mint an admin token")
	assert.Contains(t, errb, "FORBIDDEN")
	_, errb, code = runCLI(t, "token", "create", "x", "--scope", "root")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "want read, write or admin")
	t.Setenv("BANYAN_TOKEN", forever)
	_, errb, code = runCLI(t, "token", "create", "nope")
	assert.Equal(t, 2, code, "minting is a write-rank act")
	assert.Contains(t, errb, "FORBIDDEN")
	t.Setenv("BANYAN_TOKEN", ci)

	// --- every user's tokens are the admin's to see ---
	_, errb, code = runCLI(t, "token", "ls", "--all")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "FORBIDDEN")
	_, bossHash := as("boss", "pw", "admin")
	out, errb, code = runCLI(t, "token", "ls", "--all")
	require.Zero(t, code, errb)
	assert.Contains(t, out, "alice\tci\twrite\t")
	assert.Contains(t, out, "boss\tt140-boss\tadmin\tnever\t"+bossHash+"\n")
	t.Setenv("BANYAN_TOKEN", ci)

	// --- revoke by a prefix of the hash; the token is dead at once ---
	foreverHash := hashOf("forever")
	require.Len(t, foreverHash, 64)
	out, errb, code = runCLI(t, "token", "revoke", foreverHash[:12])
	require.Zero(t, code, errb)
	assert.Equal(t, "revoked "+foreverHash+"\n", out)
	t.Setenv("BANYAN_TOKEN", forever)
	_, errb, code = runCLI(t, "whoami")
	assert.Equal(t, 2, code, "a revoked token authenticates nothing")
	assert.Contains(t, errb, "authentication required")
	t.Setenv("BANYAN_TOKEN", ci)
	_, errb, code = runCLI(t, "token", "revoke", foreverHash[:12])
	assert.Equal(t, 2, code, "nothing live starts with it any more")
	assert.Contains(t, errb, "none of your live tokens")

	// --- a prefix two tokens share is refused, naming them ---
	for _, name := range []string{"ta", "tb"} {
		out, errb, code = runCLI(t, "token", "create", name)
		require.Zero(t, code, errb)
	}
	ta, tb := hashOf("ta"), hashOf("tb")
	common := 0
	for common < 64 && ta[common] == tb[common] {
		common++
	}
	// The other live tokens of the account — ci and the seed — are named
	// with them whenever their hash starts with the shared prefix too.
	if common > 0 {
		_, errb, code = runCLI(t, "token", "revoke", ta[:common])
		assert.Equal(t, 2, code)
		want := []string{"ta", "tb"}
		for _, other := range []string{"ci", "t140-alice"} {
			if strings.HasPrefix(hashOf(other), ta[:common]) {
				want = append(want, other)
			}
		}
		_, named, found := strings.Cut(strings.TrimSpace(errb), "ambiguous: ")
		require.True(t, found, errb)
		assert.ElementsMatch(t, want, strings.Split(named, ", "), errb)
	}
	// A whole hash needs no lookup.
	for _, h := range []string{ta, tb} {
		out, errb, code = runCLI(t, "token", "revoke", h)
		require.Zero(t, code, errb)
		assert.Equal(t, "revoked "+h+"\n", out)
	}

	// --- ssh-key: add, list, remove, by the whole fingerprint or a prefix ---
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	sshPub, err := ssh.NewPublicKey(pub)
	require.NoError(t, err)
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	fingerprint := ssh.FingerprintSHA256(sshPub)
	out, errb, code = runCLI(t, "ssh-key", "add", line)
	require.Zero(t, code, errb)
	assert.Equal(t, "added "+fingerprint+" ssh-ed25519 \n", out)
	out, errb, code = runCLI(t, "ssh-key", "ls")
	require.Zero(t, code, errb)
	assert.Regexp(t, `^`+regexp.QuoteMeta(fingerprint)+`\tssh-ed25519\t\d{4}-\d{2}-\d{2} \d{2}:\d{2}\t\n$`, out)
	_, errb, code = runCLI(t, "ssh-key", "add", line)
	assert.Equal(t, 2, code, "one key, one row")
	assert.Contains(t, errb, "INVALID_ARG")
	_, errb, code = runCLI(t, "ssh-key", "add", "not a key at all")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "INVALID_ARG")
	// stdin carries the line when the argument is -
	r, w, err := os.Pipe()
	require.NoError(t, err)
	_, err = w.WriteString(line + "\n")
	require.NoError(t, err)
	require.NoError(t, w.Close())
	oldStdin := os.Stdin
	os.Stdin = r
	_, errb, code = runCLI(t, "ssh-key", "add", "-")
	os.Stdin = oldStdin
	assert.Equal(t, 2, code, "the same key again, from stdin, is still a duplicate")
	// An SSH key carries no scope, so a read credential adds none.
	out, errb, code = runCLI(t, "token", "create", "ro", "--scope", "read")
	require.Zero(t, code, errb)
	t.Setenv("BANYAN_TOKEN", strings.TrimSpace(out))
	_, errb, code = runCLI(t, "ssh-key", "add", line)
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "FORBIDDEN")
	t.Setenv("BANYAN_TOKEN", ci)
	out, errb, code = runCLI(t, "ssh-key", "rm", fingerprint[7:20])
	require.Zero(t, code, errb)
	assert.Equal(t, "removed "+fingerprint+"\n", out)
	out, _, code = runCLI(t, "ssh-key", "ls", "--json")
	require.Zero(t, code)
	assert.JSONEq(t, `{"keys":[]}`, out)
	// A whole fingerprint goes to the server as it is; a prefix is matched
	// against the listing first.
	_, errb, code = runCLI(t, "ssh-key", "rm", fingerprint)
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "NOT_FOUND: ssh key unknown")
	_, errb, code = runCLI(t, "ssh-key", "rm", "SHA256:AAAA")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "none of your keys")

	// --- user password: the current one is re-verified, the new one has
	// a floor, and the credential is the caller's token ---
	_, errb, code = runCLI(t, "user", "password", "--current", "wrong-password", "--next", "chosen-pass-1")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "INVALID_CREDENTIALS")
	_, errb, code = runCLI(t, "user", "password", "--current", "first-password", "--next", "short")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "8 at least")
	_, errb, code = runCLI(t, "user", "password")
	assert.Equal(t, 2, code, "no terminal to prompt on")
	assert.Contains(t, errb, "--current is required")
	out, errb, code = runCLI(t, "user", "password", "--current", "first-password", "--next", "chosen-pass-1")
	require.Zero(t, code, errb)
	assert.Equal(t, "password changed\n", out)
	assert.Equal(t, http.StatusOK, login("alice", "chosen-pass-1"))
	assert.NotEqual(t, http.StatusOK, login("alice", "first-password"))
	out, errb, code = runCLI(t, "whoami")
	require.Zero(t, code, errb, "a token of its own outlives the password it was minted with")
	assert.Equal(t, "alice\n", out)

	// --- a commit made over the API is authored as the account, not as
	// whoever sits at the keyboard ---
	note := filepath.Join(t.TempDir(), "a.txt")
	require.NoError(t, os.WriteFile(note, []byte("by alice\n"), 0o644))
	_, errb, code = runCLI(t, "repo", "create", "authored")
	require.Zero(t, code, errb)
	_, errb, code = runCLI(t, "-R", "authored", "file", "commit", "-m", "by the lane", "--put", "a.txt="+note)
	require.Zero(t, code, errb)
	out, errb, code = runCLI(t, "-R", "authored", "log", "-n", "1", "--json", "--jq", ".entries[0].author")
	require.Zero(t, code, errb)
	assert.Equal(t, "alice <alice@banyan.local>\n", out)

	// --- the administrator's reset, as text and as the server's answer ---
	_, errb, code = runCLI(t, "user", "reset-password", "bob")
	assert.Equal(t, 2, code, "a plain account resets nothing")
	assert.Contains(t, errb, "FORBIDDEN")
	as("boss", "pw", "admin")
	out, errb, code = runCLI(t, "user", "reset-password", "bob")
	require.Zero(t, code, errb)
	assert.Regexp(t, `^bob's new password \(shown once\): \S+\nthe account must choose its own password at the next login\n$`, out)
	out, errb, code = runCLI(t, "--json", "user", "reset-password", "bob", "--jq", ".user")
	require.Zero(t, code, errb)
	assert.Equal(t, "bob\n", out)
}
