package notify

// The WeCom sinks: what they render, what they send, whom they reach, and
// how the worker treats a side that does not answer.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/banyan-vcs/banyan/internal/imclienttest"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/wecom"
)

// wecomChat doubles the WeCom API for the sinks: the credential, the
// message send and a group webhook on one origin, recording what it was
// asked and scripted to refuse.
type wecomChat struct {
	mu         sync.Mutex
	down       bool             // every call answers 503
	refuse     map[string]int   // receiver → the send's errcode
	invalid    map[string]bool  // receivers the send answers as refused
	hookStatus int              // the webhook's status when not 200
	sends      []map[string]any // the bodies the send got
	hooks      []map[string]any // the bodies the webhook got
}

func newWecomChat(t *testing.T) (*wecomChat, *WecomAppSink, *WecomWebhookSink) {
	c := &wecomChat{refuse: map[string]int{}, invalid: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 0, "access_token": "t-1", "expires_in": 7200})
		case "/cgi-bin/message/send":
			c.sends = append(c.sends, body)
			to, _ := body["touser"].(string)
			if code := c.refuse[to]; code != 0 {
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": code, "errmsg": fmt.Sprintf("scripted %d", code)})
				return
			}
			if c.invalid[to] {
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 0, "errmsg": "ok", "invaliduser": to})
				return
			}
			n := len(c.sends)
			imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 0, "errmsg": "ok", "msgid": fmt.Sprintf("m-%d", n), "response_code": fmt.Sprintf("rc-%d", n)})
		case "/hook":
			c.hooks = append(c.hooks, body)
			if c.hookStatus != 0 {
				w.WriteHeader(c.hookStatus)
				return
			}
			imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 0, "errmsg": "ok"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	client := wecom.New("ww1", "sec", 1000002, srv.URL)
	client.HTTP = srv.Client()
	return c,
		&WecomAppSink{Provider: "wecom", Client: client},
		&WecomWebhookSink{ID: "webhook:team", URL: srv.URL + "/hook?key=1", Client: client}
}

func (c *wecomChat) sent() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.sends)
}

// TestWecomMessageShapes: the card names the request, the actor, the
// branches, the note and the console page; the group's markdown says the
// same in the bot's markup, carries the approve link on the new-request
// message alone, and a tag in user content cannot open its own link.
func TestWecomMessageShapes(t *testing.T) {
	_, app, hook := newWecomChat(t)
	m := meta.MergeRequestInfo{Repo: "proj", IID: 3, Title: "fix [init](x) & *all*", Source: "feat/x", Target: "main", Author: "alice"}
	link := mrLink("https://banyan.example.com", "proj", "/", 3)
	if link != "https://banyan.example.com/r/proj/-/merge_requests/3" {
		t.Fatalf("link = %s", link)
	}

	kind, payload := app.Render(Event{Kind: Approved, Repo: "proj", IID: 3, Actor: "bob"}, m, link)
	if kind != "template_card" {
		t.Fatalf("the app sink's message type = %q", kind)
	}
	var card map[string]any
	if err := json.Unmarshal([]byte(payload), &card); err != nil {
		t.Fatal(err)
	}
	main, _ := card["main_title"].(map[string]any)
	if card["card_type"] != "button_interaction" || main["title"] != "!3 fix [init](x) & *all*" || main["desc"] != "bob 批准了合并请求" ||
		card["sub_title_text"] != "proj · feat/x → main" {
		t.Errorf("card = %s", payload)
	}
	action, _ := card["card_action"].(map[string]any)
	buttons, _ := card["button_list"].([]any)
	first, _ := buttons[0].(map[string]any)
	if action["type"] != float64(1) || action["url"] != link || first["type"] != float64(1) || first["url"] != link || len(buttons) != 1 {
		t.Errorf("the card opens the request: %s", payload)
	}
	if _, present := card["task_id"]; present {
		t.Error("the card's task id is the row's, put on at send time — not here")
	}

	// A review quotes its note on the line under the request's; a
	// directory's request is named and linked the way the console names and
	// opens it.
	_, payload = app.Render(Event{Kind: Reviewed, Repo: "proj", IID: 3, Actor: "carol", Note: "request-changes: please fix"}, m, link)
	_ = json.Unmarshal([]byte(payload), &card)
	main, _ = card["main_title"].(map[string]any)
	if main["desc"] != "carol 提交了评审" || card["sub_title_text"] != "proj · feat/x → main\nrequest-changes: please fix" {
		t.Errorf("a review's card = %s", payload)
	}
	deep := meta.MergeRequestInfo{Repo: "proj", IID: 3, Title: "t", Source: "feat", Target: "main", Author: "alice", Anchor: "/lib"}
	dirLink := mrLink("https://banyan.example.com", "proj", "/lib", 3)
	_, payload = app.Render(Event{Kind: Commented, Repo: "proj", IID: 3, Actor: "bob", ReplyTo: "dave"}, deep, dirLink)
	_ = json.Unmarshal([]byte(payload), &card)
	main, _ = card["main_title"].(map[string]any)
	if main["title"] != "/lib!3 t" || main["desc"] != "bob 回复了评论" || card["card_action"].(map[string]any)["url"] != "https://banyan.example.com/r/proj/-/subtrees/lib/merge_requests/3" {
		t.Errorf("a directory's card = %s", payload)
	}
	// Long content is clipped where the provider would clip it anyway —
	// and a quoted note stays on its own line, however long either is.
	long := meta.MergeRequestInfo{Repo: strings.Repeat("r", 200), IID: 3, Title: strings.Repeat("题", 60), Source: "f", Target: "main", Author: "alice"}
	_, payload = app.Render(Event{Kind: Approved, Repo: "r", IID: 3, Actor: strings.Repeat("a", 100)}, long, link)
	_ = json.Unmarshal([]byte(payload), &card)
	main, _ = card["main_title"].(map[string]any)
	title, _ := main["title"].(string)
	desc, _ := main["desc"].(string)
	sub, _ := card["sub_title_text"].(string)
	if !strings.HasSuffix(title, "…") || len([]rune(title)) > 36 || len([]rune(desc)) > 45 || len([]rune(sub)) > 161 {
		t.Errorf("clipped: title %d runes, desc %d, sub %d", len([]rune(title)), len([]rune(desc)), len([]rune(sub)))
	}
	for _, info := range []meta.MergeRequestInfo{m, long} {
		for _, note := range []string{strings.Repeat("n", 300), "short"} {
			_, payload = app.Render(Event{Kind: Commented, Repo: "r", IID: 3, Actor: "bob", Note: note}, info, link)
			_ = json.Unmarshal([]byte(payload), &card)
			sub, _ = card["sub_title_text"].(string)
			lines := strings.Split(sub, "\n")
			if len(lines) != 2 || strings.Contains(lines[0], "nn") || lines[1] != clip(note, 159-len([]rune(lines[0]))) || len([]rune(sub)) > 161 {
				t.Errorf("the note keeps its own line: %q", sub)
			}
		}
	}

	// The group's markdown.
	kind, payload = hook.Render(Event{Kind: Created, Repo: "proj", IID: 3, Actor: "alice"}, m, link)
	if kind != "markdown" {
		t.Fatalf("the webhook's message type = %q", kind)
	}
	var content struct {
		Content string `json:"content"`
	}
	_ = json.Unmarshal([]byte(payload), &content)
	md := content.Content
	for _, want := range []string{
		"**!3 fix init x & all**", // the title's brackets and stars cannot open a link of their own
		"alice 创建了合并请求",
		"proj · feat/x → main",
		"[查看 / view](" + link + ")",
		"[批准 / approve](" + link + "?approve=1)",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, "[init]") {
		t.Errorf("user content opens a link:\n%s", md)
	}
	_, payload = hook.Render(Event{Kind: Merged, Repo: "proj", IID: 3, Actor: "bob"}, m, link)
	_ = json.Unmarshal([]byte(payload), &content)
	if strings.Contains(content.Content, "approve") || !strings.Contains(content.Content, "bob 合并了合并请求") {
		t.Errorf("only the new-request message carries the approve link:\n%s", content.Content)
	}
	_, payload = hook.Render(Event{Kind: Commented, Repo: "proj", IID: 3, Actor: "bob", ReplyTo: "carol", Note: "right\nthere"}, m, link)
	_ = json.Unmarshal([]byte(payload), &content)
	if !strings.Contains(content.Content, "bob 回复了评论") || !strings.Contains(content.Content, "> right there") {
		t.Errorf("a reply quotes its note, flattened to a line:\n%s", content.Content)
	}

	// The test card says which sink and which deployment it came from.
	kind, payload = app.RenderTest("https://b.example/", "wecom:wecom")
	_ = json.Unmarshal([]byte(payload), &card)
	if kind != "template_card" || !strings.Contains(payload, "notification test") || !strings.Contains(payload, "wecom:wecom") ||
		card["card_action"].(map[string]any)["url"] != "https://b.example/" {
		t.Errorf("test card = %s", payload)
	}
}

func TestWecomSinksDeliver(t *testing.T) {
	chat, app, hook := newWecomChat(t)
	ctx := context.Background()
	_, payload := app.Render(Event{Kind: Approved, Repo: "proj", IID: 1, Actor: "bob"}, meta.MergeRequestInfo{Repo: "proj", IID: 1, Title: "t"}, "https://b.example/r/proj/-/merge_requests/1")
	item := meta.OutboxItem{ID: "id007", ReceiveID: "zhangsan", MsgType: "template_card", Payload: payload}
	if err := app.Deliver(ctx, item); err != nil {
		t.Fatalf("send: %v", err)
	}
	sent := chat.sent()[0]
	card, _ := sent["template_card"].(map[string]any)
	if sent["touser"] != "zhangsan" || sent["msgtype"] != "template_card" || sent["agentid"] != float64(1000002) ||
		card["task_id"] != "id007" || sent["enable_duplicate_check"] != float64(1) {
		t.Errorf("the send = %v", sent)
	}

	// The rate limit may fare better; a receiver outside the visible range,
	// the whole send refused, or a plain error may not.
	chat.mu.Lock()
	chat.refuse["zhangsan"] = 45009
	chat.mu.Unlock()
	if err := app.Deliver(ctx, item); !isTransient(err) {
		t.Errorf("45009: %v is not transient", err)
	}
	chat.mu.Lock()
	chat.refuse["zhangsan"] = 81013
	chat.mu.Unlock()
	if err := app.Deliver(ctx, item); isTransient(err) {
		t.Errorf("a refused send: %v is transient", err)
	}
	chat.mu.Lock()
	delete(chat.refuse, "zhangsan")
	chat.invalid["zhangsan"] = true
	chat.mu.Unlock()
	if err := app.Deliver(ctx, item); isTransient(err) || !errors.Is(err, wecom.ErrRejected) {
		t.Errorf("an invalid receiver is a permanent refusal: %v", err)
	}
	chat.mu.Lock()
	chat.invalid["zhangsan"] = false
	chat.down = true
	chat.mu.Unlock()
	err := app.Deliver(ctx, item)
	if !isTransient(err) || !unreachable(err) {
		t.Errorf("a 503: %v, want transient and unreachable", err)
	}
	if err := hook.Deliver(ctx, meta.OutboxItem{MsgType: "markdown", Payload: `{"content":"hi"}`}); !isTransient(err) || !unreachable(err) {
		t.Errorf("a 503 from the webhook: %v, want transient and unreachable", err)
	}
	chat.mu.Lock()
	chat.down = false
	chat.hookStatus = http.StatusBadRequest
	chat.mu.Unlock()
	if err := hook.Deliver(ctx, meta.OutboxItem{MsgType: "markdown", Payload: `{"content":"hi"}`}); isTransient(err) {
		t.Errorf("a refused webhook post: %v is transient", err)
	}
	chat.mu.Lock()
	chat.hookStatus = http.StatusBadGateway
	chat.mu.Unlock()
	if err := hook.Deliver(ctx, meta.OutboxItem{MsgType: "markdown", Payload: `{"content":"hi"}`}); !isTransient(err) || !unreachable(err) {
		t.Errorf("a 502 from the webhook: %v, want transient and unreachable", err)
	}
	chat.mu.Lock()
	chat.hookStatus = 0
	chat.mu.Unlock()
	if err := hook.Deliver(ctx, meta.OutboxItem{MsgType: "markdown", Payload: `{"content":"hi"}`}); err != nil {
		t.Errorf("a good post: %v", err)
	}
	chat.mu.Lock()
	body := chat.hooks[len(chat.hooks)-1]
	chat.mu.Unlock()
	if body["msgtype"] != "markdown" || body["markdown"].(map[string]any)["content"] != "hi" {
		t.Errorf("the webhook body = %v", body)
	}
	if isTransient(transient(errors.New("x"), wecom.Platform)) {
		t.Error("a plain error is not transient")
	}
}

// TestWecomEmitter: a person bound through WeCom hears on the WeCom app,
// by the userid the binding carries; the Feishu-bound are not reachable
// there; the group hears through the bot; the test message goes the same
// way.
func TestWecomEmitter(t *testing.T) {
	chat, app, hook := newWecomChat(t)
	_ = chat
	ms, e := seed(t, app, hook)
	ctx := context.Background()
	for _, id := range []meta.Identity{
		{Provider: "wecom", ExternalID: "zhangsan", User: "alice", OpenID: "zhangsan", Name: "Alice", Created: 1, Updated: 1},
		{Provider: "wecom", ExternalID: "lisi", User: "carol", OpenID: "lisi", Name: "Carol", Created: 1, Updated: 1},
	} {
		if err := ms.PutIdentity(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	// Opened: the group alone, through the webhook.
	e.Emit(ctx, Event{Kind: Created, Repo: "proj", IID: 1, Actor: "alice"})
	var got []string
	for _, it := range rows(t, ms) {
		got = append(got, key(it))
		if it.MsgType != "markdown" {
			t.Errorf("the webhook row's message type = %q", it.MsgType)
		}
	}
	if !slices.Equal(got, []string{"webhook:team→group"}) {
		t.Fatalf("opened told %v", got)
	}
	// A comment by bob: alice, by her userid; bob is not bound to WeCom.
	e.Emit(ctx, Event{Kind: Commented, Repo: "proj", IID: 1, Actor: "bob", Note: "looks good"})
	got = nil
	for _, it := range rows(t, ms) {
		if it.Event != Commented {
			continue
		}
		got = append(got, key(it))
		if it.MsgType != "template_card" || !strings.Contains(it.Payload, "looks good") {
			t.Errorf("the app row = %+v", it)
		}
	}
	if !slices.Equal(got, []string{"wecom:wecom→zhangsan"}) {
		t.Fatalf("commented told %v", got)
	}
	// A reply to carol: her, and the author.
	e.Emit(ctx, Event{Kind: Commented, Repo: "proj", IID: 1, Actor: "bob", ReplyTo: "carol", Note: "right"})
	got = nil
	for _, it := range rows(t, ms) {
		if it.Event == Commented && strings.Contains(it.Payload, "right") {
			got = append(got, key(it))
		}
	}
	if !slices.Equal(got, []string{"wecom:wecom→lisi", "wecom:wecom→zhangsan"}) {
		t.Fatalf("reply told %v", got)
	}
	// The test message.
	if n := e.EnqueueTest(ctx, "alice"); n != 1 {
		t.Fatalf("queued %d for alice", n)
	}
	it := rows(t, ms)[len(rows(t, ms))-1]
	if it.Event != "test" || it.Sink != "wecom:wecom" || it.ReceiveID != "zhangsan" || !strings.Contains(it.Payload, "notification test") {
		t.Errorf("test row = %+v", it)
	}
	if n := e.EnqueueTest(ctx, "bob"); n != 0 {
		t.Errorf("bob is not bound to WeCom, queued %d", n)
	}
}

// TestWorkerStopsCallingAWecomSinkThatIsDown: the outage rule is the
// worker's, whatever the chat is — one call per poll, the rest of the
// sink's rows take the same failure untried, and the other sink's rows
// do not wait.
func TestWorkerStopsCallingAWecomSinkThatIsDown(t *testing.T) {
	chat, app, hook := newWecomChat(t)
	ms, e := seed(t, app, hook)
	for _, id := range []meta.Identity{
		{Provider: "wecom", ExternalID: "zhangsan", User: "alice", OpenID: "zhangsan", Created: 1, Updated: 1},
	} {
		if err := ms.PutIdentity(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	e.Emit(context.Background(), Event{Kind: Merged, Repo: "proj", IID: 1, Actor: "bob"})      // app: alice; hook: group
	e.Emit(context.Background(), Event{Kind: Commented, Repo: "proj", IID: 1, Actor: "carol"}) // app: alice
	o := runOutage(t, ms, []Sink{app, hook}, 3, func(down bool) {
		chat.mu.Lock()
		chat.down = down
		chat.mu.Unlock()
	})
	tried, untried := 0, 0
	for _, it := range o.down {
		switch it.Sink {
		case "wecom:wecom":
			// The row that was tried spends one attempt; the one behind it
			// waits with its count untouched.
			if it.Status != meta.OutboxPending {
				t.Errorf("app row %s settled as %+v", it.ID, it)
			}
			if it.Attempts == 1 {
				tried++
			} else if it.Attempts == 0 {
				untried++
			}
		case "webhook:team":
			// The webhook answers 503 too here: one failed attempt is right.
			if it.Status != meta.OutboxPending {
				t.Errorf("webhook row settled as %+v", it)
			}
		}
	}
	if tried != 1 || untried != 1 {
		t.Errorf("app rows tried %d untried %d, want 1 and 1", tried, untried)
	}
	want := []string{
		"notify: mr.merged proj!1 → wecom:wecom: wecom: unreachable: http 503; attempt 1 in 30s",
		"notify: wecom:wecom did not answer: 1 more of its rows wait, untried",
	}
	if !slices.Contains(o.logged, want[0]) || !slices.Contains(o.logged, want[1]) {
		t.Errorf("log = %q\nwant %q among it", o.logged, want)
	}
	for _, it := range o.recovered {
		if it.Status != meta.OutboxSent {
			t.Errorf("after the outage %s settled as %+v", it.ID, it)
		}
	}
	if sends := len(chat.sent()); sends != 2 {
		t.Errorf("two app rows meant two sends in all, got %d", sends)
	}
}

// TestWebhookTextNamesNobody: both webhooks post the user's words where the
// chat reads markup — Feishu's <at user_id="all">, WeCom's <@userid> — so a
// comment, a branch name or an account name must not be able to mention the
// group through the bot. The bracket that opens a mention goes; in WeCom's
// markdown the link syntax of the user's wording goes with it.
func TestWebhookTextNamesNobody(t *testing.T) {
	m := meta.MergeRequestInfo{Repo: "proj", IID: 3, Title: "t", Source: "feat/<@boss>", Target: "main", Author: "alice"}
	ev := Event{Kind: Commented, Repo: "proj", IID: 3, Actor: `<at user_id="all">x</at>`, Note: "<@zhangsan> see [this](http://evil.example)"}
	link := "https://b.example/r/proj/-/merge_requests/3"
	feishuText := text(ev, m, link)
	if strings.Contains(feishuText, "<") {
		t.Errorf("the Feishu webhook text can open a mention: %q", feishuText)
	}
	if !strings.Contains(feishuText, "＜at user_id=\"all\"") || !strings.Contains(feishuText, "feat/＜@boss") {
		t.Errorf("the words stay, the bracket does not: %q", feishuText)
	}
	wecomText := wecomMarkdown(ev, m, link)
	if strings.Contains(wecomText, "<") || strings.Contains(wecomText, "](http://evil.example)") {
		t.Errorf("the WeCom markdown can open a mention or a link of the user's: %q", wecomText)
	}
	// The bot's own links are the only links.
	if strings.Count(wecomText, "](") != 1 || !strings.Contains(wecomText, "[查看 / view]("+link+")") {
		t.Errorf("the view link = %q", wecomText)
	}
}
