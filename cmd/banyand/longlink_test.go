package main

// longlink_test.go — T292 (docs/operations/testing.md): the long connection
// end to end against a double of the provider's side. It hands out its own
// websocket address, takes the dial, pushes a card's click down the socket
// and reads the toast that comes back; when the socket drops, the client
// dials again and the next click is answered the same. The click's own
// work — the gate and the approval — is the API server's, tested in
// internal/rpc; here an approver stands in and notes the call.
import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/config"
	"github.com/banyan-vcs/banyan/internal/meta"
)

// gateway doubles the provider: the bootstrap that hands out the socket
// address, and the socket itself.
type gateway struct {
	srv    *httptest.Server
	conns  chan *websocket.Conn
	booted atomic.Int32
}

func newGateway(t *testing.T) *gateway {
	t.Helper()
	g := &gateway{conns: make(chan *websocket.Conn, 8)}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux := http.NewServeMux()
	mux.HandleFunc("/callback/ws/endpoint", func(w http.ResponseWriter, r *http.Request) {
		g.booted.Add(1)
		var boot struct {
			AppID     string
			AppSecret string
		}
		_ = json.NewDecoder(r.Body).Decode(&boot)
		if boot.AppID != "cli_1" || boot.AppSecret != "sec" {
			_, _ = w.Write([]byte(`{"code":20002,"msg":"invalid app"}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{"URL":"` + "ws" + strings.TrimPrefix(g.srv.URL, "http") + `/callback","ClientConfig":{"ReconnectCount":-1,"ReconnectInterval":1,"PingInterval":3600}}}`))
	})
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		g.conns <- conn
	})
	g.srv = httptest.NewServer(mux)
	t.Cleanup(g.srv.Close)
	return g
}

// click pushes one card action down the socket and answers the toast.
func click(t *testing.T, conn *websocket.Conn, openID string, value map[string]any) (kind, text string) {
	t.Helper()
	event := map[string]any{
		"schema": "2.0",
		"header": map[string]any{"event_id": "e1", "event_type": "card.action.trigger", "create_time": "1700000000000", "tenant_key": "tk", "app_id": "cli_1"},
		"event": map[string]any{
			"operator": map[string]any{"open_id": openID, "tenant_key": "tk"},
			"token":    "card-token",
			"action":   map[string]any{"tag": "button", "value": value},
			"host":     "im_message",
			"context":  map[string]any{"open_message_id": "om_1", "open_chat_id": "oc_team"},
		},
	}
	payload, _ := json.Marshal(event)
	frame := larkws.Frame{SeqID: 1, LogID: 1, Method: 1, Payload: payload, Headers: larkws.Headers{
		{Key: larkws.HeaderType, Value: "event"}, {Key: larkws.HeaderMessageID, Value: "m1"},
		{Key: larkws.HeaderSum, Value: "1"}, {Key: larkws.HeaderSeq, Value: "0"}, {Key: larkws.HeaderTraceID, Value: "t1"},
	}}
	raw, err := frame.Marshal()
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, raw))
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	// The client's own ping may come first: read until the answer, a data
	// frame, arrives.
	var reply larkws.Frame
	for {
		_, answer, err := conn.ReadMessage()
		require.NoError(t, err)
		require.NoError(t, reply.Unmarshal(answer))
		if reply.Method == int32(larkws.FrameTypeData) {
			break
		}
	}
	var resp struct {
		Code int    `json:"code"`
		Data []byte `json:"data"`
	}
	require.NoError(t, json.Unmarshal(reply.Payload, &resp), "%s", reply.Payload)
	require.Equal(t, http.StatusOK, resp.Code)
	var toast struct {
		Toast struct {
			Type    string `json:"type"`
			Content string `json:"content"`
		} `json:"toast"`
	}
	require.NoError(t, json.Unmarshal(resp.Data, &toast), "%s", resp.Data)
	return toast.Toast.Type, toast.Toast.Content
}

// readToEnd drains the socket until the provider's side sees it go. The
// client's own frames come first; a link left standing runs into the
// deadline instead.
func readToEnd(t *testing.T, conn *websocket.Conn) error {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return err
		}
	}
}

// peerWentAway says the socket ended on the client's going — a close read
// off the wire — and not on the deadline a link left standing runs into.
func peerWentAway(err error) bool {
	var ce *websocket.CloseError
	return errors.As(err, &ce)
}

// notingApprover stands in for the API server.
type notingApprover struct{ calls []string }

func (a *notingApprover) CardApprove(_ context.Context, user, repo string, iid int64) error {
	a.calls = append(a.calls, user+" "+repo+"!"+jsonInt(iid))
	return nil
}

func jsonInt(n int64) string {
	raw, _ := json.Marshal(n)
	return string(raw)
}

func TestLongLinkCarriesCardActions(t *testing.T) {
	g := newGateway(t)
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.PutIdentity(t.Context(), meta.Identity{Provider: "feishu", ExternalID: "on_b", User: "bob", OpenID: "ou_bob", Name: "Bob", Created: 1, Updated: 1}))
	cfg := &config.Config{}
	cfg.Auth.SSO = []config.SSOProvider{{ID: "feishu", Kind: "feishu", AppID: "cli_1", AppSecret: "sec", BaseURL: g.srv.URL}}
	cfg.Notify.CardActions = true
	cfg.Notify.Sinks = []config.NotifySink{{Kind: config.SinkFeishuApp, Provider: "feishu"}}
	approver := &notingApprover{}

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	links := startCardLinks(ctx, cfg, ms, approver)
	require.NotNil(t, links)
	require.Len(t, links.clients, 1)

	// Up: the bootstrap carried the app's credentials, and the dial landed.
	var conn *websocket.Conn
	select {
	case conn = <-g.conns:
	case <-time.After(10 * time.Second):
		t.Fatal("the long link never dialed")
	}
	assert.EqualValues(t, 1, g.booted.Load())

	// A click by a bound account: approved, and the toast says so.
	kind, text := click(t, conn, "ou_bob", map[string]any{"v": 1, "a": "approve", "repo": "proj", "iid": 1})
	assert.Equal(t, "success", kind)
	assert.Equal(t, "已批准 proj!1 / approved proj!1", text)
	assert.Equal(t, []string{"bob proj!1"}, approver.calls)

	// A click by somebody bound to nothing, and a value banyan does not
	// know: toasts, no call, the link still up.
	kind, text = click(t, conn, "ou_nobody", map[string]any{"v": 1, "a": "approve", "repo": "proj", "iid": 1})
	assert.Equal(t, "error", kind)
	assert.Contains(t, text, "banyan user sso link feishu")
	kind, _ = click(t, conn, "ou_bob", map[string]any{"v": 1, "a": "merge", "repo": "proj", "iid": 1})
	assert.Equal(t, "error", kind)
	assert.Len(t, approver.calls, 1)

	// The socket drops: the client dials again, and the next click is
	// answered as if nothing happened.
	_ = conn.Close()
	select {
	case conn = <-g.conns:
	case <-time.After(15 * time.Second):
		t.Fatal("the long link did not come back")
	}
	kind, _ = click(t, conn, "ou_bob", map[string]any{"v": 1, "a": "approve", "repo": "proj", "iid": 2})
	assert.Equal(t, "success", kind)
	assert.Equal(t, []string{"bob proj!1", "bob proj!2"}, approver.calls)

	// Closing waits for the run to end — which the provider's side sees
	// as the socket going.
	done := make(chan struct{})
	go func() {
		links.close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("close did not return")
	}
	err := readToEnd(t, conn)
	assert.True(t, peerWentAway(err), "the socket is still up after close: %v", err)
}

// TestLongLinksStayOffWithoutCardActions: nothing dials unless card actions
// are on; with them on, one link per app — however many sinks post as it,
// and none for a webhook.
func TestLongLinksStayOffWithoutCardActions(t *testing.T) {
	g := newGateway(t)
	cfg := &config.Config{}
	cfg.Auth.SSO = []config.SSOProvider{{ID: "feishu", Kind: "feishu", AppID: "cli_1", AppSecret: "sec", BaseURL: g.srv.URL}}
	cfg.Notify.Sinks = []config.NotifySink{
		{Kind: config.SinkFeishuApp, Provider: "feishu"},
		{Kind: config.SinkFeishuApp, Provider: "feishu", ChatID: "oc_group"},
		{Kind: config.SinkFeishuWebhook, URL: "https://chat.example.invalid/hook"},
	}
	assert.Nil(t, startCardLinks(t.Context(), cfg, meta.NewMemoryMetaStore(), &notingApprover{}))
	cfg.Notify.CardActions = true
	links := startCardLinks(t.Context(), cfg, meta.NewMemoryMetaStore(), &notingApprover{})
	require.NotNil(t, links)
	assert.Len(t, links.clients, 1, "one link per app, however many sinks post as it; none for a webhook")

	// The link comes up, then close ends it: the provider's side sees the
	// socket go. close on no links at all is a no-op.
	var conn *websocket.Conn
	select {
	case conn = <-g.conns:
	case <-time.After(10 * time.Second):
		t.Fatal("the long link never dialed")
	}
	assert.EqualValues(t, 1, g.booted.Load())
	links.close()
	err := readToEnd(t, conn)
	assert.True(t, peerWentAway(err), "the link is still up after close: %v", err)
	var nilLinks *cardLinks
	nilLinks.close()
}
