package main

// providers_test.go — T303 (docs/operations/testing.md): the sign-in and
// the app sinks share one client per provider — the registry hands the
// same client object to both sides (the fetching and caching of the app
// credential in that one client is the client packages' own tests'), and
// the sinks are wired whatever auth mode the gateway runs.
import (
	"context"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/config"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/notify"
	"github.com/banyan-vcs/banyan/internal/rpc"
	"github.com/banyan-vcs/banyan/internal/sso"
	"github.com/banyan-vcs/banyan/internal/wecom"
)

// TestSinksWireUnderAnyAuthMode: a chat sink asks for no auth mode. A
// deployment with a webhook and nothing else — no sign-in, no account
// table, no static users, which leaves the auth switch without a branch —
// still gets its emitter and worker.
func TestSinksWireUnderAnyAuthMode(t *testing.T) {
	var cfg config.Config
	cfg.Notify.Sinks = []config.NotifySink{{Kind: config.SinkFeishuWebhook, URL: "http://127.0.0.1:1/hook"}}
	ms := meta.NewMemoryMetaStore()
	api := rpc.NewServer(ms, nil, model.SHA1)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	stop := wireProviders(ctx, &cfg, ms, api)
	require.NotNil(t, api.Notify, "the queue is wired whatever the auth mode")
	assert.Nil(t, api.SSO, "no provider configured, no sign-in")
	stop() // no card link was dialed: nothing to close, and nothing hangs
}

// TestWiredLinksStopWithTheirStop: with card actions on, the wiring dials
// the app's long link, and the stop it returns is what closes it.
func TestWiredLinksStopWithTheirStop(t *testing.T) {
	g := newGateway(t)
	var cfg config.Config
	cfg.Auth.SSO = []config.SSOProvider{{ID: "feishu", Kind: "feishu", AppID: "cli_1", AppSecret: "sec", BaseURL: g.srv.URL}}
	cfg.Notify.CardActions = true
	cfg.Notify.Sinks = []config.NotifySink{{Kind: config.SinkFeishuApp, Provider: "feishu"}}
	ms := meta.NewMemoryMetaStore()
	api := rpc.NewServer(ms, nil, model.SHA1)
	stop := wireProviders(t.Context(), &cfg, ms, api)
	require.NotNil(t, api.Notify)
	var conn *websocket.Conn
	select {
	case conn = <-g.conns:
	case <-time.After(10 * time.Second):
		t.Fatal("the long link never dialed")
	}
	stop()
	err := readToEnd(t, conn)
	assert.True(t, peerWentAway(err), "the link is still up: the stop did not close it (%v)", err)
}

func TestProviderClientsAreShared(t *testing.T) {
	var cfg config.Config
	cfg.Auth.SSO = []config.SSOProvider{
		{ID: "lark", Kind: sso.KindFeishu, AppID: "cli_1", AppSecret: "s", BaseURL: "http://127.0.0.1:1"},
		{ID: "corp", Kind: sso.KindWeCom, CorpID: "ww1", CorpSecret: "s", AgentID: 7},
	}
	cfg.Notify.Sinks = []config.NotifySink{
		{Kind: "feishu_app", Provider: "lark", ChatID: "oc_1"},
		{Kind: "wecom_app", Provider: "corp"},
		{Kind: "feishu_webhook", URL: "http://127.0.0.1:1/hook"},
		{Kind: "wecom_webhook", URL: "http://127.0.0.1:2/hook"},
	}
	ms := meta.NewMemoryMetaStore()
	clients := newProviderClients(&cfg)

	// One client per provider, by id and kind; nothing for a kind that
	// is not configured.
	if n := len(clients.feishu); n != 1 {
		t.Fatalf("%d feishu clients, want 1", n)
	}
	assert.Equal(t, "cli_1", clients.feishu["lark"].AppID)
	assert.Equal(t, "http://127.0.0.1:1", clients.feishu["lark"].Base)
	assert.Equal(t, int64(7), clients.wecom["corp"].AgentID)
	assert.Equal(t, wecom.DefaultBase, clients.wecom["corp"].Base)
	_, stray := clients.feishu["corp"]
	assert.False(t, stray, "a wecom provider has no feishu client")

	// The app sinks hold the registry's clients; a webhook's client is a
	// throwaway of its own — no credential rides in it, nothing to share.
	emitter, worker := wireNotify(&cfg, ms, clients)
	require.NotNil(t, emitter)
	require.Len(t, emitter.Sinks, 4)
	app, ok := emitter.Sinks[0].(*notify.AppSink)
	require.True(t, ok)
	assert.Same(t, clients.feishu["lark"], app.Client)
	wapp, ok := emitter.Sinks[1].(*notify.WecomAppSink)
	require.True(t, ok)
	assert.Same(t, clients.wecom["corp"], wapp.Client)
	assert.Same(t, emitter.Sinks[0], worker.Sinks[0])

	// The sign-in's connectors are the same clients: a change on the
	// registry's client shows in the provider listing.
	svc := wireSSO(&cfg, ms, clients)
	require.NotNil(t, svc)
	clients.feishu["lark"].Accounts = "http://accounts.example"
	clients.wecom["corp"].CorpID = "ww-moved"
	listing := svc.Listing()
	require.Len(t, listing, 2)
	assert.Equal(t, "http://accounts.example/open-apis/authen/v1/authorize", listing[0].AuthorizeURL)
	assert.Equal(t, "cli_1", listing[0].ClientID)
	assert.Equal(t, "ww-moved", listing[1].ClientID)
}
