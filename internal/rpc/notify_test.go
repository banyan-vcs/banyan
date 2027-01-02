package rpc

// The notification queue behind the JSON face (docs/gateway/service-api.md
// §3.4; T288 in docs/operations/testing.md): the merge-request handlers
// queue what they do, the test message reaches the caller's bindings, and
// the administrator reads the queue.
// No worker runs here — the rows are read straight off the plane.
import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/feishu"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/notify"
)

// wireNotify puts an emitter over the stack's plane with one app sink.
// Its client points at a closed port: nothing delivers in these tests.
func wireNotify(t *testing.T, s *Server, ms *meta.MemoryMetaStore) {
	t.Helper()
	n := 0
	s.Notify = &notify.Emitter{
		Outbox: ms, MergeRequests: ms, Identities: ms, WebURL: "https://banyan.example.com",
		Sinks: []notify.Sink{&notify.AppSink{Provider: "feishu", ChatID: "oc_team", Client: feishu.New("cli_1", "sec", "http://127.0.0.1:1")}},
		NewID: func() string {
			n++
			return fmt.Sprintf("%08d", n)
		},
	}
	for _, id := range []meta.Identity{
		{Provider: "feishu", ExternalID: "on_a", User: "alice", OpenID: "ou_alice", Name: "Alice", Created: 1, Updated: 1},
		{Provider: "feishu", ExternalID: "on_b", User: "boss", OpenID: "ou_boss", Name: "Boss", Created: 1, Updated: 1},
	} {
		require.NoError(t, ms.PutIdentity(t.Context(), id))
	}
}

// queued reads the queue oldest first, as "event sink→receiver".
func queued(t *testing.T, hsURL string) []string {
	t.Helper()
	resp := apiAs(t, hsURL, http.MethodGet, "/api/v1/notify?limit=500", "boss", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out struct {
		Notifications []struct {
			ID        string `json:"id"`
			Event     string `json:"event"`
			Repo      string `json:"repo"`
			IID       int64  `json:"iid"`
			Sink      string `json:"sink"`
			ReceiveID string `json:"receiveId"`
			Status    string `json:"status"`
		} `json:"notifications"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	var lines []string
	for i := len(out.Notifications) - 1; i >= 0; i-- { // newest first on the wire
		n := out.Notifications[i]
		lines = append(lines, fmt.Sprintf("%s %s→%s", n.Event, n.Sink, n.ReceiveID))
		if n.Status != meta.OutboxPending || n.Repo != "r" && n.Event != "test" {
			t.Errorf("row %+v", n)
		}
	}
	return lines
}

// TestMergeRequestEventsAreQueued walks the review flow with an emitter
// wired: opening and merging reach the group, the acts on somebody's
// request reach its author, a reply reaches the one answered, and nobody
// hears of their own act.
func TestMergeRequestEventsAreQueued(t *testing.T) {
	s, ms, hs := newAuthStack(t)
	wireNotify(t, s, ms)
	seedMergeRequestRepo(t, s, hs.URL)

	// boss comments; alice replies to boss; boss approves, then reviews.
	first := apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos/r/merge-requests/1/comments",
		"boss", map[string]any{"body": "looks good"})
	require.Equal(t, http.StatusCreated, first.StatusCode)
	var head struct {
		ID int64 `json:"id"`
	}
	require.NoError(t, json.NewDecoder(first.Body).Decode(&head))
	reply := apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos/r/merge-requests/1/comments",
		"alice", map[string]any{"body": "thanks", "parent_id": head.ID})
	require.Equal(t, http.StatusCreated, reply.StatusCode)
	approve := apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos/r/merge-requests/1/approve", "boss", nil)
	require.Equal(t, http.StatusOK, approve.StatusCode)
	review := apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos/r/merge-requests/1/review",
		"boss", map[string]any{"verdict": "approve", "body": "lgtm"})
	require.Equal(t, http.StatusCreated, review.StatusCode)
	// The author merges: the group hears, the author does not.
	merge := apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos/r/merge-requests/1/merge", "alice", nil)
	require.Equal(t, http.StatusOK, merge.StatusCode)

	assert.Equal(t, []string{
		"mr.created feishu:feishu→oc_team",
		"mr.commented feishu:feishu→ou_alice",
		"mr.commented feishu:feishu→ou_boss",
		"mr.approved feishu:feishu→ou_alice",
		"mr.reviewed feishu:feishu→ou_alice",
		"mr.merged feishu:feishu→oc_team",
	}, queued(t, hs.URL))

	// The listing carries the row's state and what the message was about.
	resp := apiAs(t, hs.URL, http.MethodGet, "/api/v1/notify", "boss", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out struct {
		Notifications []map[string]any `json:"notifications"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	require.Len(t, out.Notifications, 6) // well inside the default page
	top := out.Notifications[0]
	assert.Equal(t, "mr.merged", top["event"])
	assert.Equal(t, "r", top["repo"])
	assert.EqualValues(t, 1, top["iid"])
	assert.EqualValues(t, 0, top["attempts"])
	assert.EqualValues(t, 0, top["sentAt"])
	assert.Equal(t, "", top["lastError"])
	assert.NotContains(t, top, "payload", "the message body stays out of the listing")

	// A refused act queues nothing: the author's own request-changes is
	// the service's refusal, before any message.
	refused := apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos/r/merge-requests/1/review",
		"alice", map[string]any{"verdict": "request-changes"})
	assert.Equal(t, http.StatusBadRequest, refused.StatusCode)
	assert.Len(t, queued(t, hs.URL), 6)
}

// TestMergeRequestEventsAreQuietUnwired: without an emitter the handlers
// behave exactly as before and the queue stays empty.
func TestMergeRequestEventsAreQuietUnwired(t *testing.T) {
	s, _, hs := newAuthStack(t)
	seedMergeRequestRepo(t, s, hs.URL)
	resp := apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos/r/merge-requests/1/approve", "boss", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, queued(t, hs.URL))
}

// TestNotifyEndpoints: the test message counts what it queued for the
// caller's bindings; the listing is the administrators', bounded; and a
// deployment without the queue answers 501 on both.
func TestNotifyEndpoints(t *testing.T) {
	s, ms, hs := newAuthStack(t)

	// Anonymous: 401 on all three.
	for _, path := range []string{"/api/v1/notify", "/api/v1/notify/test", "/api/v1/notify/requeue"} {
		resp, err := http.Post(hs.URL+path, "application/json", nil)
		require.NoError(t, err)
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, path)
		resp.Body.Close()
	}
	// Unwired: the test message has no emitter to queue through (501); the
	// listing reads the plane anyway — empty.
	status, body := ssoCall(t, hs.URL, http.MethodPost, "/api/v1/notify/test", "alice", "pw", nil)
	require.Equal(t, http.StatusNotImplemented, status)
	assert.Equal(t, "NO_NOTIFY", errCode(body))
	assert.Empty(t, queued(t, hs.URL))

	wireNotify(t, s, ms)
	// Both are bound: one message each, addressed to their app identity;
	// the answer counts, it does not deliver.
	for _, user := range []string{"alice", "boss"} {
		status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/notify/test", user, "pw", nil)
		require.Equal(t, http.StatusAccepted, status)
		assert.EqualValues(t, 1, body["queued"], user)
	}
	assert.Equal(t, []string{"test feishu:feishu→ou_alice", "test feishu:feishu→ou_boss"}, queued(t, hs.URL))

	// The listing is for administrators; the page is bounded.
	denied := apiAs(t, hs.URL, http.MethodGet, "/api/v1/notify", "alice", nil)
	assert.Equal(t, http.StatusForbidden, denied.StatusCode)
	for _, limit := range []string{"0", "501", "abc", "-1"} {
		bad := apiAs(t, hs.URL, http.MethodGet, "/api/v1/notify?limit="+limit, "boss", nil)
		assert.Equal(t, http.StatusBadRequest, bad.StatusCode, "limit="+limit)
	}
	one := apiAs(t, hs.URL, http.MethodGet, "/api/v1/notify?limit=1", "boss", nil)
	require.Equal(t, http.StatusOK, one.StatusCode)
	var page struct {
		Notifications []struct {
			ReceiveID string `json:"receiveId"`
		} `json:"notifications"`
	}
	require.NoError(t, json.NewDecoder(one.Body).Decode(&page))
	require.Len(t, page.Notifications, 1)
	assert.Equal(t, "ou_boss", page.Notifications[0].ReceiveID, "newest first")

	// Methods: the two operations are a GET and a POST.
	wrong := apiAs(t, hs.URL, http.MethodPost, "/api/v1/notify", "boss", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, wrong.StatusCode)
	wrong = apiAs(t, hs.URL, http.MethodGet, "/api/v1/notify/test", "boss", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, wrong.StatusCode)

	// Dead rows go back — the administrator's call, by id or all at once;
	// a row that is not dead is not touched, before or after.
	for _, id := range []string{"00000002", "00000001"} {
		require.NoError(t, ms.FinishOutbox(t.Context(), id, meta.OutboxResult{Status: meta.OutboxDead, Error: "230013", At: 1}))
	}
	statusOf := func() map[string]string {
		page := apiAs(t, hs.URL, http.MethodGet, "/api/v1/notify", "boss", nil)
		require.Equal(t, http.StatusOK, page.StatusCode)
		var list struct {
			Notifications []map[string]any `json:"notifications"`
		}
		require.NoError(t, json.NewDecoder(page.Body).Decode(&list))
		out := map[string]string{}
		for _, n := range list.Notifications {
			out[n["id"].(string)], _ = n["status"].(string)
		}
		return out
	}
	denied = apiAs(t, hs.URL, http.MethodPost, "/api/v1/notify/requeue", "alice", map[string]any{"ids": []string{"00000002"}})
	assert.Equal(t, http.StatusForbidden, denied.StatusCode)
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/notify/requeue", "boss", "pw", map[string]any{"ids": []string{"00000002"}})
	require.Equal(t, http.StatusOK, status)
	assert.EqualValues(t, 1, body["requeued"])
	if got := statusOf(); got["00000002"] != meta.OutboxPending || got["00000001"] != meta.OutboxDead {
		t.Errorf("after naming one row the rows are %v, want 00000002 pending and 00000001 dead", got)
	}
	// Naming it again counts nothing: it is no longer dead.
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/notify/requeue", "boss", "pw", map[string]any{"ids": []string{"00000002"}})
	require.Equal(t, http.StatusOK, status)
	assert.EqualValues(t, 0, body["requeued"])
	// No id names every dead row.
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/notify/requeue", "boss", "pw", map[string]any{})
	require.Equal(t, http.StatusOK, status)
	assert.EqualValues(t, 1, body["requeued"])
	if got := statusOf(); got["00000002"] != meta.OutboxPending || got["00000001"] != meta.OutboxPending {
		t.Errorf("after the requeue the rows are %v, want both pending", got)
	}
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/notify/requeue", "boss", "pw", map[string]any{})
	require.Equal(t, http.StatusOK, status)
	assert.EqualValues(t, 0, body["requeued"], "nothing is dead any more")
	wrong = apiAs(t, hs.URL, http.MethodGet, "/api/v1/notify/requeue", "boss", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, wrong.StatusCode)

	// A plane without the queue: the listing answers 501 before its gate.
	// (The test message is the emitter's, and the emitter carries its own
	// queue — see the package's tests.)
	bare := &Server{Meta: noOutbox{ms}, Objects: s.Objects, Algo: s.Algo, Svc: s.Svc, Auth: s.Auth, Notify: s.Notify}
	mux := http.NewServeMux()
	bare.Register(mux)
	plain := httptest.NewServer(mux)
	t.Cleanup(plain.Close)
	status, body = ssoCall(t, plain.URL, http.MethodGet, "/api/v1/notify", "boss", "pw", nil)
	assert.Equal(t, http.StatusNotImplemented, status)
	assert.Equal(t, "NO_NOTIFY", errCode(body))
	status, body = ssoCall(t, plain.URL, http.MethodPost, "/api/v1/notify/requeue", "boss", "pw", nil)
	assert.Equal(t, http.StatusNotImplemented, status)
	assert.Equal(t, "NO_NOTIFY", errCode(body))
}

// TestCardApprove: the card's approve button stands behind the API's own
// gate and approves through the service — the author's message is queued
// like any other; the author's own click, a click on a closed request and a
// click by someone without push rank each answer the reason, and queue
// nothing.
func TestCardApprove(t *testing.T) {
	s, ms, hs := newAuthStack(t)
	wireNotify(t, s, ms)
	seedMergeRequestRepo(t, s, hs.URL) // alice's !1
	ctx := t.Context()
	var store meta.MergeRequestStore = ms

	require.NoError(t, s.CardApprove(ctx, "bob", "r", 1))
	if who, err := store.ListApprovals(ctx, "r", 1); err != nil || !slices.Equal(who, []string{"bob"}) {
		t.Errorf("approvals = %v, %v; want bob", who, err)
	}
	assert.Equal(t, []string{"mr.created feishu:feishu→oc_team", "mr.approved feishu:feishu→ou_alice"}, queued(t, hs.URL))

	// The author, a closed request, and a stranger to the repository.
	err := s.CardApprove(ctx, "alice", "r", 1)
	require.ErrorContains(t, err, "cannot approve")
	if _, err := s.Svc.CloseMergeRequest(ctx, "r", 1, 1); err != nil {
		t.Fatal(err)
	}
	err = s.CardApprove(ctx, "bob", "r", 1)
	require.ErrorContains(t, err, "!1 is closed")
	inner := s.Auth
	s.Auth = denyPush{inner}
	err = s.CardApprove(ctx, "bob", "r", 1)
	require.EqualError(t, err, "push permission required")
	s.Auth = inner
	err = s.CardApprove(ctx, "bob", "r", 99)
	require.ErrorIs(t, err, meta.ErrMergeRequestUnknown)
	assert.Len(t, queued(t, hs.URL), 2, "a refused click queues nothing")

	// Without an emitter the approval still lands; the message is what
	// goes missing.
	s.Notify = nil
	if _, err := s.Svc.ReopenMergeRequest(ctx, "r", 1, 2); err != nil {
		t.Fatal(err)
	}
	require.NoError(t, s.CardApprove(ctx, "boss", "r", 1))
	if n := len(queued(t, hs.URL)); n != 2 {
		t.Errorf("unwired, the queue grew to %d", n)
	}
}

// denyPush is the policy of a repository the user may not write to.
type denyPush struct{ auth.Service }

func (d denyPush) CanPush(auth.Identity, string, string, string) bool { return false }

// noOutbox hides the plane's queue from the server.
type noOutbox struct{ meta.MetaStore }
