package rpc

// The groups API face (docs/design/data-model.md §15): create with the
// repo-creation rank, the list carrying the assignment table, the label
// endpoints (the repository owner's or a service administrator's), delete
// clearing assignments.
import (
	"encoding/json"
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

func getGroups(t *testing.T, hsURL, user string) (groups []string, repoGroups map[string]string) {
	t.Helper()
	resp := apiAs(t, hsURL, http.MethodGet, "/api/v1/groups", user, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out struct {
		Groups []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			CreatedBy   string `json:"createdBy"`
		} `json:"groups"`
		RepoGroups map[string]string `json:"repoGroups"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	names := make([]string, 0, len(out.Groups))
	for _, g := range out.Groups {
		names = append(names, g.Name)
	}
	return names, out.RepoGroups
}

func TestGroupEndpoints(t *testing.T) {
	_, _, hs := newAuthStack(t)

	// Create rides the repo-creation rank: a member can, a bad name bounces.
	resp := apiAs(t, hs.URL, http.MethodPost, "/api/v1/groups", "alice", map[string]string{"name": "eng", "description": "engineering"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp = apiAs(t, hs.URL, http.MethodPost, "/api/v1/groups", "boss", map[string]string{"name": "a/b"})
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	resp = apiAs(t, hs.URL, http.MethodPost, "/api/v1/groups", "boss", map[string]string{"name": "eng"})
	assert.Equal(t, http.StatusConflict, resp.StatusCode, "duplicate group is CONFLICT_GROUP")

	// Creation with a group label is all-or-nothing: an unknown group rolls
	// the half-created repo back.
	resp = apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos", "boss", map[string]string{"name": "svc", "group": "eng"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp = apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos", "boss", map[string]string{"name": "orphan", "group": "missing"})
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	resp = apiAs(t, hs.URL, http.MethodGet, "/api/v1/repos/orphan/group", "boss", nil)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "rolled-back repo is gone")

	// The list carries groups (sorted) and the assignment table.
	names, repoGroups := getGroups(t, hs.URL, "alice")
	assert.Equal(t, []string{"eng"}, names)
	assert.Equal(t, "eng", repoGroups["svc"])

	// The label move is the repository owner's — boss, by the record — or
	// a service administrator's: alice, a member and no owner, is refused
	// and the label stays; an unknown repo 404s, an unknown group 404s.
	resp = apiAs(t, hs.URL, http.MethodPut, "/api/v1/repos/svc/group", "alice", map[string]string{"group": ""})
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "a member who is no owner does not move the label")
	_, repoGroups = getGroups(t, hs.URL, "boss")
	assert.Equal(t, "eng", repoGroups["svc"], "the refused move changed nothing")
	resp = apiAs(t, hs.URL, http.MethodPut, "/api/v1/repos/svc/group", "boss", map[string]string{"group": ""})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, repoGroups = getGroups(t, hs.URL, "boss")
	assert.NotContains(t, repoGroups, "svc")
	resp = apiAs(t, hs.URL, http.MethodPut, "/api/v1/repos/svc/group", "boss", map[string]string{"group": "eng"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp = apiAs(t, hs.URL, http.MethodGet, "/api/v1/repos/svc/group", "alice", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var label struct {
		Repo  string `json:"repo"`
		Group string `json:"group"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&label))
	assert.Equal(t, "eng", label.Group)
	resp = apiAs(t, hs.URL, http.MethodPut, "/api/v1/repos/no-such/group", "boss", map[string]string{"group": "eng"})
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	resp = apiAs(t, hs.URL, http.MethodPut, "/api/v1/repos/no-such/group", "alice", map[string]string{"group": "eng"})
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "existence answers before ownership")
	resp = apiAs(t, hs.URL, http.MethodPut, "/api/v1/repos/svc/group", "boss", map[string]string{"group": "missing"})
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	// Deleting the group clears its assignments in the same breath.
	resp = apiAs(t, hs.URL, http.MethodDelete, "/api/v1/groups/eng", "alice", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, repoGroups = getGroups(t, hs.URL, "boss")
	assert.NotContains(t, repoGroups, "svc", "delete must clear assignments")
	resp = apiAs(t, hs.URL, http.MethodDelete, "/api/v1/groups/eng", "boss", nil)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// TestGroupDeleteIsTheCreatorsToCall (T209): deleting a group clears its
// member table and the labels that made repositories inherit it, so a
// repository governed only through the group is ungoverned from the next
// request on — anybody's to read and push. Deletion therefore sits behind
// the member table's own gate: the group's creator or a service
// administrator. A developer with write rank, owner rank in the group
// included, is refused and nothing changes.
func TestGroupDeleteIsTheCreatorsToCall(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	s := NewServer(ms, objects, model.SHA1)
	// The production stack: the member ledger over the static table. bob is
	// a plain developer, boss the deployment administrator.
	s.Auth = &auth.MemberPolicy{Inner: &auth.StaticPolicy{
		Users:  map[string]string{"alice": "pw", "bob": "pw", "boss": "pw"},
		Admins: []string{"boss"},
	}, Members: ms}
	mux := http.NewServeMux()
	s.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)

	// alice makes the group and labels a repository with it; the group's
	// members are what governs that repository — it has no direct members.
	resp := apiAs(t, hs.URL, http.MethodPost, "/api/v1/groups", "alice", map[string]string{"name": "eng"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp = apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos", "alice", map[string]string{"name": "svc", "group": "eng"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp = apiAs(t, hs.URL, http.MethodPut, "/api/v1/groups/eng/members", "alice", map[string]string{"user": "bob", "rank": "owner"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, repoGroups := getGroups(t, hs.URL, "bob")
	require.Equal(t, "eng", repoGroups["svc"], "the repository is governed through the group")

	// bob: write rank, owner rank in the group, not its creator.
	resp = apiAs(t, hs.URL, http.MethodDelete, "/api/v1/groups/eng", "bob", nil)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	var refusal struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&refusal))
	assert.Equal(t, "FORBIDDEN", refusal.Error.Code)
	assert.Contains(t, refusal.Error.Message, "the group's creator or an administrator")

	// The refused call changed nothing: the group, the label and the
	// inherited grant all stand.
	names, repoGroups := getGroups(t, hs.URL, "bob")
	assert.Equal(t, []string{"eng"}, names)
	assert.Equal(t, "eng", repoGroups["svc"])
	resp = apiAs(t, hs.URL, http.MethodGet, "/api/v1/repos/svc/members", "bob", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var members struct {
		Members []struct {
			User     string `json:"user"`
			Rank     string `json:"rank"`
			ViaGroup string `json:"viaGroup"`
		} `json:"members"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&members))
	require.Len(t, members.Members, 1)
	assert.Equal(t, "bob", members.Members[0].User)
	assert.Equal(t, "eng", members.Members[0].ViaGroup)

	// Anonymous never gets past the authentication gate.
	req, err := http.NewRequest(http.MethodDelete, hs.URL+"/api/v1/groups/eng", nil)
	require.NoError(t, err)
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	// The creator may, and the administrator may for a group they did not
	// make; an unknown group answers 404 for both.
	resp = apiAs(t, hs.URL, http.MethodPost, "/api/v1/groups", "alice", map[string]string{"name": "ops"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp = apiAs(t, hs.URL, http.MethodDelete, "/api/v1/groups/eng", "alice", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp = apiAs(t, hs.URL, http.MethodDelete, "/api/v1/groups/ops", "boss", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, repoGroups = getGroups(t, hs.URL, "bob")
	assert.NotContains(t, repoGroups, "svc", "the creator's delete clears the labels")
	resp = apiAs(t, hs.URL, http.MethodDelete, "/api/v1/groups/ops", "boss", nil)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}
