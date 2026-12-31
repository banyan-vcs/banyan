// avatar_test.go — T273 (docs/operations/testing.md): `user avatar` and
// `user avatar set` on the API lane, over an account table (T140's
// composition: alice and bob are managed accounts, boss lives in the
// config file and has no row to keep an avatar in).
package cli

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

func TestCLIAvatar(t *testing.T) {
	auth.BcryptCost = bcrypt.MinCost // CI runner CPU: hashing at MinCost
	t.Cleanup(func() { auth.BcryptCost = bcrypt.DefaultCost })

	ms := meta.NewMemoryMetaStore()
	static := &auth.StaticPolicy{Users: map[string]string{"boss": "pw"}, Admins: []string{"boss"}}
	static.UserSource = ms // managed accounts answer before the config table
	policy := &auth.TokenPolicy{Inner: static, Tokens: ms}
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
	for _, name := range []string{"alice", "bob"} {
		hash, err := auth.HashPassword(name + "'s password")
		require.NoError(t, err)
		require.NoError(t, ms.PutUser(t.Context(), meta.User{Name: name, Password: hash, CreatedAt: 1}))
	}
	t.Setenv("BANYAN_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("BANYAN_HOME", t.TempDir())
	t.Setenv("BANYAN_SERVER", hs.URL)
	// as is one account on the API lane: its password as the credential.
	as := func(name, password string) { t.Setenv("BANYAN_USER", name); t.Setenv("BANYAN_TOKEN", password) }
	as("alice", "alice's password")

	// Nobody has one yet; the line is the name and an empty URL. Without
	// a name it is the caller's own, looked up without a second answer
	// under --json.
	stdout, stderr, code := runCLI(t, "user", "avatar", "alice")
	require.Zero(t, code, stderr)
	assert.Equal(t, "alice\t\n", stdout)
	stdout, stderr, code = runCLI(t, "user", "avatar", "bob")
	require.Zero(t, code, stderr)
	assert.Equal(t, "bob\t\n", stdout)

	// Set, read back under both forms.
	stdout, stderr, code = runCLI(t, "user", "avatar", "set", "https://example.com/alice.png")
	require.Zero(t, code, stderr)
	assert.Equal(t, "alice's avatar set\n", stdout)
	stdout, stderr, code = runCLI(t, "user", "avatar")
	require.Zero(t, code, stderr)
	assert.Equal(t, "alice\thttps://example.com/alice.png\n", stdout)
	stdout, stderr, code = runCLI(t, "user", "avatar", "--json")
	require.Zero(t, code, stderr)
	assert.JSONEq(t, `{"user":"alice","avatarUrl":"https://example.com/alice.png"}`, stdout)

	// A data: URL is long; - takes it from stdin, with the newline a
	// here-document leaves.
	r, w, err := os.Pipe()
	require.NoError(t, err)
	const data = "data:image/png;base64,iVBORw0KGgo="
	_, err = w.WriteString(data + "\n")
	require.NoError(t, err)
	require.NoError(t, w.Close())
	oldStdin := os.Stdin
	os.Stdin = r
	stdout, stderr, code = runCLI(t, "user", "avatar", "set", "-")
	os.Stdin = oldStdin
	require.Zero(t, code, stderr)
	stdout, stderr, code = runCLI(t, "user", "avatar", "bob")
	require.Zero(t, code, stderr)
	assert.Equal(t, "bob\t\n", stdout, "bob's is his own")
	stdout, stderr, code = runCLI(t, "user", "avatar", "alice")
	require.Zero(t, code, stderr)
	assert.Equal(t, "alice\t"+data+"\n", stdout)

	// Judged here: the wrong scheme, and too long.
	_, stderr, code = runCLI(t, "user", "avatar", "set", "http://example.com/plain.png")
	assert.Equal(t, 2, code)
	assert.Contains(t, stderr, "data:image/ or https://")
	_, stderr, code = runCLI(t, "user", "avatar", "set", "https://example.com/"+strings.Repeat("a", 4000))
	assert.Equal(t, 2, code)
	assert.Contains(t, stderr, "4000 at most")

	// Without a URL, back to the default.
	stdout, stderr, code = runCLI(t, "user", "avatar", "set")
	require.Zero(t, code, stderr)
	assert.Equal(t, "cleared alice's avatar\n", stdout)
	stdout, stderr, code = runCLI(t, "user", "avatar", "alice")
	require.Zero(t, code, stderr)
	assert.Equal(t, "alice\t\n", stdout)

	// A config-file account has no row: both directions answer 404.
	as("boss", "pw")
	_, stderr, code = runCLI(t, "user", "avatar", "set", "https://example.com/boss.png")
	assert.Equal(t, 2, code)
	assert.Contains(t, stderr, "NOT_FOUND")
	_, stderr, code = runCLI(t, "user", "avatar", "boss")
	assert.Equal(t, 2, code)
	assert.Contains(t, stderr, "NOT_FOUND")
}
