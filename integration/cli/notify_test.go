// notify_test.go — T290 (docs/operations/testing.md): `notify test|ls` on
// the API lane, over a queue with one app sink. The test message counts
// what it queued — delivery is the server's worker, which does not run
// here — and the listing is the administrators'.
package cli

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/feishu"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	bnotify "github.com/banyan-vcs/banyan/internal/notify"
	"github.com/banyan-vcs/banyan/internal/storage"
)

func TestCLINotify(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	policy := &auth.TokenPolicy{Inner: &auth.StaticPolicy{
		Users:  map[string]string{"alice": "pw", "boss": "pw"},
		Admins: []string{"boss"},
	}, Tokens: ms}
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(support.TempDirQuiet(t)), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	gw := gitwire.NewServer(ms, objects, model.SHA1)
	gw.Auth = policy
	srv := support.NewAPI(ms, objects)
	srv.Auth = policy
	n := 0
	srv.Notify = &bnotify.Emitter{Outbox: ms, MergeRequests: ms, Identities: ms, WebURL: "http://console.example",
		Sinks: []bnotify.Sink{&bnotify.AppSink{Provider: "feishu", ChatID: "oc_team", Client: feishu.New("cli_1", "sec", "http://127.0.0.1:9")}},
		NewID: func() string {
			n++
			return "row-" + string(rune('0'+n))
		}}
	require.NoError(t, ms.PutIdentity(t.Context(), meta.Identity{Provider: "feishu", ExternalID: "on_a", User: "alice", OpenID: "ou_alice", Name: "Alice", Created: 1, Updated: 1}))
	mux := http.NewServeMux()
	gw.Register(mux)
	srv.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	t.Setenv("BANYAN_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("BANYAN_HOME", t.TempDir())
	t.Setenv("BANYAN_SERVER", hs.URL)
	t.Setenv("BANYAN_USER", "alice")
	t.Setenv("BANYAN_TOKEN", "pw")

	// The family without a subcommand is a usage error.
	_, errb, code := runCLI(t, "notify")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "notify: want test | ls")

	// test: one message queued to the caller's binding; --json is the
	// server's answer.
	out, errb, code := runCLI(t, "notify", "test")
	require.Zero(t, code, errb)
	assert.Equal(t, "queued 1 — the worker delivers it; `banyan notify ls` says how it went\n", out)
	out, errb, code = runCLI(t, "notify", "test", "--json")
	require.Zero(t, code, errb)
	assert.JSONEq(t, `{"queued":1}`, out)
	// boss is bound to nothing: the answer says so, and how to fix it.
	t.Setenv("BANYAN_USER", "boss")
	t.Setenv("BANYAN_TOKEN", "pw")
	out, errb, code = runCLI(t, "notify", "test")
	require.Zero(t, code, errb)
	assert.Equal(t, "queued 0: your account is bound to none of the configured apps (or none is configured) — `banyan user sso link <provider>` first\n", out)

	// ls: the administrator reads the queue — two rows, newest first; the
	// page is bounded; --jq picks a field.
	out, errb, code = runCLI(t, "notify", "ls")
	require.Zero(t, code, errb)
	assert.Equal(t, "row-2\ttest\tfeishu:feishu\tou_alice\tpending\nrow-1\ttest\tfeishu:feishu\tou_alice\tpending\n", out)
	out, _, code = runCLI(t, "notify", "ls", "--limit", "1")
	require.Zero(t, code)
	assert.Equal(t, "row-2\ttest\tfeishu:feishu\tou_alice\tpending\n", out)
	out, _, code = runCLI(t, "notify", "ls", "--json", "--jq", ".notifications[0].id")
	require.Zero(t, code)
	assert.Equal(t, "row-2\n", out)
	_, errb, code = runCLI(t, "notify", "ls", "--limit", "0")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "error: INVALID_ARG")

	// A non-administrator cannot read the queue.
	t.Setenv("BANYAN_USER", "alice")
	t.Setenv("BANYAN_TOKEN", "pw")
	_, errb, code = runCLI(t, "notify", "ls")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "error: FORBIDDEN")
}
