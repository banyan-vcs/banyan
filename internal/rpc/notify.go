// notify.go — the two operations on the notification queue
// (docs/gateway/service-api.md §3.4): a test message to the caller, to
// prove the channel end to end, and the recent rows for the administrator
// who wants to know what became of a message. The queue itself is the
// metadata plane's outbox (docs/design/data-model.md §20); what fills it
// is the merge-request handlers (mergerequests.go).
package rpc

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/notify"
)

// emitFor queues what a handler just did to a merge request: the kind, the
// request, and what the message quotes — the comment or the review, and
// the author of the comment replied to. The actor is read off the request.
// Called after the service's own write succeeded, and never in its way: an
// emitter that is not wired is no-op, and one that cannot queue says so in
// the log.
func (s *Server) emitFor(r *http.Request, kind, repo string, iid int64, note, replyTo string) {
	actor := "local" // the dev plane's identity, as actingUser names it
	if s.Auth != nil {
		actor = s.Auth.Identify(r).User
	}
	s.emit(r.Context(), kind, repo, iid, actor, note, replyTo)
}

// emit queues an event for an actor the caller already knows — the
// request's caller, or the person behind a card's button.
func (s *Server) emit(ctx context.Context, kind, repo string, iid int64, actor, note, replyTo string) {
	if s.Notify == nil {
		return
	}
	s.Notify.Emit(ctx, notify.Event{Kind: kind, Repo: repo, IID: iid, Actor: actor, Note: note, ReplyTo: replyTo})
}

// CardApprove is the card's approve button (docs/gateway/service-api.md
// §3.5): the person is an account by name — the long link resolved the
// open_id — and stands behind the gate the API's own approve endpoint asks,
// push rank at the request's anchor, before the service's approval. The
// author's message is queued like any other; the error is worded for the
// person who clicked.
func (s *Server) CardApprove(ctx context.Context, user, repo string, iid int64) error {
	_, anchor, err := s.Svc.MergeRequestTarget(ctx, repo, iid)
	if err != nil {
		return err
	}
	sub := ""
	if !anchor.IsRoot() {
		sub = string(anchor)
	}
	if s.Auth != nil && !s.Auth.CanPush(auth.Identity{User: user}, repo, sub, "") {
		return errors.New("push permission required")
	}
	if err := s.Svc.ApproveMergeRequest(ctx, repo, iid, user, time.Now().Unix()); err != nil {
		return err
	}
	s.emit(ctx, notify.Approved, repo, iid, user, "", "")
	return nil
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

// handleNotifyRequeue serves POST /api/v1/notify/requeue: dead rows go
// back to the queue — the ones the body names, or every dead row when it
// names none. Administrators only: a resend is the operator's decision,
// and a row that died after a day of an outage is worth a second day once
// the outage is over.
func (s *Server) handleNotifyRequeue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	queue := s.requireOutbox(w)
	if queue == nil {
		return
	}
	if !s.requireAdmin(w, r, "") {
		return
	}
	var req struct {
		IDs []string `json:"ids"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	n, err := queue.RequeueOutbox(r.Context(), req.IDs, time.Now().Unix())
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requeued": n})
}
