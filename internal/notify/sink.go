// Sinks: the chat destinations a queued message goes to. A sink renders
// an event in its own shape when the message is enqueued (the app bot's
// card, the webhook's text) and delivers it when the worker gets to the
// row — so a rendering change never rewrites what is already queued, and
// the worker knows nothing of either chat's wire format.
package notify

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/banyan-vcs/banyan/internal/feishu"
	"github.com/banyan-vcs/banyan/internal/imclient"
	"github.com/banyan-vcs/banyan/internal/meta"
)

// Sink is one chat destination. Name is what the outbox's rows carry;
// Group is the group the group events go to, "" when the sink has none;
// Render builds the message for one event, Deliver sends one queued row.
// Deliver's error is a *transientError when the next attempt may fare
// better; anything else ends the message as dead.
type Sink interface {
	Name() string
	Group() string
	Render(ev Event, m meta.MergeRequestInfo, link string) (msgType, payload string)
	Deliver(ctx context.Context, item meta.OutboxItem) error
}

// direct is a sink that reaches one person through a provider's app — the
// app they bound their identity through; the binding carries the address.
type direct interface {
	Sink
	// ProviderID is the auth.sso provider whose identities it writes to.
	ProviderID() string
	// RenderTest is the message `banyan notify test` sends: it says which
	// sink and which deployment it came from, so the person reading it
	// knows what was proved.
	RenderTest(webURL, sinkName string) (msgType, payload string)
}

// transientError marks a failure the next attempt may not meet: the chat
// side was unreachable, or said to come back later.
type transientError struct{ Err error }

func (e *transientError) Error() string { return e.Err.Error() }
func (e *transientError) Unwrap() error { return e.Err }

// errUnreachable marks a delivery failure where the sink's side did not
// answer at all — the network, or a 5xx. The worker stops calling that
// sink for the rest of its poll (worker.go).
var errUnreachable = errors.New("the chat side did not answer")

// noAnswer is a client's own "unreachable" error, marked as the worker's:
// errors.Is finds errUnreachable through it, and the message stays the
// client's.
type noAnswer struct{ error }

func (n noAnswer) Is(target error) bool { return target == errUnreachable }
func (n noAnswer) Unwrap() error        { return n.error }

// transient wraps a client's failure as the worker's retry signal: the
// platform's own reading of its errors says what may fare better on a
// retry, and its "no answer at all" is marked so whichever provider it
// was, the worker knows the sink is down. Anything else is the error
// itself.
func transient(err error, p imclient.Platform) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, p.Unreachable):
		return &transientError{Err: noAnswer{err}}
	case p.Transient(err):
		return &transientError{Err: err}
	}
	return err
}

// AppSink posts as a Feishu application's bot: cards to the group and to
// people by the open_id their bound identity carries. Provider is the
// auth.sso id the app's credentials come from — the same app that wrote
// those open_ids, which are scoped to it.
type AppSink struct {
	Provider string
	ChatID   string
	Client   *feishu.Client
	// Actions puts the approve button on the new-request card: only when
	// the deployment runs the long link that carries the click back
	// (docs/gateway/service-api.md §3.5).
	Actions bool
}

func (s *AppSink) Name() string       { return "feishu:" + s.Provider }
func (s *AppSink) Group() string      { return s.ChatID }
func (s *AppSink) ProviderID() string { return s.Provider }

func (s *AppSink) RenderTest(_, sinkName string) (string, string) { return testCard(sinkName) }

func (s *AppSink) Render(ev Event, m meta.MergeRequestInfo, link string) (string, string) {
	return "interactive", card(ev, m, link, s.Actions)
}

// Deliver reads the receiver's kind off its id — a group chat is oc_…, a
// person ou_… — which is the provider's own format and what its API asks
// for as receive_id_type. The row's id rides as the message's uuid: a
// retry the provider already saw is not posted twice.
func (s *AppSink) Deliver(ctx context.Context, item meta.OutboxItem) error {
	kind := "open_id"
	if strings.HasPrefix(item.ReceiveID, "oc_") {
		kind = "chat_id"
	}
	_, err := s.Client.SendMessage(ctx, feishu.Message{
		ReceiveIDType: kind, ReceiveID: item.ReceiveID,
		MsgType: item.MsgType, Content: item.Payload, UUID: item.ID,
	})
	return transient(err, feishu.Platform)
}

// WebhookSink posts plain text to a group's custom bot. One webhook is one
// group, so its rows all name the same receiver; Secret, when set, signs
// the post the way the bot is configured to demand. The url stays out of
// the queue — it carries the bot's token.
type WebhookSink struct {
	ID     string // the configured name
	URL    string
	Secret string
	Client *feishu.Client
}

// webhookGroup is the receiver every webhook row names.
const webhookGroup = "group"

func (s *WebhookSink) Name() string  { return s.ID }
func (s *WebhookSink) Group() string { return webhookGroup }

func (s *WebhookSink) Render(ev Event, m meta.MergeRequestInfo, link string) (string, string) {
	return "text", string(feishu.Text(text(ev, m, link)))
}

func (s *WebhookSink) Deliver(ctx context.Context, item meta.OutboxItem) error {
	return transient(s.Client.PostWebhook(ctx, s.URL, s.Secret,
		feishu.WebhookMessage{MsgType: item.MsgType, Content: json.RawMessage(item.Payload)}),
		feishu.Platform)
}
