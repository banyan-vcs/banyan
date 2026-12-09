package rpc

// The cluster gateway's authorization: its policy is auth.RemotePolicy,
// which decides against the snapshot a refs service serves and asks that
// service who owns a repository. These tests stand a refs service up as an
// httptest handler over the same in-memory store the server reads — the
// cluster wire in one process.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// remoteRefs is the refs service's two authorization endpoints over ms: the
// policy snapshot (the config table: four users, boss their administrator)
// and the owner question, answered off the record the way the real one does.
func remoteRefs(t *testing.T, ms *meta.MemoryMetaStore) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/authz/policy":
			_, _ = w.Write([]byte(`{"Users":{"alice":"pw","bob":"pw","boss":"pw","dana":"pw"},"Admins":["boss"]}`))
		case "/internal/authz/repo-owner":
			q := r.URL.Query()
			owner := q.Get("user") != "" && meta.RecordOwner(r.Context(), ms, q.Get("user"), q.Get("repo"))
			if q.Get("user") == "dana" && q.Get("repo") == "ledger" {
				owner = true // a rank the ledger would carry; the record alone does not
			}
			fmt.Fprintf(w, `{"owner":%t}`, owner)
		default:
			http.NotFound(w, r)
		}
	}))
}

func remoteStack(t *testing.T) (*meta.MemoryMetaStore, *httptest.Server, *httptest.Server) {
	t.Helper()
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(context.Background(), "proj", model.SHA1))
	require.NoError(t, ms.CreateRepo(context.Background(), "ledger", model.SHA1))
	refs := remoteRefs(t, ms)
	t.Cleanup(refs.Close)
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	s := NewServer(ms, objects, model.SHA1)
	s.Auth = auth.NewRemotePolicy(refs.URL)
	mux := http.NewServeMux()
	s.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	return ms, refs, hs
}

// TestManagementGatesOnARemotePolicy (T212): on the gateway role the
// administrator's gates hold as they do on the all-in-one. RemotePolicy had
// no administrator question, and the gates let every authenticated writer
// through where the policy could not answer — a developer rewrote branch
// rules, named themselves owner, renamed and deleted repositories. The
// policy answers from its snapshot now; the snapshot's administrators stand
// above the rules there as everywhere.
func TestManagementGatesOnARemotePolicy(t *testing.T) {
	_, _, hs := remoteStack(t)
	status := func(method, path, user string, body any) int {
		resp := apiAs(t, hs.URL, method, path, user, body)
		resp.Body.Close()
		return resp.StatusCode
	}
	hook := map[string]any{"id": "h1", "url": "http://127.0.0.1:9/x", "dir": "h1", "events": []string{"post-receive"}}
	// Every management write, as the policy's own messages name them.
	management := []struct {
		method, path string
		body         any
	}{
		{http.MethodPut, "/api/v1/repos/proj/branch-rules/main", map[string]any{"direct_push": "developer", "delete": "developer", "force_push": true, "approvals": 0}},
		{http.MethodPut, "/api/v1/repos/proj/force-push", map[string]bool{"enabled": true}},
		{http.MethodPut, "/api/v1/repos/proj/hooks", hook},
		{http.MethodPost, "/api/v1/repos/proj/rename", map[string]string{"to": "renamed"}},
		{http.MethodPost, "/api/v1/repack", map[string]string{"repo": "proj"}},
	}
	for _, m := range management {
		assert.Equal(t, http.StatusForbidden, status(m.method, m.path, "alice", m.body), "%s %s by a developer", m.method, m.path)
	}
	assert.Equal(t, http.StatusForbidden, status(http.MethodDelete, "/api/v1/repos/proj/branch-rules/main", "alice", nil))
	assert.Equal(t, http.StatusForbidden, status(http.MethodDelete, "/api/v1/repos/proj", "alice", nil), "a developer deletes a repository")
	assert.Equal(t, http.StatusForbidden, status(http.MethodGet, "/api/v1/cluster/nodes", "alice", nil))
	assert.Equal(t, http.StatusForbidden, status(http.MethodPost, "/api/v1/meta/backup", "alice", map[string]string{"path": t.TempDir() + "/b.db"}))

	// The first owner is an administrator's to name; a developer who asks
	// for themselves is refused by that rule's own words, and nothing is
	// recorded.
	resp := apiAs(t, hs.URL, http.MethodPut, "/api/v1/repos/proj/owner", "alice", map[string]string{"owner": "alice"})
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	var refusal struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&refusal))
	assert.Contains(t, refusal.Error.Message, "takes its first one from a service administrator")
	resp = apiAs(t, hs.URL, http.MethodGet, "/api/v1/repos/proj/owner", "alice", nil)
	var standing map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&standing))
	assert.Equal(t, "", standing["owner"], "the refused call recorded nothing")
	assert.Equal(t, "developer", standing["viewer_rank"])

	// An owner who is no administrator — by the record once the
	// administrator names them, by a rank on another repository — holds the
	// owner's writes alone: the rules and the owner, never the management.
	assert.Equal(t, http.StatusOK, status(http.MethodPut, "/api/v1/repos/proj/owner", "boss", map[string]string{"owner": "dana"}))
	for _, repo := range []string{"proj", "ledger"} {
		path := "/api/v1/repos/" + repo
		assert.Equal(t, http.StatusOK, status(http.MethodPut, path+"/branch-rules/main", "dana", map[string]string{"level": "protected"}), "%s: an owner sets a rule", repo)
		assert.Equal(t, http.StatusOK, status(http.MethodDelete, path+"/branch-rules/main", "dana", nil), "%s: an owner drops a rule", repo)
		assert.Equal(t, http.StatusForbidden, status(http.MethodPost, path+"/rename", "dana", map[string]string{"to": "x"}), "%s: an owner does not rename", repo)
		assert.Equal(t, http.StatusForbidden, status(http.MethodDelete, path, "dana", nil), "%s: an owner does not delete", repo)
		assert.Equal(t, http.StatusForbidden, status(http.MethodPut, path+"/branch-rules/main", "alice", map[string]string{"level": "protected"}), "%s: a developer still does not set rules", repo)
	}

	// The owner on the record transfers it; an owner by rank alone does not
	// hand out the first one — a repository that names no owner still takes
	// it from an administrator.
	assert.Equal(t, http.StatusOK, status(http.MethodPut, "/api/v1/repos/proj/owner", "dana", map[string]string{"owner": "dana"}), "the owner on the record transfers it")
	assert.Equal(t, http.StatusForbidden, status(http.MethodPut, "/api/v1/repos/ledger/owner", "dana", map[string]string{"owner": "dana"}), "the first owner is an administrator's to name")
	assert.Equal(t, http.StatusOK, status(http.MethodPut, "/api/v1/repos/ledger/owner", "boss", map[string]string{"owner": "dana"}))
	assert.Equal(t, http.StatusOK, status(http.MethodPut, "/api/v1/repos/ledger/owner", "dana", map[string]string{"owner": "bob"}), "and from then on it is the owner's to transfer")

	// The administrator: all of it, and above the rules.
	assert.Equal(t, http.StatusOK, status(http.MethodPut, "/api/v1/repos/proj/branch-rules/main", "boss", map[string]string{"level": "protected"}))
	assert.Equal(t, http.StatusOK, status(http.MethodPut, "/api/v1/repos/proj/force-push", "boss", map[string]bool{"enabled": true}))
	assert.Equal(t, http.StatusOK, status(http.MethodPut, "/api/v1/repos/proj/hooks", "boss", hook))
	assert.Equal(t, http.StatusOK, status(http.MethodPost, "/api/v1/repack", "boss", map[string]string{"repo": "proj"}))
	resp = apiAs(t, hs.URL, http.MethodGet, "/api/v1/cluster/nodes", "boss", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp.Body.Close()
	resp = apiAs(t, hs.URL, http.MethodGet, "/api/v1/repos/proj/owner", "boss", nil)
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&standing))
	resp.Body.Close()
	assert.Equal(t, "admin", standing["viewer_rank"])
	assert.Equal(t, http.StatusOK, status(http.MethodPost, "/api/v1/repos/proj/rename", "boss", map[string]string{"to": "renamed"}))
	assert.Equal(t, http.StatusOK, status(http.MethodDelete, "/api/v1/repos/renamed", "boss", nil))
}

// TestRemotePolicyWithoutASnapshotAdmitsNobody: a gateway that has synced
// no policy knows no credential and no administrator — every route answers
// the challenge, management or not.
func TestRemotePolicyWithoutASnapshotAdmitsNobody(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(context.Background(), "proj", model.SHA1))
	gone := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	gone.Close()
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	s := NewServer(ms, objects, model.SHA1)
	s.Auth = auth.NewRemotePolicy(gone.URL)
	mux := http.NewServeMux()
	s.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)

	resp := apiAs(t, hs.URL, http.MethodPut, "/api/v1/repos/proj/branch-rules/main", "boss", map[string]string{"level": "protected"})
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	resp.Body.Close()
	resp = apiAs(t, hs.URL, http.MethodDelete, "/api/v1/repos/proj", "boss", nil)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	resp.Body.Close()
}
