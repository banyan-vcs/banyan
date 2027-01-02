// notify_test.go — T289 (docs/operations/testing.md): merge-request events
// reach the chat end to end on a SQLite plane. The handlers queue what they
// do, the worker delivers through the app bot and the group webhook,
// retries what the provider calls transient and gives up on what it refuses
// for good, and the queue is readable over the API — so an operator can
// see what became of a message. The chat side is a double.
package notify

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/feishu"
	"github.com/banyan-vcs/banyan/internal/meta"
	bnotify "github.com/banyan-vcs/banyan/internal/notify"
)

// chat is the provider's double; each receiver can be scripted to refuse.
type chat struct {
	mu     sync.Mutex
	sent   []map[string]any // the message calls' bodies
	hooks  []map[string]any // the webhook posts
	refuse map[string]int   // receive id → the code answered
}

func newChat(t *testing.T) (*chat, string) {
	t.Helper()
	c := &chat{refuse: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		switch r.URL.Path {
		case "/oauth/v3/token":
			reply(w, map[string]any{"code": 0, "access_token": "t-app", "expires_in": 7200})
		case "/open-apis/im/v1/messages":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			body["receive_id_type"] = r.URL.Query().Get("receive_id_type")
			c.sent = append(c.sent, body)
			id, _ := body["receive_id"].(string)
			if code := c.refuse[id]; code != 0 {
				reply(w, map[string]any{"code": code, "msg": fmt.Sprintf("scripted %d", code)})
				return
			}
			reply(w, map[string]any{"code": 0, "data": map[string]any{"message_id": "om_" + id}})
		case "/hook/team":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			c.hooks = append(c.hooks, body)
			reply(w, map[string]any{"code": 0})
		default:
			t.Errorf("unexpected call %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return c, srv.URL
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// delivered answers what reached one receiver, oldest first.
func (c *chat) delivered(receiver string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, m := range c.sent {
		if m["receive_id"] == receiver {
			content, _ := m["content"].(string)
			out = append(out, content)
		}
	}
	return out
}

func TestMergeRequestNotifications(t *testing.T) {
	support.NeedGit(t)
	c, base := newChat(t)
	client := feishu.New("cli_1", "sec", base)
	client.Now = func() time.Time { return time.Unix(1000, 0) } // the webhook signature's timestamp
	p := newPlane(t, []bnotify.Sink{
		&bnotify.AppSink{Provider: "feishu", ChatID: "oc_team", Client: client},
		&bnotify.WebhookSink{ID: "webhook:team", URL: base + "/hook/team", Secret: "s3", Client: client},
	})
	// alice and bob are bound through this app.
	for _, id := range []meta.Identity{
		{Provider: "feishu", ExternalID: "on_a", User: "alice", OpenID: "ou_alice", Name: "Alice", Created: 1, Updated: 1},
		{Provider: "feishu", ExternalID: "on_b", User: "bob", OpenID: "ou_bob", Name: "Bob", Created: 1, Updated: 1},
	} {
		require.NoError(t, p.ms.PutIdentity(t.Context(), id))
	}

	// The repository and two requests: alice's and carol's (carol is bound
	// to nothing). Seeded over git, opened over the API.
	p.seedRepo(t, "feat", "carols")
	require.Equal(t, http.StatusCreated, p.openRequest(t, "alice", "feat", "the fix"))
	require.Equal(t, http.StatusCreated, p.openRequest(t, "carol", "carols", "carol's work"))

	// ① Opened: the group hears each one — a card from the bot with the
	// button that opens the request, and the webhook's signed text. Nothing
	// to the authors: they did it.
	assert.Equal(t, []string{
		"mr.created feishu:feishu→oc_team pending", "mr.created webhook:team→group pending",
		"mr.created feishu:feishu→oc_team pending", "mr.created webhook:team→group pending",
	}, p.unsent(t))
	assert.Equal(t, 4, p.poll(t))
	assert.Empty(t, p.unsent(t), "all settled")
	group := c.delivered("oc_team")
	require.Len(t, group, 2)
	assert.Contains(t, group[0], `"template":"blue"`)
	assert.Contains(t, group[0], "!1 the fix")
	assert.Contains(t, group[0], "**alice** 创建了合并请求 / opened a merge request")
	assert.Contains(t, group[0], `"content":"查看 / view"`)
	assert.Contains(t, group[0], `"url":"`+p.url+"/r/proj/-/merge_requests/1\"")
	assert.Contains(t, group[1], "!2 carol's work")
	require.Len(t, c.hooks, 2)
	var text struct {
		Text string `json:"text"`
	}
	raw, _ := json.Marshal(c.hooks[0]["content"]) // the post's content is the text object itself
	require.NoError(t, json.Unmarshal(raw, &text))
	assert.Equal(t, "创建了合并请求 !1 the fix\nproj · feat → main · by alice\n"+p.url+"/r/proj/-/merge_requests/1", text.Text)
	assert.Equal(t, feishu.Sign("s3", 1000), c.hooks[0]["sign"])

	// ② A comment on alice's request reaches alice; her reply reaches bob
	// and not herself; bob's approval reaches alice.
	status, _ := p.call(t, http.MethodPost, "/api/v1/repos/proj/merge-requests/1/comments", "bob", map[string]any{"body": "looks good"})
	require.Equal(t, http.StatusCreated, status)
	status, replyID := p.call(t, http.MethodPost, "/api/v1/repos/proj/merge-requests/1/comments", "alice", map[string]any{"body": "thanks", "parent_id": 1})
	require.Equal(t, http.StatusCreated, status)
	assert.Contains(t, replyID, "id")
	status, _ = p.call(t, http.MethodPost, "/api/v1/repos/proj/merge-requests/1/approve", "bob", nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, 3, p.poll(t))
	toAlice := c.delivered("ou_alice")
	require.Len(t, toAlice, 2)
	assert.Contains(t, toAlice[0], "**bob** 评论了合并请求")
	assert.Contains(t, toAlice[0], "looks good")
	assert.Contains(t, toAlice[1], "**bob** 批准了合并请求")
	toBob := c.delivered("ou_bob")
	require.Len(t, toBob, 1)
	assert.Contains(t, toBob[0], "**alice** 回复了评论 / replied to a comment")

	// ③ carol is bound to nothing: an act on her request queues nothing,
	// and the group hears nothing of an approval.
	status, _ = p.call(t, http.MethodPost, "/api/v1/repos/proj/merge-requests/2/approve", "bob", nil)
	require.Equal(t, http.StatusOK, status)
	assert.Empty(t, p.unsent(t))

	// ④ A transient refusal waits and then goes through; a permanent one is
	// dead with the provider's code — and the listing says which.
	c.refuse["ou_alice"] = 230020
	status, _ = p.call(t, http.MethodPost, "/api/v1/repos/proj/merge-requests/1/comments", "bob", map[string]any{"body": "one more"})
	require.Equal(t, http.StatusCreated, status)
	p.poll(t)
	assert.Equal(t, []string{"mr.commented feishu:feishu→ou_alice pending"}, p.unsent(t))
	status, listing := p.call(t, http.MethodGet, "/api/v1/notify", "boss", nil)
	require.Equal(t, http.StatusOK, status)
	row := listing["notifications"].([]any)[0].(map[string]any)
	assert.Equal(t, "pending", row["status"])
	assert.EqualValues(t, 1, row["attempts"])
	assert.EqualValues(t, 1030, row["nextAttempt"])
	assert.Contains(t, row["lastError"], "230020")
	delete(c.refuse, "ou_alice")
	p.now = time.Unix(1031, 0)
	p.poll(t)
	assert.Empty(t, p.unsent(t), "sent on the retry")

	c.refuse["ou_alice"] = 230013
	status, _ = p.call(t, http.MethodPost, "/api/v1/repos/proj/merge-requests/1/approve", "bob", nil)
	require.Equal(t, http.StatusOK, status)
	p.poll(t)
	status, listing = p.call(t, http.MethodGet, "/api/v1/notify?limit=500", "boss", nil)
	require.Equal(t, http.StatusOK, status)
	dead := false
	for _, raw := range listing["notifications"].([]any) {
		if r := raw.(map[string]any); r["status"] == "dead" {
			dead = true
			assert.Equal(t, "mr.approved", r["event"])
			assert.Contains(t, r["lastError"], "230013")
		}
	}
	assert.True(t, dead, "a refused message is dead in the listing")
	status, _ = p.call(t, http.MethodGet, "/api/v1/notify", "alice", nil)
	assert.Equal(t, http.StatusForbidden, status, "the queue is the administrators'")

	// ⑤ Merged: the group again, and the author — bob merged, not alice.
	status, _ = p.call(t, http.MethodPost, "/api/v1/repos/proj/merge-requests/1/merge", "bob", nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, []string{
		"mr.approved feishu:feishu→ou_alice dead",
		"mr.merged feishu:feishu→oc_team pending",
		"mr.merged feishu:feishu→ou_alice pending",
		"mr.merged webhook:team→group pending",
	}, p.unsent(t))
	assert.Equal(t, 3, p.poll(t))

	// ⑥ A week later the settled rows are gone — and the test message still
	// finds alice.
	p.now = time.Unix(1000+8*24*3600, 0)
	p.poll(t)
	status, listing = p.call(t, http.MethodGet, "/api/v1/notify", "boss", nil)
	require.Equal(t, http.StatusOK, status)
	assert.Empty(t, listing["notifications"])
	status, body := p.call(t, http.MethodPost, "/api/v1/notify/test", "alice", nil)
	require.Equal(t, http.StatusAccepted, status)
	assert.EqualValues(t, 1, body["queued"])
	assert.Equal(t, 1, p.poll(t))
	last := c.delivered("ou_alice")
	assert.Contains(t, last[len(last)-1], "notification test")
}
