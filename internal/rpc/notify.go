// notify.go — the two operations on the notification queue
// (docs/gateway/service-api.md §3.4): a test message to the caller, to
// prove the channel end to end, and the recent rows for the administrator
// who wants to know what became of a message. The queue itself is the
// metadata plane's outbox (docs/design/data-model.md §20); what fills it
// is the merge-request handlers (mergerequests.go).
package rpc

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/notify"
)

// notify queues what a handler just did to a merge request: the kind, the
// request, who did it (read off the request), and what the message quotes
// — the comment or the review, and the author of the comment replied to.
// Called after the service's own write succeeded, and never in its way: an
// emitter that is not wired is no-op, and one that cannot queue says so in
// the log.
func (s *Server) notify(r *http.Request, kind, repo string, iid int64, note, replyTo string) {
	if s.Notify == nil {
		return
	}
	actor := "local" // the dev plane's identity, as actingUser names it
	if s.Auth != nil {
		actor = s.Auth.Identify(r).User
	}
	s.Notify.Emit(r.Context(), notify.Event{Kind: kind, Repo: repo, IID: iid, Actor: actor, Note: note, ReplyTo: replyTo})
}

// replyToAuthor answers the author of the comment a reply answers; "" for
// a thread head, or when the parent cannot be read.
func (s *Server) replyToAuthor(r *http.Request, repo string, iid, parentID int64) string {
	if parentID == 0 || s.Notify == nil {
		return ""
	}
	cs, ok := s.Meta.(meta.MergeRequestCommentStore)
	if !ok {
		return ""
	}
	comments, err := cs.ListMergeRequestComments(r.Context(), repo, iid)
	if err != nil {
		return ""
	}
	for _, c := range comments {
		if c.ID == parentID {
			return c.Author
		}
	}
	return ""
}

// reviewNote is what a review's message quotes: the verdict, and the
// reviewer's words when there are any.
func reviewNote(c meta.MergeRequestComment) string {
	note := c.Verdict
	if body := strings.TrimSpace(c.Body); body != "" {
		note += ": " + body
	}
	return note
}

// outbox answers the metadata plane's outbox, or nil where the deployment
// has none.
func (s *Server) outbox() meta.OutboxStore {
	q, _ := s.Meta.(meta.OutboxStore)
	return q
}

// requireOutbox answers the deployment without the queue wired.
func (s *Server) requireOutbox(w http.ResponseWriter) meta.OutboxStore {
	queue := s.outbox()
	if queue == nil {
		writeErr(w, http.StatusNotImplemented, "NO_NOTIFY", "this deployment has no queue")
		return nil
	}
	return queue
}

// handleNotifyTest serves POST /api/v1/notify/test: the test card is queued
// to the caller on every app whose provider the caller's account has bound.
// The answer counts what was queued — the delivery is the worker's, and
// `banyan notify ls` says how it went.
func (s *Server) handleNotifyTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	user, ok := s.actingUser(w, r)
	if !ok {
		return
	}
	if s.Notify == nil {
		writeErr(w, http.StatusNotImplemented, "NO_NOTIFY", "this deployment tells nobody of anything")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"queued": s.Notify.EnqueueTest(r.Context(), user)})
}

// handleNotifyList serves GET /api/v1/notify: the queue's recent rows,
// newest first, for administrators. The message bodies stay out of the
// listing.
func (s *Server) handleNotifyList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	queue := s.requireOutbox(w)
	if queue == nil {
		return
	}
	if !s.requireAdmin(w, r, "") {
		return
	}
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 500 {
			writeErr(w, http.StatusBadRequest, "INVALID_ARG", "limit: want 1 to 500")
			return
		}
		limit = n
	}
	items, err := queue.RecentOutbox(r.Context(), limit)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		out = append(out, map[string]any{
			"id": it.ID, "event": it.Event, "repo": it.Repo, "iid": it.IID,
			"sink": it.Sink, "receiveId": it.ReceiveID, "status": it.Status,
			"attempts": it.Attempts, "nextAttempt": it.NextAttempt, "created": it.Created,
			"sentAt": it.SentAt, "lastError": it.LastError,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"notifications": out})
}
