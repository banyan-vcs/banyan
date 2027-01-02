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
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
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

	// The plane, the front-ends, the queue, and the clock the worker and
	// the purge read. Ids count up, so the listing's order is the queue's.
	ms, err := meta.NewSQLiteMetaStore(filepath.Join(support.TempDirQuiet(t), "meta.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ms.Close() })
	policy := &auth.TokenPolicy{Inner: &auth.StaticPolicy{
		Users:  map[string]string{"alice": "pw", "bob": "pw", "carol": "pw", "boss": "pw"},
		Admins: []string{"boss"},
	}, Tokens: ms}
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(support.TempDirQuiet(t)), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	gw := gitwire.NewServer(ms, objects, model.SHA1)
	gw.Auth = policy
	api := support.NewAPI(ms, objects)
	api.Auth = policy
	client := feishu.New("cli_1", "sec", base)
	client.Now = func() time.Time { return time.Unix(1000, 0) } // the webhook signature's timestamp
	sinks := []bnotify.Sink{
		&bnotify.AppSink{Provider: "feishu", ChatID: "oc_team", Client: client},
		&bnotify.WebhookSink{ID: "webhook:team", URL: base + "/hook/team", Secret: "s3", Client: client},
	}
	mux := http.NewServeMux()
	gw.Register(mux)
	api.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	clock := time.Unix(1000, 0)
	n := 0
	api.Notify = &bnotify.Emitter{Outbox: ms, MergeRequests: ms, Identities: ms, Sinks: sinks, WebURL: hs.URL,
		Now: func() time.Time { return clock },
		NewID: func() string {
			n++
			return fmt.Sprintf("%08d", n)
		}}
	worker := &bnotify.Worker{Outbox: ms, Sinks: sinks, Pace: time.Nanosecond,
		Now: func() time.Time { return clock }, Log: func(string, ...any) {}}
	for _, id := range []meta.Identity{
		{Provider: "feishu", ExternalID: "on_a", User: "alice", OpenID: "ou_alice", Name: "Alice", Created: 1, Updated: 1},
		{Provider: "feishu", ExternalID: "on_b", User: "bob", OpenID: "ou_bob", Name: "Bob", Created: 1, Updated: 1},
	} {
		require.NoError(t, ms.PutIdentity(t.Context(), id))
	}

	// The repository and two requests: alice's and carol's (carol is bound
	// to nothing). Seeded over git, opened over the API.
	call := func(method, path, user string, body any) (int, map[string]any) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rdr = strings.NewReader(string(raw))
		} else {
			rdr = strings.NewReader("")
		}
		req, _ := http.NewRequest(method, hs.URL+path, rdr)
		req.SetBasicAuth(user, "pw")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	status, _ := call(http.MethodPost, "/api/v1/repos", "boss", map[string]any{"name": "proj"})
	require.Equal(t, http.StatusOK, status)
	seed := t.TempDir()
	support.Git(t, seed, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(seed, "README.md"), "seed\n")
	support.Git(t, seed, "add", "-A")
	support.Git(t, seed, "commit", "-qm", "seed")
	pushURL := strings.Replace(hs.URL, "http://", "http://alice:pw@", 1) + "/r/proj.git"
	support.Git(t, seed, "push", "-q", pushURL, "main")
	for _, branch := range []string{"feat", "carols"} {
		support.Git(t, seed, "checkout", "-q", "-b", branch)
		support.Write(t, filepath.Join(seed, branch+".txt"), branch+"\n")
		support.Git(t, seed, "add", "-A")
		support.Git(t, seed, "commit", "-qm", branch)
		support.Git(t, seed, "push", "-q", pushURL, branch)
	}
	status, _ = call(http.MethodPost, "/api/v1/repos/proj/merge-requests", "alice", map[string]any{"source": "feat", "target": "main", "title": "the fix"})
	require.Equal(t, http.StatusCreated, status)
	status, _ = call(http.MethodPost, "/api/v1/repos/proj/merge-requests", "carol", map[string]any{"source": "carols", "target": "main", "title": "carol's work"})
	require.Equal(t, http.StatusCreated, status)

	// ① Opened: the group hears each one — a card from the bot with the
	// button that opens the request, and the webhook's signed text. Nothing
	// to the authors: they did it.
	assert.Equal(t, []string{
		"mr.created feishu:feishu→oc_team pending", "mr.created webhook:team→group pending",
		"mr.created feishu:feishu→oc_team pending", "mr.created webhook:team→group pending",
	}, unsent(t, hs.URL))
	assert.Equal(t, 4, worker.Poll(t.Context()))
	assert.Empty(t, unsent(t, hs.URL), "all settled")
	group := c.delivered("oc_team")
	require.Len(t, group, 2)
	assert.Contains(t, group[0], `"template":"blue"`)
	assert.Contains(t, group[0], "!1 the fix")
	assert.Contains(t, group[0], "**alice** 创建了合并请求 / opened a merge request")
	assert.Contains(t, group[0], `"content":"查看 / view"`)
	assert.Contains(t, group[0], `"url":"`+hs.URL+"/r/proj/-/merge_requests/1\"")
	assert.Contains(t, group[1], "!2 carol's work")
	require.Len(t, c.hooks, 2)
	var text struct {
		Text string `json:"text"`
	}
	raw, _ := json.Marshal(c.hooks[0]["content"]) // the post's content is the text object itself
	require.NoError(t, json.Unmarshal(raw, &text))
	assert.Equal(t, "创建了合并请求 !1 the fix\nproj · feat → main · by alice\n"+hs.URL+"/r/proj/-/merge_requests/1", text.Text)
	assert.Equal(t, feishu.Sign("s3", 1000), c.hooks[0]["sign"])

	// ② A comment on alice's request reaches alice; her reply reaches bob
	// and not herself; bob's approval reaches alice.
	status, _ = call(http.MethodPost, "/api/v1/repos/proj/merge-requests/1/comments", "bob", map[string]any{"body": "looks good"})
	require.Equal(t, http.StatusCreated, status)
	status, replyID := call(http.MethodPost, "/api/v1/repos/proj/merge-requests/1/comments", "alice", map[string]any{"body": "thanks", "parent_id": 1})
	require.Equal(t, http.StatusCreated, status)
	assert.Contains(t, replyID, "id")
	status, _ = call(http.MethodPost, "/api/v1/repos/proj/merge-requests/1/approve", "bob", nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, 3, worker.Poll(t.Context()))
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
	status, _ = call(http.MethodPost, "/api/v1/repos/proj/merge-requests/2/approve", "bob", nil)
	require.Equal(t, http.StatusOK, status)
	assert.Empty(t, unsent(t, hs.URL))

	// ④ A transient refusal waits and then goes through; a permanent one is
	// dead with the provider's code — and the listing says which.
	c.refuse["ou_alice"] = 230020
	status, _ = call(http.MethodPost, "/api/v1/repos/proj/merge-requests/1/comments", "bob", map[string]any{"body": "one more"})
	require.Equal(t, http.StatusCreated, status)
	worker.Poll(t.Context())
	assert.Equal(t, []string{"mr.commented feishu:feishu→ou_alice pending"}, unsent(t, hs.URL))
	status, listing := call(http.MethodGet, "/api/v1/notify", "boss", nil)
	require.Equal(t, http.StatusOK, status)
	row := listing["notifications"].([]any)[0].(map[string]any)
	assert.Equal(t, "pending", row["status"])
	assert.EqualValues(t, 1, row["attempts"])
	assert.EqualValues(t, 1030, row["nextAttempt"])
	assert.Contains(t, row["lastError"], "230020")
	delete(c.refuse, "ou_alice")
	clock = time.Unix(1031, 0)
	worker.Poll(t.Context())
	assert.Empty(t, unsent(t, hs.URL), "sent on the retry")

	c.refuse["ou_alice"] = 230013
	status, _ = call(http.MethodPost, "/api/v1/repos/proj/merge-requests/1/approve", "bob", nil)
	require.Equal(t, http.StatusOK, status)
	worker.Poll(t.Context())
	status, listing = call(http.MethodGet, "/api/v1/notify?limit=500", "boss", nil)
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
	status, _ = call(http.MethodGet, "/api/v1/notify", "alice", nil)
	assert.Equal(t, http.StatusForbidden, status, "the queue is the administrators'")

	// ⑤ Merged: the group again, and the author — bob merged, not alice.
	status, _ = call(http.MethodPost, "/api/v1/repos/proj/merge-requests/1/merge", "bob", nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, []string{
		"mr.approved feishu:feishu→ou_alice dead",
		"mr.merged feishu:feishu→oc_team pending",
		"mr.merged feishu:feishu→ou_alice pending",
		"mr.merged webhook:team→group pending",
	}, unsent(t, hs.URL))
	assert.Equal(t, 3, worker.Poll(t.Context()))

	// ⑥ A week later the settled rows are gone — and the test message still
	// finds alice.
	clock = time.Unix(1000+8*24*3600, 0)
	worker.Poll(t.Context())
	status, listing = call(http.MethodGet, "/api/v1/notify", "boss", nil)
	require.Equal(t, http.StatusOK, status)
	assert.Empty(t, listing["notifications"])
	status, body := call(http.MethodPost, "/api/v1/notify/test", "alice", nil)
	require.Equal(t, http.StatusAccepted, status)
	assert.EqualValues(t, 1, body["queued"])
	assert.Equal(t, 1, worker.Poll(t.Context()))
	last := c.delivered("ou_alice")
	assert.Contains(t, last[len(last)-1], "notification test")
}

// unsent reads the queue's rows that are not sent, oldest first, as
// "event sink→receiver status".
func unsent(t *testing.T, hsURL string) []string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, hsURL+"/api/v1/notify?limit=500", nil)
	req.SetBasicAuth("boss", "pw")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out struct {
		Notifications []struct {
			Event     string `json:"event"`
			Sink      string `json:"sink"`
			ReceiveID string `json:"receiveId"`
			Status    string `json:"status"`
		} `json:"notifications"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	var lines []string
	for i := len(out.Notifications) - 1; i >= 0; i-- { // newest first on the wire
		n := out.Notifications[i]
		if n.Status != "sent" {
			lines = append(lines, fmt.Sprintf("%s %s→%s %s", n.Event, n.Sink, n.ReceiveID, n.Status))
		}
	}
	return lines
}
