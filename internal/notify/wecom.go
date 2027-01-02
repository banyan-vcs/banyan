// The WeCom side of the chat destinations (docs/gateway/service-api.md
// §3.4): the application's card to each person, the group bot's markdown.
// Both are rendered when the message is enqueued, in the provider's own
// shapes: a template card, and the markdown subset the bot takes.
package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/wecom"
)

// WecomAppSink posts as a WeCom application: a template card to each
// person by the userid their bound identity carries. Provider is the
// auth.sso id the app's credentials come from — the app whose visible
// range decides who is reachable at all. It has no group: a WeCom group
// hears through its bot's webhook.
type WecomAppSink struct {
	Provider string
	Client   *wecom.Client
}

func (s *WecomAppSink) Name() string       { return "wecom:" + s.Provider }
func (s *WecomAppSink) Group() string      { return "" }
func (s *WecomAppSink) ProviderID() string { return s.Provider }

func (s *WecomAppSink) Render(ev Event, m meta.MergeRequestInfo, link string) (string, string) {
	return "template_card", string(wecomCard(ev, m, link))
}

func (s *WecomAppSink) RenderTest(webURL, sinkName string) (string, string) {
	return "template_card", string(wecomTestCard(webURL, sinkName))
}

// Deliver names the card after the row: a retry of one row posts at most
// once (the client's duplicate window), and two rows never share a name.
func (s *WecomAppSink) Deliver(ctx context.Context, item meta.OutboxItem) error {
	_, err := s.Client.SendCard(ctx, wecom.Card{To: item.ReceiveID, Payload: json.RawMessage(item.Payload), TaskID: item.ID})
	return transient(err, wecom.Platform)
}

// WecomWebhookSink posts markdown to a group's bot. The bot asks for
// nothing but its url, which is why the url is the secret that stays out
// of the queue.
type WecomWebhookSink struct {
	ID     string // the configured name
	URL    string
	Client *wecom.Client
}

func (s *WecomWebhookSink) Name() string  { return s.ID }
func (s *WecomWebhookSink) Group() string { return webhookGroup }

func (s *WecomWebhookSink) Render(ev Event, m meta.MergeRequestInfo, link string) (string, string) {
	return "markdown", string(wecom.Markdown(wecomMarkdown(ev, m, link)))
}

func (s *WecomWebhookSink) Deliver(ctx context.Context, item meta.OutboxItem) error {
	return transient(s.Client.PostWebhook(ctx, s.URL,
		wecom.WebhookMessage{MsgType: item.MsgType, Content: json.RawMessage(item.Payload)}),
		wecom.Platform)
}

// The provider suggests a title of thirty-six characters and a second line
// of forty-four, and clips past them its own way: banyan clips first.

// wecomCard is the application's template card: the request's name and
// title, who did what, the repository and the branches, the quoted note,
// and a button that opens the request in the console. The note is its own
// line under the request's: each line is clipped on its own, because a clip
// over the two joined would flatten the break between them.
func wecomCard(ev Event, m meta.MergeRequestInfo, link string) json.RawMessage {
	line := clip(fmt.Sprintf("%s · %s → %s", clip(m.Repo, 60), clip(m.Source, 40), clip(m.Target, 40)), 120)
	sub := line
	if ev.Note != "" {
		sub += "\n" + clip(ev.Note, 159-len([]rune(line)))
	}
	return wecomCardDoc(mrLabel(m)+" "+clip(m.Title, 30), clip(clip(ev.Actor, 20)+" "+zhPhrase(ev), 44), sub, link, "查看 / view")
}

// wecomTestCard is the WeCom test card `banyan notify test` sends.
func wecomTestCard(webURL, sinkName string) json.RawMessage {
	home := strings.TrimRight(webURL, "/") + "/"
	return wecomCardDoc("banyan 通知测试 / notification test",
		"收到这条消息，说明合并请求的通知已经通到你这里。",
		"If you can read this, merge-request notifications reach you.\nsink "+sinkName,
		home, "打开控制台 / open the console")
}

// wecomCardDoc is a template card's shape: a title with a line under it, a
// second block of text, and one button that opens url — the card itself
// opens the same url.
func wecomCardDoc(title, desc, sub, url, button string) json.RawMessage {
	doc := map[string]any{
		"card_type":      "button_interaction",
		"source":         map[string]any{"desc": "banyan"},
		"main_title":     map[string]any{"title": title, "desc": desc},
		"sub_title_text": sub,
		"card_action":    map[string]any{"type": 1, "url": url},
		"button_list":    []any{map[string]any{"text": button, "style": 1, "type": 1, "url": url}},
	}
	raw, _ := json.Marshal(doc)
	return raw
}

// wecomMarkdown is the group bot's message: the title, who did what, the
// repository and the branches, the quoted note, and links to the request —
// to view it and, on the new-request message, to approve it. The approve
// link opens the request with its approval armed; the approval itself is
// the reader's own click in the console, where their session is. Every
// field of the user's goes through plain: the bot's text may open a mention
// (<@userid>) or a link of the user's wording, and the group hears it.
func wecomMarkdown(ev Event, m meta.MergeRequestInfo, link string) string {
	lines := []string{
		"**" + mrLabel(m) + " " + plain(m.Title, 60) + "**",
		plain(ev.Actor, 64) + " " + zhPhrase(ev),
		fmt.Sprintf("%s · %s → %s", plain(m.Repo, 128), plain(m.Source, 120), plain(m.Target, 120)),
	}
	if ev.Note != "" {
		lines = append(lines, "> "+plain(ev.Note, 300))
	}
	links := "[查看 / view](" + link + ")"
	if ev.Kind == Created {
		links += " · [批准 / approve](" + link + "?approve=1)"
	}
	lines = append(lines, links)
	return strings.Join(lines, "\n")
}

// plain keeps user content from opening markup of the group message: the
// characters its syntax is written with go, so does the bracket that opens
// a mention, and so does the tail. One line comes out, whatever went in.
func plain(s string, max int) string {
	return clip(strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		switch r {
		case '[', ']', '(', ')', '`', '*', '_', '#', '>', '!', '~', '<':
			return ' '
		}
		return r
	}, s)), " "), max)
}
