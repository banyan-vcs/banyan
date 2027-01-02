// The emitter stands where an event happens: a handler that changed a
// merge request calls Emit, which decides whom to tell and queues one row
// per message (docs/gateway/service-api.md §3.4). It never fails the
// caller's request — the change is done by the time it runs; what it could
// not queue is a line in the log.
package notify

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/banyan-vcs/banyan/internal/meta"
)

// Emitter queues the messages an event asks for.
type Emitter struct {
	Outbox        meta.OutboxStore
	MergeRequests meta.MergeRequestStore
	// Identities is where direct messages find people: the app's address
	// on the identity they bound. Nil leaves an event with its group
	// messages alone.
	Identities meta.IdentityStore
	Sinks      []Sink
	// WebURL is the console's origin; the card's button opens the
	// request's page under it.
	WebURL string
	Now    func() time.Time
	NewID  func() string
	Log    func(format string, args ...any)
}

// Emit queues what the event's recipients should hear: the group, for a
// request opened or merged; the people the event concerns, on the app sink
// whose provider they bound.
func (e *Emitter) Emit(ctx context.Context, ev Event) {
	if e == nil || e.Outbox == nil || e.MergeRequests == nil || len(e.Sinks) == 0 {
		return
	}
	m, err := e.MergeRequests.MergeRequestByIID(ctx, ev.Repo, ev.IID)
	if err != nil {
		e.logf("notify: %s %s!%d not queued: the merge request is unreadable: %v", ev.Kind, ev.Repo, ev.IID, err)
		return
	}
	link := mrLink(e.WebURL, ev.Repo, m.Anchor, ev.IID)
	for _, sink := range e.Sinks {
		// One message, whoever it reaches — the group, or each person on
		// the app's address for them: rendered once per sink.
		msgType, payload := sink.Render(ev, m, link)
		if groupEvents[ev.Kind] && sink.Group() != "" {
			e.enqueue(ctx, ev, sink, sink.Group(), msgType, payload)
		}
		app, ok := sink.(direct)
		if !ok || e.Identities == nil {
			continue // a webhook is the group's alone
		}
		for _, user := range directUsers(ev, m) {
			for _, id := range e.addresses(ctx, app.ProviderID(), user) {
				e.enqueue(ctx, ev, sink, id, msgType, payload)
			}
		}
	}
}

// EnqueueTest queues the test card to a person on every app sink whose
// provider they bound, and answers how many messages that is.
func (e *Emitter) EnqueueTest(ctx context.Context, user string) int {
	if e == nil || e.Outbox == nil {
		return 0
	}
	n := 0
	for _, sink := range e.Sinks {
		app, ok := sink.(direct)
		if !ok || e.Identities == nil {
			continue
		}
		msgType, payload := app.RenderTest(e.WebURL, sink.Name())
		for _, id := range e.addresses(ctx, app.ProviderID(), user) {
			e.enqueue(ctx, Event{Kind: "test"}, sink, id, msgType, payload)
			n++
		}
	}
	return n
}

// enqueue queues one message of an event — to one receiver on one sink —
// as due at once; what it cannot queue is a line in the log.
func (e *Emitter) enqueue(ctx context.Context, ev Event, sink Sink, to, msgType, payload string) {
	item := meta.OutboxItem{
		ID: e.newID(), Event: ev.Kind, Repo: ev.Repo, IID: ev.IID,
		Sink: sink.Name(), ReceiveID: to, MsgType: msgType, Payload: payload,
	}
	now := e.now().Unix()
	item.NextAttempt, item.Created = now, now
	if err := e.Outbox.PutOutbox(ctx, item); err != nil {
		e.logf("notify: %s not queued: %v", rowName(item), err)
	}
}

// rowName is how the log names a queued message: the event, the request
// and the sink.
func rowName(item meta.OutboxItem) string {
	return fmt.Sprintf("%s %s!%d → %s", item.Event, item.Repo, item.IID, item.Sink)
}

// addresses answers the identities a person bound through one provider —
// the app's own addresses for them, which is what its bot posts to.
func (e *Emitter) addresses(ctx context.Context, provider, user string) []string {
	ids, err := e.Identities.IdentitiesByUser(ctx, user)
	if err != nil {
		e.logf("notify: %s's bindings unreadable: %v", user, err)
		return nil
	}
	var out []string
	for _, id := range ids {
		if id.Provider == provider && id.OpenID != "" {
			out = append(out, id.OpenID)
		}
	}
	return out
}

// directUsers answers whom the event concerns besides the group: the
// request's author for every act but its creation, and the author of the
// comment replied to. The actor is left out — nobody is told of their own
// act — and so is anyone the list already names.
func directUsers(ev Event, m meta.MergeRequestInfo) []string {
	if ev.Kind == Created {
		return nil // the author opened it; the group hears
	}
	var users []string
	seen := map[string]bool{ev.Actor: true}
	add := func(u string) {
		if u != "" && !seen[u] {
			seen[u] = true
			users = append(users, u)
		}
	}
	if ev.Kind == Commented && ev.ReplyTo != "" {
		add(ev.ReplyTo)
	}
	add(m.Author)
	return users
}

func (e *Emitter) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *Emitter) newID() string {
	if e.NewID != nil {
		return e.NewID()
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// The system's entropy failed: nanosecond time still names a row,
		// in the alphabet the strictest sink takes for a task id.
		return strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	return hex.EncodeToString(b[:])
}

func (e *Emitter) logf(format string, args ...any) {
	if e.Log != nil {
		e.Log(format, args...)
		return
	}
	log.Printf(format, args...)
}
