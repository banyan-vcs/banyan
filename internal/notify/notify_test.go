// notify_test.go — T287 (docs/operations/testing.md): who is told of what,
// what the message looks like, and how the worker settles a row. The chat
// side is a double answering the provider's envelope.
package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/banyan-vcs/banyan/internal/feishu"
	"github.com/banyan-vcs/banyan/internal/imclient"
	"github.com/banyan-vcs/banyan/internal/imclienttest"
	"github.com/banyan-vcs/banyan/internal/meta"
)

// chat is the provider's double: the app's token and message endpoints,
// and a group webhook. Each receiver can be scripted to fail.
type chat struct {
	mu       sync.Mutex
	sent     []sentMessage
	hooks    []map[string]any
	refuse   map[string]int // receive id → the code the message call answers
	hookRef  int            // the webhook's HTTP status (0 = 200)
	hookBad  int            // the webhook's envelope code (0 = 0)
	notReady bool           // every message call answers 503: the side is down
}

type sentMessage struct {
	Type   string
	ID     string
	Msg    string
	Body   map[string]any
	Bearer string
}

func newChat(t *testing.T) (*chat, *AppSink, *WebhookSink) {
	t.Helper()
	c := &chat{refuse: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		switch r.URL.Path {
		case "/oauth/v3/token":
			_ = r.ParseForm()
			imclienttest.WriteJSON(w, 200, map[string]any{"code": 0, "access_token": "t-app", "expires_in": 7200})
		case "/open-apis/im/v1/messages":
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			id, _ := body["receive_id"].(string)
			c.sent = append(c.sent, sentMessage{
				Type: r.URL.Query().Get("receive_id_type"), ID: id, Msg: string(raw),
				Body: body, Bearer: r.Header.Get("Authorization"),
			})
			if code := c.refuse[id]; code != 0 {
				imclienttest.WriteJSON(w, 200, map[string]any{"code": code, "msg": fmt.Sprintf("scripted %d", code)})
				return
			}
			if c.notReady {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			imclienttest.WriteJSON(w, 200, map[string]any{"code": 0, "msg": "success", "data": map[string]any{"message_id": "om_" + id}})
		case "/hook/team":
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			c.hooks = append(c.hooks, body)
			if c.hookRef != 0 {
				w.WriteHeader(c.hookRef)
				return
			}
			imclienttest.WriteJSON(w, 200, map[string]any{"code": c.hookBad})
		default:
			t.Errorf("unexpected call %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	client := feishu.New("cli_1", "sec", srv.URL)
	client.Now = func() time.Time { return time.Unix(1000, 0) } // the webhook signature's timestamp
	app := &AppSink{Provider: "feishu", ChatID: "oc_team", Client: client}
	hook := &WebhookSink{ID: "webhook:team", URL: srv.URL + "/hook/team", Secret: "s3", Client: client}
	return c, app, hook
}

func (c *chat) to(receiver string) []sentMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []sentMessage
	for _, m := range c.sent {
		if m.ID == receiver {
			out = append(out, m)
		}
	}
	return out
}

func (c *chat) ids() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, m := range c.sent {
		out = append(out, m.ID)
	}
	return out
}

func (c *chat) hookTexts() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, h := range c.hooks {
		raw, err := json.Marshal(h["content"])
		if err != nil {
			continue
		}
		var content struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(raw, &content)
		out = append(out, content.Text)
	}
	return out
}

// seed stands up a request, its author's and others' bindings, and an
// emitter over the memory plane. The ids count up, so rows are told apart.
func seed(t *testing.T, sinks ...Sink) (*meta.MemoryMetaStore, *Emitter) {
	t.Helper()
	ms := meta.NewMemoryMetaStore()
	ctx := context.Background()
	m, err := ms.CreateMergeRequest(ctx, meta.MergeRequestInfo{
		Repo: "proj", Title: "the fix", Source: "feat", Target: "main", Author: "alice", State: meta.MergeRequestStateOpen,
		Anchor: "/", CreatedAt: 1, UpdatedAt: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.IID != 1 {
		t.Fatalf("iid = %d, want 1", m.IID)
	}
	for _, id := range []meta.Identity{
		{Provider: "feishu", ExternalID: "on_a", User: "alice", OpenID: "ou_alice", Name: "Alice", Created: 1, Updated: 1},
		{Provider: "feishu", ExternalID: "on_b", User: "bob", OpenID: "ou_bob", Name: "Bob", Created: 1, Updated: 1},
		{Provider: "feishu", ExternalID: "on_c", User: "carol", OpenID: "ou_carol", Name: "Carol", Created: 1, Updated: 1},
		// dave's binding is to another provider: this app has no address for him.
		{Provider: "lark", ExternalID: "on_d", User: "dave", OpenID: "ou_dave", Name: "Dave", Created: 1, Updated: 1},
	} {
		if err := ms.PutIdentity(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	e := &Emitter{
		Outbox: ms, MergeRequests: ms, Identities: ms, Sinks: sinks, WebURL: "https://banyan.example.com",
		Now: func() time.Time { return time.Unix(1000, 0) },
		NewID: func() string {
			n++
			return fmt.Sprintf("id%03d", n)
		},
	}
	return ms, e
}

// rows is the queue, sorted by id — which is the order they were queued in.
func rows(t *testing.T, ms *meta.MemoryMetaStore) []meta.OutboxItem {
	t.Helper()
	out, err := ms.RecentOutbox(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(out, func(a, b meta.OutboxItem) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// key is a row's "sink→receiver" — what the recipient table is written in.
func key(it meta.OutboxItem) string { return it.Sink + "→" + it.ReceiveID }

// TestEmitterRecipients is the table the design spells: opened and merged
// go to the group, every act but opening is told to the author (and to the
// author of a comment replied to), the actor never hears of their own act,
// and a person this app has no address for is skipped.
func TestEmitterRecipients(t *testing.T) {
	_, app, hook := newChat(t)
	cases := []struct {
		name string
		ev   Event
		want []string
	}{
		{"opened", Event{Kind: Created, Repo: "proj", IID: 1, Actor: "alice"},
			[]string{"feishu:feishu→oc_team", "webhook:team→group"}},
		{"approved by bob", Event{Kind: Approved, Repo: "proj", IID: 1, Actor: "bob"},
			[]string{"feishu:feishu→ou_alice"}},
		{"approved by the author", Event{Kind: Approved, Repo: "proj", IID: 1, Actor: "alice"}, nil},
		{"reviewed", Event{Kind: Reviewed, Repo: "proj", IID: 1, Actor: "carol", Note: "request-changes: please fix"},
			[]string{"feishu:feishu→ou_alice"}},
		{"commented", Event{Kind: Commented, Repo: "proj", IID: 1, Actor: "bob", Note: "looks good"},
			[]string{"feishu:feishu→ou_alice"}},
		{"merged by bob", Event{Kind: Merged, Repo: "proj", IID: 1, Actor: "bob"},
			[]string{"feishu:feishu→oc_team", "feishu:feishu→ou_alice", "webhook:team→group"}},
		{"merged by the author", Event{Kind: Merged, Repo: "proj", IID: 1, Actor: "alice"},
			[]string{"feishu:feishu→oc_team", "webhook:team→group"}},
		{"closed", Event{Kind: Closed, Repo: "proj", IID: 1, Actor: "bob"},
			[]string{"feishu:feishu→ou_alice"}},
		{"reply to carol", Event{Kind: Commented, Repo: "proj", IID: 1, Actor: "bob", ReplyTo: "carol", Note: "right"},
			[]string{"feishu:feishu→ou_carol", "feishu:feishu→ou_alice"}},
		{"reply to oneself by the author", Event{Kind: Commented, Repo: "proj", IID: 1, Actor: "alice", ReplyTo: "alice"},
			nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ms, e := seed(t, app, hook)
			e.Emit(context.Background(), c.ev)
			var got []string
			for _, it := range rows(t, ms) {
				got = append(got, key(it))
				if it.Event != c.ev.Kind || it.Repo != "proj" || it.IID != 1 || it.NextAttempt != 1000 || it.Status != meta.OutboxPending {
					t.Errorf("row %+v does not name its event", it)
				}
				if it.Sink == "feishu:feishu" && it.MsgType != "interactive" {
					t.Errorf("the app sink's message type = %q", it.MsgType)
				}
				if it.Sink == "webhook:team" && it.MsgType != "text" {
					t.Errorf("the webhook's message type = %q", it.MsgType)
				}
			}
			if !slices.Equal(got, c.want) {
				t.Fatalf("told %v, want %v", got, c.want)
			}
		})
	}
}

// TestEmitterSkipsTheUnreachable: dave's binding is to another provider,
// so an event on his request is told to the group alone; an event on a
// request the plane cannot read is logged and nothing is queued; a nil
// emitter, one without the outbox, and one without sinks are all no-ops.
func TestEmitterSkipsTheUnreachable(t *testing.T) {
	_, app, hook := newChat(t)
	ms, e := seed(t, app, hook)
	ctx := context.Background()
	if _, err := ms.CreateMergeRequest(ctx, meta.MergeRequestInfo{
		Repo: "proj", Title: "dave's", Source: "d", Target: "main", Author: "dave", State: meta.MergeRequestStateOpen,
		Anchor: "/", CreatedAt: 1, UpdatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	var logged []string
	e.Log = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	e.Emit(ctx, Event{Kind: Approved, Repo: "proj", IID: 2, Actor: "bob"})
	if got := rows(t, ms); len(got) != 0 {
		t.Errorf("an unbound author still queued %v", got)
	}
	e.Emit(ctx, Event{Kind: Approved, Repo: "proj", IID: 99, Actor: "bob"})
	if len(logged) != 1 || !strings.Contains(logged[0], "unreadable") {
		t.Errorf("an unreadable request logged %v", logged)
	}
	var none *Emitter
	none.Emit(ctx, Event{Kind: Created, Repo: "proj", IID: 1})
	(&Emitter{}).Emit(ctx, Event{Kind: Created, Repo: "proj", IID: 1})
	(&Emitter{Outbox: ms}).Emit(ctx, Event{Kind: Created, Repo: "proj", IID: 1})
	if got := rows(t, ms); len(got) != 0 {
		t.Errorf("a half-wired emitter queued %v", got)
	}
	// Without the identity table the group still hears, and nobody else.
	e.Identities = nil
	e.Emit(ctx, Event{Kind: Merged, Repo: "proj", IID: 1, Actor: "bob"})
	var got []string
	for _, it := range rows(t, ms) {
		got = append(got, key(it))
	}
	if !slices.Equal(got, []string{"feishu:feishu→oc_team", "webhook:team→group"}) {
		t.Errorf("without identities told %v", got)
	}
}

// TestMessageShapes: the card names the request, the actor, the branches,
// the note and the console page; the webhook's text says the same without
// markup; a tag in user content cannot open one of the card's own.
func TestMessageShapes(t *testing.T) {
	m := meta.MergeRequestInfo{Repo: "proj", IID: 3, Title: "fix <init> & *all*", Source: "feat/x", Target: "main", Author: "alice"}
	link := mrLink("https://banyan.example.com/", "proj", "/", 3)
	if link != "https://banyan.example.com/r/proj/-/merge_requests/3" {
		t.Fatalf("link = %s", link)
	}
	// A directory's request opens on its directory's page — nested paths
	// as segments — and nowhere else for a record that predates the column.
	if got := mrLink("https://banyan.example.com", "group/proj", "/lib", 7); got != "https://banyan.example.com/r/group/proj/-/subtrees/lib/merge_requests/7" {
		t.Errorf("a directory's link = %s", got)
	}
	if got := mrLink("https://b.example.com", "proj", "/a b/c", 7); got != "https://b.example.com/r/proj/-/subtrees/a%20b/c/merge_requests/7" {
		t.Errorf("a nested directory's link = %s", got)
	}
	if got := mrLink("https://b.example.com", "proj", "", 7); got != "https://b.example.com/r/proj/-/merge_requests/7" {
		t.Errorf("a blank anchor's link = %s", got)
	}
	_, app, hook := newChat(t)
	_, payload := app.Render(Event{Kind: Commented, Actor: "bob", Note: "a\nb <at id=all>"}, m, link)
	var card struct {
		Schema string `json:"schema"`
		Header struct {
			Title struct {
				Content string `json:"content"`
			} `json:"title"`
			Template string `json:"template"`
		} `json:"header"`
		Body struct {
			Elements []struct {
				Tag     string `json:"tag"`
				Content string `json:"content"`
				Actions []struct {
					Tag string `json:"tag"`
					URL string `json:"url"`
				} `json:"actions"`
			} `json:"elements"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(payload), &card); err != nil {
		t.Fatalf("the card is not JSON: %v\n%s", err, payload)
	}
	if card.Schema != "2.0" || card.Header.Title.Content != "!3 fix <init> & *all*" || card.Header.Template != "wathet" {
		t.Errorf("header = %+v", card.Header)
	}
	var contents []string
	var url string
	for _, el := range card.Body.Elements {
		contents = append(contents, el.Tag+":"+el.Content)
		for _, a := range el.Actions {
			url = a.URL
		}
	}
	want := []string{
		"markdown:**bob** 评论了合并请求 / commented on the merge request",
		"markdown:<font color='grey'>proj</font> `feat/x` → `main`",
		"hr:", "markdown:<font color='grey'>a b &lt;at id=all&gt;</font>",
		"action:",
	}
	if !slices.Equal(contents, want) {
		t.Errorf("elements = %q\nwant %q", contents, want)
	}
	if url != link {
		t.Errorf("button url = %s", url)
	}

	_, textPayload := hook.Render(Event{Kind: Created, Actor: "alice"}, m, link)
	var content struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(textPayload), &content); err != nil {
		t.Fatal(err)
	}
	// The card's plain_text title keeps the user's angle bracket; the
	// webhook's text does not — the chat reads <at …> there as a mention.
	wantText := "创建了合并请求 !3 fix ＜init> & *all*\nproj · feat/x → main · by alice\n" + link
	if content.Text != wantText {
		t.Errorf("text = %q\nwant %q", content.Text, wantText)
	}

	// A reply reads as a reply; a long title is clipped.
	_, payload = app.Render(Event{Kind: Commented, Actor: "bob", ReplyTo: "alice"}, m, link)
	if !strings.Contains(payload, "回复了评论 / replied to a comment") {
		t.Errorf("a reply does not say so: %s", payload)
	}
	m.Title = strings.Repeat("标", 200)
	_, payload = app.Render(Event{Kind: Created, Actor: "alice"}, m, link)
	var head string
	_ = json.Unmarshal([]byte(payload), &card)
	head = card.Header.Title.Content
	if n := strings.Count(head, "标"); n != 120 || !strings.HasSuffix(head, "…") {
		t.Errorf("a long title reads %d characters: %q", n, head)
	}

	// A directory's request is named the way the console's lists name it.
	m.Title, m.Anchor = "the fix", "/lib"
	_, payload = app.Render(Event{Kind: Created, Actor: "alice"}, m, link)
	_ = json.Unmarshal([]byte(payload), &card)
	if head = card.Header.Title.Content; head != "/lib!3 the fix" {
		t.Errorf("a directory's card header = %q", head)
	}
	if _, payload = hook.Render(Event{Kind: Created, Actor: "alice"}, m, link); !strings.Contains(payload, "创建了合并请求 /lib!3 the fix\\n") {
		t.Errorf("a directory's webhook text = %s", payload)
	}
}

// TestWorkerDelivers: the worker sends each row through the sink it names
// — the app bot with the row's id as the message uuid and the receiver's
// kind read off the id, the webhook with the signature its secret asks
// for — and settles every row as sent.
func TestWorkerDelivers(t *testing.T) {
	chat, app, hook := newChat(t)
	ms, e := seed(t, app, hook)
	ctx := context.Background()
	e.Emit(ctx, Event{Kind: Merged, Repo: "proj", IID: 1, Actor: "bob"})
	e.Emit(ctx, Event{Kind: Commented, Repo: "proj", IID: 1, Actor: "carol", Note: "done"})
	var slept []time.Duration
	w := &Worker{Outbox: ms, Sinks: []Sink{app, hook}, Pace: time.Millisecond,
		Now: func() time.Time { return time.Unix(1000, 0) }, Sleep: func(d time.Duration) { slept = append(slept, d) }}
	if n := w.Poll(ctx); n != 4 {
		t.Fatalf("attempted %d rows, want 4", n)
	}
	if len(rows(t, ms)) != 4 {
		t.Fatalf("queued %d rows", len(rows(t, ms)))
	}
	for _, it := range rows(t, ms) {
		if it.Status != meta.OutboxSent || it.Attempts != 1 || it.SentAt != 1000 || it.LastError != "" {
			t.Errorf("row %+v was not settled as sent", it)
		}
	}
	if ids := chat.ids(); !slices.Equal(ids, []string{"oc_team", "ou_alice", "ou_alice"}) {
		t.Fatalf("sent to %v", ids)
	}
	group := chat.to("oc_team")[0]
	if group.Type != "chat_id" || group.Bearer != "Bearer t-app" || group.Body["msg_type"] != "interactive" || group.Body["uuid"] != "id001" {
		t.Errorf("the group message = %+v", group)
	}
	dms := chat.to("ou_alice")
	if dms[0].Type != "open_id" || dms[0].Body["uuid"] != "id002" || dms[1].Body["uuid"] != "id004" {
		t.Errorf("the direct messages = %+v", dms)
	}
	if !strings.Contains(dms[1].Msg, "评论了合并请求") || !strings.Contains(group.Msg, "合并了合并请求") {
		t.Errorf("bodies: %s\n%s", dms[1].Msg, group.Msg)
	}
	if texts := chat.hookTexts(); len(texts) != 1 || !strings.Contains(texts[0], "合并了合并请求 !1 the fix") {
		t.Errorf("webhook texts = %q", texts)
	}
	hookBody := chat.hooks[0]
	if sign, _ := hookBody["sign"].(string); sign == "" || hookBody["timestamp"] != float64(1000) {
		t.Errorf("the webhook post is unsigned: %v", hookBody)
	} else if sign != feishu.Sign("s3", 1000) {
		t.Errorf("signature = %s", sign)
	}
	// Two messages to alice in one poll: the second waited for the pace.
	if len(slept) != 1 || slept[0] <= 0 {
		t.Errorf("pace waits = %v", slept)
	}
	// Nothing is due any more; the purge takes nothing that just settled.
	if n := w.Poll(ctx); n != 0 {
		t.Errorf("second poll attempted %d", n)
	}
	if len(rows(t, ms)) != 4 {
		t.Errorf("rows purged too early: %d left", len(rows(t, ms)))
	}
}

// TestWorkerRetries: a transient refusal keeps the row waiting with a later
// time, until the attempts run out; a permanent one kills it at once; a
// row whose sink the configuration dropped is dead too; and settled rows
// older than a week are purged.
func TestWorkerRetries(t *testing.T) {
	chat, app, hook := newChat(t)
	ms, e := seed(t, app, hook)
	ctx := context.Background()
	e.EnqueueTest(ctx, "bob")                                            // → ou_bob
	e.Emit(ctx, Event{Kind: Closed, Repo: "proj", IID: 1, Actor: "bob"}) // → ou_alice
	if got := len(rows(t, ms)); got != 2 {
		t.Fatalf("queued %d", got)
	}
	clock := time.Unix(1000, 0)
	var logged []string
	w := &Worker{Outbox: ms, Sinks: []Sink{app, hook}, Pace: time.Nanosecond,
		Now: func() time.Time { return clock },
		Log: func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }}
	chat.refuse["ou_bob"] = 230020   // transient
	chat.refuse["ou_alice"] = 230013 // permanent

	// ① both refused: bob's (id001) waits 30s, alice's (id002) is dead
	// with the code.
	w.Poll(ctx)
	bob, alice := rows(t, ms)[0], rows(t, ms)[1]
	if bob.Status != meta.OutboxPending || bob.Attempts != 1 || bob.NextAttempt != 1030 || !strings.Contains(bob.LastError, "230020") {
		t.Errorf("a transient refusal settled bob as %+v", bob)
	}
	if alice.Status != meta.OutboxDead || alice.Attempts != 1 || !strings.Contains(alice.LastError, "230013") || alice.SentAt != 1000 {
		t.Errorf("a permanent refusal settled alice as %+v", alice)
	}
	// ② not due yet: the poll sends nothing.
	if n := w.Poll(ctx); n != 0 {
		t.Errorf("a waiting row was attempted at %d: %d", clock.Unix(), n)
	}
	// ③ due again, refused again: the wait doubles.
	clock = time.Unix(1031, 0)
	w.Poll(ctx)
	if bob = rows(t, ms)[0]; bob.Attempts != 2 || bob.NextAttempt != 1031+60 {
		t.Errorf("second attempt settled bob as %+v", bob)
	}
	// ④ the provider comes back: sent, and the reason is gone.
	delete(chat.refuse, "ou_bob")
	clock = time.Unix(2000, 0)
	w.Poll(ctx)
	if bob = rows(t, ms)[0]; bob.Status != meta.OutboxSent || bob.Attempts != 3 || bob.LastError != "" || bob.SentAt != 2000 {
		t.Errorf("the recovered row settled as %+v", bob)
	}
	want := []string{
		"notify: test !0 → feishu:feishu: feishu: refused (http 200, code 230020): scripted 230020; attempt 1 in 30s",
		"notify: mr.closed proj!1 → feishu:feishu dead: feishu: refused (http 200, code 230013): scripted 230013",
		"notify: test !0 → feishu:feishu: feishu: refused (http 200, code 230020): scripted 230020; attempt 2 in 1m0s",
	}
	if !slices.Equal(logged, want) {
		t.Errorf("log = %q\nwant %q", logged, want)
	}

	// ⑤ a row whose sink is gone is dead at once, named so.
	if err := ms.PutOutbox(ctx, meta.OutboxItem{ID: "orphan", Event: "test", Sink: "feishu:gone", ReceiveID: "ou_x", MsgType: "text", Payload: "{}"}); err != nil {
		t.Fatal(err)
	}
	w.Poll(ctx)
	for _, it := range rows(t, ms) {
		if it.ID == "orphan" && (it.Status != meta.OutboxDead || !strings.Contains(it.LastError, "no such sink")) {
			t.Errorf("an orphan settled as %+v", it)
		}
	}
	// ⑥ a week later the settled rows are gone.
	clock = time.Unix(1000+8*24*3600, 0)
	w.Poll(ctx)
	if left := rows(t, ms); len(left) != 0 {
		t.Errorf("rows older than a week survived: %+v", left)
	}
}

// TestWorkerGivesUpAfterADay: a transient refusal keeps the row waiting,
// each wait doubling to the ten-minute cap, for as many attempts as a day
// holds — the count is not the limit, the row's age is. Past the day the
// next refusal ends it, and the reason says a day of trying passed.
func TestWorkerGivesUpAfterADay(t *testing.T) {
	chat, app, _ := newChat(t)
	ms, e := seed(t, app)
	ctx := context.Background()
	clock := time.Unix(1000, 0)
	e.Now = func() time.Time { return clock }
	e.EnqueueTest(ctx, "bob")
	chat.refuse["ou_bob"] = 99991400
	queued := rows(t, ms)[0].Created
	w := &Worker{Outbox: ms, Sinks: []Sink{app}, Pace: time.Nanosecond,
		Now: func() time.Time { return clock }, Log: func(string, ...any) {}}
	for attempt := 1; attempt <= 10; attempt++ {
		w.Poll(ctx)
		it := rows(t, ms)[0]
		if it.Status != meta.OutboxPending || it.Attempts != attempt {
			t.Fatalf("attempt %d settled as %+v", attempt, it)
		}
		if it.NextAttempt != clock.Unix()+int64(backoff(attempt)/time.Second) {
			t.Fatalf("attempt %d: next = %d, want %d", attempt, it.NextAttempt, clock.Unix()+int64(backoff(attempt)/time.Second))
		}
		clock = time.Unix(it.NextAttempt, 0)
	}
	// A day after it was queued: the refusal is the last one.
	clock = time.Unix(queued+int64(maxAge/time.Second), 0)
	w.Poll(ctx)
	if it := rows(t, ms)[0]; it.Status != meta.OutboxDead || it.Attempts != 11 ||
		!strings.Contains(it.LastError, "a day of trying") || !strings.Contains(it.LastError, "99991400") {
		t.Errorf("past the day the row settled as %+v", it)
	}
}

// outage is the worker's run through a chat's outage: what the down poll
// logged and how it left the rows, and the rows once the chat answered.
type outage struct {
	logged    []string
	down      []meta.OutboxItem
	recovered []meta.OutboxItem
}

// runOutage polls the queue once with the chat down — the poll must take
// every row queued — and once more, past the failed attempt's wait, with
// the chat back. setDown turns the chat.
func runOutage(t *testing.T, ms *meta.MemoryMetaStore, sinks []Sink, queued int, setDown func(down bool)) outage {
	t.Helper()
	ctx := context.Background()
	clock := time.Unix(1000, 0)
	var logged []string
	w := &Worker{Outbox: ms, Sinks: sinks, Pace: time.Nanosecond,
		Now: func() time.Time { return clock },
		Log: func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }}
	setDown(true)
	if n := w.Poll(ctx); n != queued {
		t.Fatalf("the poll took %d rows, want %d", n, queued)
	}
	o := outage{logged: logged, down: rows(t, ms)}
	setDown(false)
	clock = time.Unix(1031, 0)
	w.Poll(ctx)
	o.recovered = rows(t, ms)
	return o
}

// TestWorkerStopsCallingASinkThatIsDown: a sink that does not answer is
// asked once per poll, not once per row — its remaining rows take the same
// failed time without a call and without spending an attempt, and the rows
// of another sink in the same poll are not held up.
func TestWorkerStopsCallingASinkThatIsDown(t *testing.T) {
	chat, app, hook := newChat(t)
	ms, e := seed(t, app, hook)
	e.Emit(context.Background(), Event{Kind: Merged, Repo: "proj", IID: 1, Actor: "bob"})      // app: group, alice; hook: group
	e.Emit(context.Background(), Event{Kind: Commented, Repo: "proj", IID: 1, Actor: "carol"}) // app: alice
	if got := len(rows(t, ms)); got != 4 {
		t.Fatalf("queued %d", got)
	}
	o := runOutage(t, ms, []Sink{app, hook}, 4, func(down bool) { chat.notReady = down })
	for _, it := range o.down {
		switch {
		case it.Sink != "feishu:feishu":
			if it.Status != meta.OutboxSent {
				t.Errorf("the webhook's row waited behind the app's outage: %+v", it)
			}
		case it.ID == "id001" && (it.Status != meta.OutboxPending || it.Attempts != 1 || it.NextAttempt != 1030):
			t.Errorf("the row that was tried settled as %+v, want one failed attempt and a 30s wait", it)
		case it.ID != "id001" && (it.Status != meta.OutboxPending || it.Attempts != 0 || it.NextAttempt != 1030):
			t.Errorf("the row that was not tried settled as %+v, want no attempt spent and the same 30s wait", it)
		case it.ID == "id001" && !strings.Contains(it.LastError, "503"):
			t.Errorf("the row that was tried carries %q, want the 503", it.LastError)
		case it.ID != "id001" && !strings.Contains(it.LastError, "did not answer"):
			t.Errorf("the row that was not tried carries %q, want the skipped reason", it.LastError)
		}
	}
	want := []string{
		"notify: mr.merged proj!1 → feishu:feishu: feishu: unreachable: http 503; attempt 1 in 30s",
		"notify: feishu:feishu did not answer: 2 more of its rows wait, untried",
	}
	if !slices.Equal(o.logged, want) {
		t.Errorf("log = %q\nwant %q", o.logged, want)
	}
	// The side is back: everything queued went — the tried row on its
	// second attempt, the others on their first. One call on the down
	// poll, three on the next.
	retried := 0
	for _, it := range o.recovered {
		if it.Status != meta.OutboxSent || it.LastError != "" {
			t.Errorf("after the outage %s settled as %+v", it.ID, it)
		}
		if it.Sink == "feishu:feishu" {
			wantAttempts := 1
			if it.ID == "id001" {
				wantAttempts = 2
			}
			if it.Attempts != wantAttempts {
				t.Errorf("the app's row %s is on attempt %d, want %d", it.ID, it.Attempts, wantAttempts)
			}
			retried++
		}
	}
	if retried != 3 || len(chat.ids()) != 4 {
		t.Errorf("retried %d app rows with %d calls in all, want 3 and 4", retried, len(chat.ids()))
	}
}

// TestWorkerStopsWithTheContext: a poll that starts on a cancelled context
// touches nothing — the rows wait for the next start of the process.
func TestWorkerStopsWithTheContext(t *testing.T) {
	chat, app, _ := newChat(t)
	ms, e := seed(t, app)
	ctx, cancel := context.WithCancel(context.Background())
	e.EnqueueTest(ctx, "alice")
	e.EnqueueTest(ctx, "bob")
	cancel()
	if n := (&Worker{Outbox: ms, Sinks: []Sink{app}}).Poll(ctx); n != 2 {
		t.Fatalf("the poll took %d rows, want 2", n)
	}
	if calls := chat.ids(); len(calls) != 0 {
		t.Errorf("a cancelled context still sent %v", calls)
	}
	for _, it := range rows(t, ms) {
		if it.Status != meta.OutboxPending || it.Attempts != 0 || it.NextAttempt != 1000 {
			t.Errorf("%s was touched: %+v", it.ID, it)
		}
	}
}

// TestPurgeRunsHourly: the purge is a write over the whole queue, so it
// runs on the first poll and then at most once an hour — not with every
// two-second poll.
func TestPurgeRunsHourly(t *testing.T) {
	_, app, _ := newChat(t)
	ms, _ := seed(t, app)
	ctx := context.Background()
	clock := time.Unix(1000, 0)
	w := &Worker{Outbox: ms, Sinks: []Sink{app}, Now: func() time.Time { return clock }, Log: func(string, ...any) {}}
	w.Poll(ctx) // purges at once; the queue is empty
	if err := ms.PutOutbox(ctx, meta.OutboxItem{ID: "old", Event: "test", Sink: "feishu:feishu", ReceiveID: "ou_x", MsgType: "text", Payload: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := ms.FinishOutbox(ctx, "old", meta.OutboxResult{Status: meta.OutboxSent, At: clock.Unix() - 10*24*3600}); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(10 * time.Minute)
	w.Poll(ctx)
	if left := rows(t, ms); len(left) != 1 {
		t.Fatalf("purged ten minutes after the last purge: %d rows left", len(left))
	}
	clock = clock.Add(time.Hour)
	w.Poll(ctx)
	if left := rows(t, ms); len(left) != 0 {
		t.Fatalf("a week-old settled row survived the hourly purge: %+v", left)
	}
}

// purgeOnceDown is a plane whose purge fails a number of times.
type purgeOnceDown struct {
	meta.OutboxStore
	fails int
}

func (p *purgeOnceDown) PurgeOutbox(ctx context.Context, before int64) (int64, error) {
	if p.fails > 0 {
		p.fails--
		return 0, errors.New("the plane is away")
	}
	return p.OutboxStore.PurgeOutbox(ctx, before)
}

// TestFailedPurgeIsTriedAgain: a purge the plane refused is not counted
// as done — the next poll asks again, an hour later is too long to keep a
// week-old row because the plane blinked.
func TestFailedPurgeIsTriedAgain(t *testing.T) {
	_, app, _ := newChat(t)
	ms, _ := seed(t, app)
	ctx := context.Background()
	clock := time.Unix(1000, 0)
	plane := &purgeOnceDown{OutboxStore: ms, fails: 1}
	w := &Worker{Outbox: plane, Sinks: []Sink{app}, Now: func() time.Time { return clock }, Log: func(string, ...any) {}}
	if err := ms.PutOutbox(ctx, meta.OutboxItem{ID: "old", Event: "test", Sink: "feishu:feishu", ReceiveID: "ou_x", MsgType: "text", Payload: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := ms.FinishOutbox(ctx, "old", meta.OutboxResult{Status: meta.OutboxSent, At: clock.Unix() - 10*24*3600}); err != nil {
		t.Fatal(err)
	}
	w.Poll(ctx) // the purge fails: nothing is purged, and nothing is stamped
	if left := rows(t, ms); len(left) != 1 {
		t.Fatalf("a failed purge still took the row: %d left", len(left))
	}
	clock = clock.Add(10 * time.Minute)
	w.Poll(ctx)
	if left := rows(t, ms); len(left) != 0 {
		t.Fatalf("the refused purge was not tried again at the next poll: %+v", left)
	}
}

// TestStopDuringThePaceLeavesTheRowUntried: a process that stops while
// the per-receiver pace holds spends no attempt on the row the pace was
// holding — it waits as it was, and its sink is not marked down.
func TestStopDuringThePaceLeavesTheRowUntried(t *testing.T) {
	chat, app, _ := newChat(t)
	ms, e := seed(t, app)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.EnqueueTest(ctx, "alice")
	e.EnqueueTest(ctx, "alice") // one receiver, two messages: the second waits for the pace
	w := &Worker{Outbox: ms, Sinks: []Sink{app}, Sleep: func(time.Duration) { cancel() }, Log: func(string, ...any) {}}
	w.Poll(ctx)
	if calls := chat.ids(); len(calls) != 1 {
		t.Fatalf("sent %v, want the first message alone", calls)
	}
	untried := 0
	for _, it := range rows(t, ms) {
		if it.Status == meta.OutboxPending && it.Attempts == 0 && it.NextAttempt == 1000 {
			untried++
		}
	}
	if untried != 1 {
		t.Errorf("%d rows wait untried, want 1: %+v", untried, rows(t, ms))
	}
}

func TestBackoff(t *testing.T) {
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute}
	for i, w := range want {
		if got := backoff(i + 1); got != w {
			t.Errorf("backoff(%d) = %s, want %s", i+1, got, w)
		}
	}
	if backoff(0) != 10*time.Minute || backoff(100) != 10*time.Minute {
		t.Errorf("out of range must answer the cap")
	}
}

// TestEnqueueTest: the test card reaches the caller through every app
// whose provider they bound — the group's webhook hears nothing of it.
func TestEnqueueTest(t *testing.T) {
	_, app, hook := newChat(t)
	ms, e := seed(t, app, hook)
	ctx := context.Background()
	if n := e.EnqueueTest(ctx, "alice"); n != 1 {
		t.Fatalf("queued %d", n)
	}
	it := rows(t, ms)[0]
	if it.Event != "test" || it.Sink != "feishu:feishu" || it.ReceiveID != "ou_alice" || !strings.Contains(it.Payload, "notification test") || !strings.Contains(it.Payload, "feishu:feishu") {
		t.Errorf("test row = %+v", it)
	}
	if n := e.EnqueueTest(ctx, "dave"); n != 0 {
		t.Errorf("dave is bound to another provider, queued %d", n)
	}
	if n := e.EnqueueTest(ctx, "nobody"); n != 0 {
		t.Errorf("an unbound account queued %d", n)
	}
	var nilEmitter *Emitter
	if n := nilEmitter.EnqueueTest(ctx, "alice"); n != 0 {
		t.Errorf("a nil emitter queued %d", n)
	}
}

// TestTransientClassification: the provider's own transient codes and a
// 5xx are the worker's retry signal; a refusal is not.
func TestTransientClassification(t *testing.T) {
	chat, app, hook := newChat(t)
	ms, _ := seed(t, app, hook)
	ctx := context.Background()
	put := func(id, sink, receiver string) {
		t.Helper()
		if err := ms.PutOutbox(ctx, meta.OutboxItem{ID: id, Event: "test", Sink: sink, ReceiveID: receiver, MsgType: "text", Payload: `{}`}); err != nil {
			t.Fatal(err)
		}
	}
	put("t1", "feishu:feishu", "ou_t")
	chat.refuse["ou_t"] = 230020
	if err := app.Deliver(ctx, meta.OutboxItem{ID: "t1", ReceiveID: "ou_t", MsgType: "text", Payload: `{}`}); !isTransient(err) {
		t.Errorf("230020: %v is not transient", err)
	}
	chat.hookRef = http.StatusBadGateway
	if err := hook.Deliver(ctx, meta.OutboxItem{ID: "t2", MsgType: "text", Payload: `{}`}); !isTransient(err) {
		t.Errorf("a 502 from the webhook: %v is not transient", err)
	}
	chat.hookRef, chat.hookBad = 0, 19001
	if err := hook.Deliver(ctx, meta.OutboxItem{ID: "t3", MsgType: "text", Payload: `{}`}); isTransient(err) {
		t.Errorf("a refused webhook post: %v is transient", err)
	}
	chat.hookBad = 0
	if err := hook.Deliver(ctx, meta.OutboxItem{ID: "t4", MsgType: "text", Payload: `{}`}); err != nil {
		t.Errorf("a good post: %v", err)
	}
	if isTransient(nil) || isTransient(errors.New("x")) {
		t.Errorf("nil and a plain error are transient")
	}
	// A plain error must still unwrap to itself for the message.
	err := transient(&imclient.APIError{Name: "feishu", Status: 400, Code: 230013, Msg: "no"}, feishu.Platform)
	var te *transientError
	if errors.As(err, &te) {
		t.Errorf("a permanent refusal became %v", err)
	}
}

func isTransient(err error) bool {
	var te *transientError
	return errors.As(err, &te)
}
