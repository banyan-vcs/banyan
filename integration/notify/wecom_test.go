// wecom_test.go — T299 (docs/operations/testing.md): merge-request events
// reach WeCom end to end on a SQLite plane — the group through its bot's
// webhook, each person through the application's card, with the queue's
// retry and give-up on the provider's own codes. The WeCom side is a double.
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
	"github.com/banyan-vcs/banyan/internal/meta"
	bnotify "github.com/banyan-vcs/banyan/internal/notify"
	"github.com/banyan-vcs/banyan/internal/wecom"
)

// wecomChat is WeCom's double; each receiver can be scripted to refuse.
type wecomChat struct {
	mu     sync.Mutex
	sent   []map[string]any // the message/send bodies
	hooks  []map[string]any // the webhook posts
	refuse map[string]int   // receiver → the errcode answered
}

func newWecomChat(t *testing.T) (*wecomChat, string) {
	t.Helper()
	c := &wecomChat{refuse: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			reply(w, map[string]any{"errcode": 0, "errmsg": "ok", "access_token": "t-app", "expires_in": 7200})
		case "/cgi-bin/message/send":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			c.sent = append(c.sent, body)
			to, _ := body["touser"].(string)
			if code := c.refuse[to]; code != 0 {
				reply(w, map[string]any{"errcode": code, "errmsg": fmt.Sprintf("scripted %d", code)})
				return
			}
			reply(w, map[string]any{"errcode": 0, "errmsg": "ok", "msgid": "m_" + to, "response_code": "rc_" + to})
		case "/hook/team":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			c.hooks = append(c.hooks, body)
			reply(w, map[string]any{"errcode": 0, "errmsg": "ok"})
		default:
			t.Errorf("unexpected call %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return c, srv.URL
}

// delivered answers the cards that reached one receiver, oldest first.
func (c *wecomChat) delivered(receiver string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, m := range c.sent {
		if m["touser"] == receiver {
			raw, _ := json.Marshal(m["template_card"])
			out = append(out, string(raw))
		}
	}
	return out
}

func TestWeComNotifications(t *testing.T) {
	support.NeedGit(t)
	c, base := newWecomChat(t)
	client := wecom.New("ww1", "sec", 1000002, base)
	p := newPlane(t, []bnotify.Sink{
		&bnotify.WecomAppSink{Provider: "wecom", Client: client},
		&bnotify.WecomWebhookSink{ID: "webhook:team", URL: base + "/hook/team", Client: client},
	})
	// alice is bound through WeCom, by her userid; bob is not bound at all.
	require.NoError(t, p.ms.PutIdentity(t.Context(),
		meta.Identity{Provider: "wecom", ExternalID: "zhangsan", User: "alice", OpenID: "zhangsan", Name: "Alice", Created: 1, Updated: 1}))
	p.seedRepo(t, "feat")
	require.Equal(t, http.StatusCreated, p.openRequest(t, "alice", "feat", "the fix"))

	// ① Opened: the group hears through the bot — a markdown with the
	// links to view and to approve the request; nothing to the author.
	assert.Equal(t, []string{"mr.created webhook:team→group pending"}, p.unsent(t))
	assert.Equal(t, 1, p.poll(t))
	require.Len(t, c.hooks, 1)
	assert.Equal(t, "markdown", c.hooks[0]["msgtype"])
	md := c.hooks[0]["markdown"].(map[string]any)["content"].(string)
	assert.Contains(t, md, "**!1 the fix**")
	assert.Contains(t, md, "alice 创建了合并请求")
	assert.Contains(t, md, "[查看 / view]("+p.url+"/r/proj/-/merge_requests/1)")
	assert.Contains(t, md, "[批准 / approve]("+p.url+"/r/proj/-/merge_requests/1?approve=1)")

	// ② A comment by bob reaches alice as the application's card, named
	// after its row; bob is bound to nothing, so his own request hears
	// nothing of her answer.
	status, _ := p.call(t, http.MethodPost, "/api/v1/repos/proj/merge-requests/1/comments", "bob", map[string]any{"body": "looks good"})
	require.Equal(t, http.StatusCreated, status)
	status, _ = p.call(t, http.MethodPost, "/api/v1/repos/proj/merge-requests/1/comments", "alice", map[string]any{"body": "thanks", "parent_id": 1})
	require.Equal(t, http.StatusCreated, status)
	assert.Equal(t, []string{"mr.commented wecom:wecom→zhangsan pending"}, p.unsent(t))
	assert.Equal(t, 1, p.poll(t))
	toAlice := c.delivered("zhangsan")
	require.Len(t, toAlice, 1)
	assert.Contains(t, toAlice[0], `"card_type":"button_interaction"`)
	assert.Contains(t, toAlice[0], `"title":"!1 the fix"`)
	assert.Contains(t, toAlice[0], `"desc":"bob 评论了合并请求"`)
	assert.Contains(t, toAlice[0], "looks good")
	assert.Contains(t, toAlice[0], `"task_id":"00000002"`)

	// ③ The provider's rate limit waits and then goes through; a receiver
	// the provider refuses for good is dead, with the code in the listing.
	c.refuse["zhangsan"] = 45009
	status, _ = p.call(t, http.MethodPost, "/api/v1/repos/proj/merge-requests/1/approve", "bob", nil)
	require.Equal(t, http.StatusOK, status)
	p.poll(t)
	status, listing := p.call(t, http.MethodGet, "/api/v1/notify", "boss", nil)
	require.Equal(t, http.StatusOK, status)
	row := listing["notifications"].([]any)[0].(map[string]any)
	assert.Equal(t, "pending", row["status"])
	assert.Contains(t, row["lastError"], "45009")
	delete(c.refuse, "zhangsan")
	p.now = time.Unix(1031, 0)
	p.poll(t)
	assert.Empty(t, p.unsent(t), "sent on the retry")

	c.refuse["zhangsan"] = 81013
	status, _ = p.call(t, http.MethodPost, "/api/v1/repos/proj/merge-requests/1/comments", "bob", map[string]any{"body": "one more"})
	require.Equal(t, http.StatusCreated, status)
	p.poll(t)
	assert.Equal(t, []string{"mr.commented wecom:wecom→zhangsan dead"}, p.unsent(t))

	// ④ Merged by bob: the group again, and the author.
	delete(c.refuse, "zhangsan")
	status, _ = p.call(t, http.MethodPost, "/api/v1/repos/proj/merge-requests/1/merge", "bob", nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, 2, p.poll(t))
	require.Len(t, c.hooks, 2)
	assert.Contains(t, c.hooks[1]["markdown"].(map[string]any)["content"], "bob 合并了合并请求")
	last := c.delivered("zhangsan")
	assert.Contains(t, last[len(last)-1], "bob 合并了合并请求")

	// ⑤ The test message still finds alice.
	status, body := p.call(t, http.MethodPost, "/api/v1/notify/test", "alice", nil)
	require.Equal(t, http.StatusAccepted, status)
	assert.EqualValues(t, 1, body["queued"])
	assert.Equal(t, 1, p.poll(t))
	last = c.delivered("zhangsan")
	assert.Contains(t, last[len(last)-1], "notification test")
}
