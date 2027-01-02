// What a merge-request event looks like in the chat: the event the handlers
// report, the card the app bot sends (docs/gateway/service-api.md §3.4) and
// the text a webhook posts. Both are rendered when the message is enqueued.
package notify

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/banyan-vcs/banyan/internal/meta"
)

// Event kinds, as the outbox's event column names them.
const (
	Created   = "mr.created"
	Approved  = "mr.approved"
	Reviewed  = "mr.reviewed"
	Commented = "mr.commented"
	Merged    = "mr.merged"
	Closed    = "mr.closed"
)

// groupEvents are told to the group; every event is also told to the
// people it concerns (emitter.go).
var groupEvents = map[string]bool{Created: true, Merged: true}

// Event is what happened to a merge request, as the handler that did it
// reports. The request's own record — title, author, branches — is read
// when the message is rendered.
type Event struct {
	Kind string
	Repo string
	IID  int64
	// Actor is who did it; nobody is told of their own act.
	Actor string
	// Note is what the message quotes beyond the fact: the review's
	// verdict and body, the comment ("" for the rest).
	Note string
	// ReplyTo is the author of the comment replied to ("" when none).
	ReplyTo string
}

// phrases is what the card says happened, in both languages the console
// speaks — the one line the reader's eye lands on.
var phrases = map[string]string{
	Created:   "创建了合并请求 / opened a merge request",
	Approved:  "批准了合并请求 / approved the merge request",
	Reviewed:  "提交了评审 / submitted a review",
	Commented: "评论了合并请求 / commented on the merge request",
	Merged:    "合并了合并请求 / merged the merge request",
	Closed:    "关闭了合并请求 / closed the merge request",
}

// phrase is what the message says happened, in both languages the console
// speaks; a reply is its own act.
func phrase(ev Event) string {
	if ev.Kind == Commented && ev.ReplyTo != "" {
		return "回复了评论 / replied to a comment"
	}
	return phrases[ev.Kind]
}

// zhPhrase is the same line in the one language the groups' text speaks.
func zhPhrase(ev Event) string {
	p := phrase(ev)
	if i := strings.Index(p, " / "); i >= 0 {
		return p[:i]
	}
	return p
}

// headerColor is the card header's template per event.
var headerColor = map[string]string{
	Created: "blue", Approved: "green", Reviewed: "turquoise",
	Commented: "wathet", Merged: "indigo", Closed: "grey",
}

// mrLink is the console page of a merge request — under the directory its
// branches are read at, when that is not the root: the console's own lists
// open a directory's request on that directory's page.
func mrLink(webURL, repo, anchor string, iid int64) string {
	base := strings.TrimRight(webURL, "/") + "/r/" + repo + "/-"
	if dir := directory(anchor); dir != "" {
		return base + "/subtrees/" + dir + "/merge_requests/" + strconv.FormatInt(iid, 10)
	}
	return base + "/merge_requests/" + strconv.FormatInt(iid, 10)
}

// mrLabel is how the console's lists name a request: !7 at the root,
// /lib!7 for a directory's.
func mrLabel(m meta.MergeRequestInfo) string {
	if dir := directory(m.Anchor); dir != "" {
		return "/" + dir + "!" + strconv.Itoa(int(m.IID))
	}
	return "!" + strconv.Itoa(int(m.IID))
}

// directory spells an anchor that is not the root as URL segments; "" for
// the root and for a record that predates the column.
func directory(anchor string) string {
	segs := strings.FieldsFunc(anchor, func(r rune) bool { return r == '/' })
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// What a message quotes of the user's, in characters: an account name, a
// repository, a branch, a request's title, and a comment. Past these the
// provider's own clipping would be cruder than banyan's.
const (
	actorMax  = 64
	repoMax   = 128
	branchMax = 120
	titleMax  = 120
	noteMax   = 300
)

// clip keeps user content inside a message: control characters go (a title
// with a newline would forge a second line), and so does the tail.
func clip(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	runes := []rune(s)
	if len(runes) > max {
		return string(runes[:max]) + "…"
	}
	return s
}

// escape keeps user content from opening a tag of the card's own markup
// (the at-tag and the color font); the rest of the markup is left as the
// user wrote it.
func escape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// card renders the app bot's card (the provider's 2.0 schema): the
// request's number and title in the header, who did what, the repository
// and the branches, the quoted note, and a button that opens the request
// in the console — beside an approve button on the new-request card when
// approve is on.
func card(ev Event, m meta.MergeRequestInfo, link string, approve bool) string {
	phrase := phrase(ev)
	elements := []any{
		map[string]any{"tag": "markdown", "content": fmt.Sprintf("**%s** %s", escape(clip(ev.Actor, actorMax)), phrase)},
		map[string]any{"tag": "markdown", "content": fmt.Sprintf("<font color='grey'>%s</font> `%s` → `%s`",
			escape(clip(m.Repo, repoMax)), escape(clip(m.Source, branchMax)), escape(clip(m.Target, branchMax)))},
	}
	if ev.Note != "" {
		elements = append(elements,
			map[string]any{"tag": "hr"},
			map[string]any{"tag": "markdown", "content": "<font color='grey'>" + escape(clip(ev.Note, noteMax)) + "</font>"},
		)
	}
	buttons := []any{map[string]any{
		"tag": "button", "type": "default",
		"text": map[string]any{"tag": "plain_text", "content": "查看 / view"},
		"url":  link,
	}}
	// The group's new-request card carries the approve button when the
	// deployment runs the long link that carries the click back (§3.5).
	if approve && ev.Kind == Created {
		buttons = append(buttons, map[string]any{
			"tag": "button", "type": "primary",
			"text":  map[string]any{"tag": "plain_text", "content": "批准 / approve"},
			"value": approveValue(m.Repo, m.IID),
		})
	}
	elements = append(elements, map[string]any{"tag": "action", "layout": "flow", "actions": buttons})
	return feishuCard(mrLabel(m)+" "+clip(m.Title, titleMax), headerColor[ev.Kind], elements)
}

// feishuCard is a card of the provider's 2.0 schema: a header that names
// it in the template's color, and the body's elements.
func feishuCard(title, template string, elements []any) string {
	doc := map[string]any{
		"schema": "2.0",
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": title},
			"template": template,
		},
		"body": map[string]any{"elements": elements},
	}
	raw, _ := json.Marshal(doc)
	return string(raw)
}

// text is the webhook's plain message: the same facts, no markup. The
// chat reads it as text that may open a mention — Feishu's <at user_id=…>
// — so no field of the user's keeps the bracket that opens one.
func text(ev Event, m meta.MergeRequestInfo, link string) string {
	lines := []string{
		fmt.Sprintf("%s %s %s", zhPhrase(ev), mrLabel(m), noAt(clip(m.Title, titleMax))),
		fmt.Sprintf("%s · %s → %s · by %s", noAt(clip(m.Repo, repoMax)), noAt(clip(m.Source, branchMax)), noAt(clip(m.Target, branchMax)), noAt(clip(ev.Actor, actorMax))),
		link,
	}
	if ev.Note != "" {
		lines = append(lines, noAt(clip(ev.Note, noteMax)))
	}
	return strings.Join(lines, "\n")
}

// noAt keeps user content from opening a mention in what the chat reads as
// markup — Feishu's <at user_id="all">, WeCom's <@userid>: a comment, a
// branch name or an account name must not be able to ping the group through
// the bot. The bracket becomes its full-width look-alike.
func noAt(s string) string { return strings.ReplaceAll(s, "<", "＜") }

// testCard is the card `banyan notify test` sends: it says which sink
// and which deployment it came from, so the person reading it knows what
// was proved.
func testCard(sink string) (msgType, payload string) {
	return "interactive", feishuCard("banyan 通知测试 / notification test", "blue", []any{
		map[string]any{"tag": "markdown", "content": "收到这条消息，说明合并请求的通知已经通到你这里。\nIf you can read this, merge-request notifications reach you."},
		map[string]any{"tag": "markdown", "content": fmt.Sprintf("<font color='grey'>sink %s</font>", escape(sink))},
	})
}
