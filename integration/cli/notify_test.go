// notify_test.go — T290, T301 (docs/operations/testing.md): `notify
// test|ls|requeue` on the API lane, over a queue with one app sink. The
// test message counts what it queued — delivery is the server's worker,
// which does not run here — and the queue is the administrators' to read
// and to resend.
package cli

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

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

// notifyStack is a server with a queue, one app sink pointing nowhere, and
// alice bound to it; the CLI speaks as alice. Rows are numbered row-1, row-2…
func notifyStack(t *testing.T) (*meta.MemoryMetaStore, *httptest.Server) {
	t.Helper()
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
	return ms, hs
}

// asBoss makes the CLI speak as the administrator.
func asBoss(t *testing.T) {
	t.Helper()
	t.Setenv("BANYAN_USER", "boss")
	t.Setenv("BANYAN_TOKEN", "pw")
}

// killRow settles a row as the worker would after giving up.
func killRow(t *testing.T, ms *meta.MemoryMetaStore, id string) {
	t.Helper()
	require.NoError(t, ms.FinishOutbox(t.Context(), id, meta.OutboxResult{Status: meta.OutboxDead, Error: "230013", At: 1}))
}

func TestCLINotify(t *testing.T) {
	_, _ = notifyStack(t)

	// The family without a subcommand is a usage error.
	_, errb, code := runCLI(t, "notify")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "notify: want test | requeue | ls")

	// test: one message queued to the caller's binding; --json is the
	// server's answer.
	out, errb, code := runCLI(t, "notify", "test")
	require.Zero(t, code, errb)
	assert.Equal(t, "queued 1 — the worker delivers it; `banyan notify ls` says how it went\n", out)
	out, errb, code = runCLI(t, "notify", "test", "--json")
	require.Zero(t, code, errb)
	assert.JSONEq(t, `{"queued":1}`, out)
	// boss is bound to nothing: the answer says so, and how to fix it.
	asBoss(t)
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

// TestCLINotifyRequeue: dead rows go back on the administrator's call —
// by id, or every dead row with --all — and nothing else moves.
func TestCLINotifyRequeue(t *testing.T) {
	ms, _ := notifyStack(t)
	for range 2 {
		_, errb, code := runCLI(t, "notify", "test")
		require.Zero(t, code, errb)
	}
	killRow(t, ms, "row-1")

	// Neither ids nor --all is a usage error; so is both at once.
	_, errb, code := runCLI(t, "notify", "requeue")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "notify requeue: give the rows by id")
	_, errb, code = runCLI(t, "notify", "requeue", "--all", "row-1")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "not both")

	// Not the administrator's to do: the row stays dead.
	_, errb, code = runCLI(t, "notify", "requeue", "row-1")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "error: FORBIDDEN")
	if got := rowOf(t, ms, "row-1"); got.Status != meta.OutboxDead {
		t.Fatalf("row-1 is %s after a non-administrator's call, want dead", got.Status)
	}

	// The administrator names it: back to pending, due at once, its count
	// and its reason cleared — the day the worker gives a row starts over.
	before := time.Now().Unix()
	asBoss(t)
	out, errb, code := runCLI(t, "notify", "requeue", "row-1")
	require.Zero(t, code, errb)
	assert.Equal(t, "requeued 1 — due at once; `banyan notify ls` says how it goes\n", out)
	if r := rowOf(t, ms, "row-1"); r.Status != meta.OutboxPending || r.Attempts != 0 || r.LastError != "" || r.Created < before {
		t.Errorf("row-1 after the requeue = %+v; want a clean row due at once", r)
	}

	// A row that is not dead is not touched, and the count says so.
	out, errb, code = runCLI(t, "notify", "requeue", "row-1", "row-2")
	require.Zero(t, code, errb)
	assert.Equal(t, "requeued 0: none of these rows is dead\n", out)
	out, errb, code = runCLI(t, "notify", "requeue", "--all")
	require.Zero(t, code, errb)
	assert.Equal(t, "nothing is dead\n", out)

	// Naming one of two dead rows leaves the other; --all takes every dead
	// row; --json is the server's answer.
	killRow(t, ms, "row-1")
	killRow(t, ms, "row-2")
	out, errb, code = runCLI(t, "notify", "requeue", "row-1")
	require.Zero(t, code, errb)
	assert.Equal(t, "requeued 1 — due at once; `banyan notify ls` says how it goes\n", out)
	if got := rowOf(t, ms, "row-2"); got.Status != meta.OutboxDead {
		t.Errorf("row-2 is %s after row-1 was named, want dead", got.Status)
	}
	out, errb, code = runCLI(t, "notify", "requeue", "--all")
	require.Zero(t, code, errb)
	assert.Equal(t, "requeued 1 — due at once; `banyan notify ls` says how it goes\n", out)
	killRow(t, ms, "row-1")
	out, errb, code = runCLI(t, "notify", "requeue", "row-1", "--json")
	require.Zero(t, code, errb)
	assert.JSONEq(t, `{"requeued":1}`, out)
}

// rowOf reads one row back off the plane.
func rowOf(t *testing.T, ms *meta.MemoryMetaStore, id string) meta.OutboxItem {
	t.Helper()
	rows, err := ms.RecentOutbox(t.Context(), 100)
	require.NoError(t, err)
	for _, r := range rows {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("row %s is gone", id)
	return meta.OutboxItem{}
}
