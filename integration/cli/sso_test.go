// sso_test.go — T286 (docs/operations/testing.md): `user sso ls|link|unlink`
// on the API lane, over an account table with one Feishu provider wired —
// to a stub the commands never reach, binding being a browser round trip.
package cli

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/feishu"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/sso"
	"github.com/banyan-vcs/banyan/internal/storage"
	"github.com/banyan-vcs/banyan/internal/wecom"
)

func TestCLIUserSSO(t *testing.T) {
	auth.BcryptCost = bcrypt.MinCost // CI runner CPU: hashing at MinCost
	t.Cleanup(func() { auth.BcryptCost = bcrypt.DefaultCost })

	ms := meta.NewMemoryMetaStore()
	static := &auth.StaticPolicy{Users: map[string]string{"boss": "pw"}, Admins: []string{"boss"}}
	static.UserSource = ms
	policy := &auth.TokenPolicy{Inner: static, Tokens: ms}
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(support.TempDirQuiet(t)), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	gw := gitwire.NewServer(ms, objects, model.SHA1)
	gw.Auth = policy
	srv := support.NewAPI(ms, objects)
	srv.Auth = policy
	srv.WebURL = "http://console.example"
	srv.SSO = &sso.Service{
		Providers: []sso.Provider{
			{ID: "feishu", Kind: sso.KindFeishu, Label: "飞书登录", Conn: sso.Feishu(feishu.New("cli_1", "sec", "http://127.0.0.1:9"))},
			{ID: "wecom", Kind: sso.KindWeCom, Label: "企业微信登录", Conn: sso.WeCom(wecom.New("ww1", "sec", 7, "http://127.0.0.1:9"))},
		},
		Identities: ms, Users: ms, Tokens: ms,
	}
	mux := http.NewServeMux()
	gw.Register(mux)
	srv.Register(mux)
	// whoamiDown makes whoami answer 500 while it is on: the listing reads
	// the caller's bindings from there.
	var whoamiDown atomic.Bool
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if whoamiDown.Load() && r.URL.Path == "/api/v1/auth/whoami" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":"INTERNAL","message":"the binding table is away"}}`))
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(hs.Close)
	hash, err := auth.HashPassword("alice's password")
	require.NoError(t, err)
	require.NoError(t, ms.PutUser(t.Context(), meta.User{Name: "alice", Password: hash, CreatedAt: 1}))
	t.Setenv("BANYAN_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("BANYAN_HOME", t.TempDir())
	t.Setenv("BANYAN_SERVER", hs.URL)
	t.Setenv("BANYAN_USER", "alice")
	t.Setenv("BANYAN_TOKEN", "alice's password")

	// ls: one line per provider; unbound is a dash, bound is the name the
	// provider has for the caller there (read from whoami). A provider's
	// kind is no concern of the command: it prints what the server lists.
	stdout, stderr, code := runCLI(t, "user", "sso", "ls")
	require.Zero(t, code, stderr)
	assert.Equal(t, "feishu\tfeishu\t飞书登录\t-\nwecom\twecom\t企业微信登录\t-\n", stdout)
	require.NoError(t, ms.PutIdentity(t.Context(), meta.Identity{Provider: "feishu", ExternalID: "on_1", User: "alice", Name: "张三", Created: 1, Updated: 1}))
	stdout, stderr, code = runCLI(t, "user", "sso", "ls")
	require.Zero(t, code, stderr)
	assert.Equal(t, "feishu\tfeishu\t飞书登录\t张三\nwecom\twecom\t企业微信登录\t-\n", stdout)
	// --json is the listing exactly as the server sent it.
	stdout, stderr, code = runCLI(t, "user", "sso", "ls", "--json")
	require.Zero(t, code, stderr)
	assert.JSONEq(t, `{"providers":[{"id":"feishu","kind":"feishu","label":"飞书登录","authorizeUrl":"http://127.0.0.1:9/open-apis/authen/v1/authorize","clientId":"cli_1","agentId":"","scopes":"","autoRegister":false},{"id":"wecom","kind":"wecom","label":"企业微信登录","authorizeUrl":"https://login.work.weixin.qq.com/wwlogin/sso/login","clientId":"ww1","agentId":"7","scopes":"","autoRegister":false}]}`, stdout)
	// A whoami that fails is the command's error — never a column of
	// dashes for somebody bound.
	whoamiDown.Store(true)
	stdout, stderr, code = runCLI(t, "user", "sso", "ls")
	whoamiDown.Store(false)
	assert.Equal(t, 2, code)
	assert.Contains(t, stderr, "INTERNAL")
	assert.NotContains(t, stdout, "\t-\n")

	// link names the console's page for the advertised console; a provider
	// nobody configured is a usage error that says which ones are.
	stdout, stderr, code = runCLI(t, "user", "sso", "link", "feishu")
	require.Zero(t, code, stderr)
	assert.Equal(t, "open in a browser signed in as alice — it binds 飞书登录 to that account:\n  http://console.example/api/auth/feishu/link\n", stdout)
	stdout, stderr, code = runCLI(t, "user", "sso", "link", "wecom")
	require.Zero(t, code, stderr)
	assert.Equal(t, "open in a browser signed in as alice — it binds 企业微信登录 to that account:\n  http://console.example/api/auth/wecom/link\n", stdout)
	stdout, stderr, code = runCLI(t, "user", "sso", "link", "feishu", "--json")
	require.Zero(t, code, stderr)
	assert.JSONEq(t, `{"provider":"feishu","url":"http://console.example/api/auth/feishu/link"}`, stdout)
	_, stderr, code = runCLI(t, "user", "sso", "link", "lark")
	assert.Equal(t, 2, code)
	assert.Contains(t, stderr, `no identity provider "lark" (configured: feishu, wecom)`)
	// Without an advertised console the page sits on the server itself.
	srv.WebURL = ""
	stdout, stderr, code = runCLI(t, "user", "sso", "link", "feishu")
	require.Zero(t, code, stderr)
	assert.Contains(t, stdout, hs.URL+"/api/auth/feishu/link")

	// unlink drops the binding; what is not bound is not found (exit 2).
	stdout, stderr, code = runCLI(t, "user", "sso", "unlink", "feishu")
	require.Zero(t, code, stderr)
	assert.Equal(t, "unlinked feishu\n", stdout)
	stdout, stderr, code = runCLI(t, "user", "sso", "ls")
	require.Zero(t, code, stderr)
	assert.Equal(t, "feishu\tfeishu\t飞书登录\t-\nwecom\twecom\t企业微信登录\t-\n", stdout)
	_, stderr, code = runCLI(t, "user", "sso", "unlink", "feishu")
	assert.Equal(t, 2, code)
	assert.Contains(t, stderr, "NOT_FOUND")
	require.NoError(t, ms.PutIdentity(t.Context(), meta.Identity{Provider: "feishu", ExternalID: "on_1", User: "alice", Name: "张三", Created: 1, Updated: 1}))
	stdout, stderr, code = runCLI(t, "user", "sso", "unlink", "feishu", "--json")
	require.Zero(t, code, stderr)
	assert.JSONEq(t, `{"unlinked":true}`, stdout)
}
