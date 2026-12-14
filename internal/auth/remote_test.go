package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/banyan-vcs/banyan/internal/clusterauth"
)

// TestRemotePolicyAnswersTheAdminQuestion (T212): the gateway's policy
// answers the administrator question off the snapshot the refs service
// serves — the same answer the all-in-one's static policy gives — and with
// no snapshot it gives none. Without this answer the management gates saw a
// policy that could not place an administrator and refused everyone they
// could not place; before that they waved every authenticated writer
// through.
func TestRemotePolicyAnswersTheAdminQuestion(t *testing.T) {
	serving := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Users":{"alice":"pw","boss":"pw"},"Admins":["boss"]}`))
	}))
	t.Cleanup(serving.Close)
	snapshotted := NewRemotePolicy(serving.URL)
	assert.True(t, snapshotted.CanAdmin(Identity{User: "boss"}, ""), "the snapshot's administrator")
	assert.True(t, snapshotted.CanAdmin(Identity{User: "boss"}, "any-repo"), "an empty repo or a name alike")
	assert.False(t, snapshotted.CanAdmin(Identity{User: "alice"}, ""), "a user of the table, no administrator")
	assert.False(t, snapshotted.CanAdmin(Identity{}, ""), "anonymous")

	// The writer's standing follows: the administrator stands above the
	// rules on the gateway as on the all-in-one.
	admin, rank := WriteRank(snapshotted, Identity{User: "boss"}, "proj")
	assert.True(t, admin)
	assert.Equal(t, "developer", rank)
	_, rank = WriteRank(snapshotted, Identity{User: "alice"}, "proj")
	assert.Equal(t, "developer", rank)

	gone := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	gone.Close()
	assert.False(t, NewRemotePolicy(gone.URL).CanAdmin(Identity{User: "boss"}, ""), "no snapshot: no administrator")
	assert.False(t, (&RemotePolicy{}).CanAdmin(Identity{User: "boss"}, ""), "no client: nothing is asked")
}

// TestRemotePolicyCarriesTheToken (T221): both questions the gateway puts
// to the refs service — the policy snapshot and the owner of a repository —
// ride with the cluster token the refs service asks for
// (docs/storage/ha.md §9). Without it no answer arrives, and the policy
// stays as it was.
func TestRemotePolicyCarriesTheToken(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/authz/policy", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Users":{"alice":"pw"},"Admins":["boss"]}`))
	})
	mux.HandleFunc("/internal/authz/repo-owner", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("user") == "alice" {
			_, _ = w.Write([]byte(`{"owner":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"owner":false}`))
	})
	refs := httptest.NewServer(clusterauth.Token("cluster-secret").Guard(mux))
	t.Cleanup(refs.Close)

	bare := NewRemotePolicy(refs.URL)
	assert.False(t, bare.CanAdmin(Identity{User: "boss"}, ""), "refused at the surface: no snapshot")
	assert.False(t, bare.RepoOwner(Identity{User: "alice"}, "proj"), "refused at the surface: no owner")

	// Set after the policy was built, the way the gateway role sets it.
	bare.Token = "cluster-secret"
	assert.True(t, bare.CanAdmin(Identity{User: "boss"}, ""), "the snapshot arrived")
	assert.True(t, bare.RepoOwner(Identity{User: "alice"}, "proj"))
	assert.False(t, bare.RepoOwner(Identity{User: "carol"}, "proj"))
}
