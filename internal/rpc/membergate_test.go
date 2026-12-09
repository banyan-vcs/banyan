package rpc

// The membership gates (docs/design/branch-protection.md §1, T162): a
// repository's member table and its group label are the repository owner's
// or a service administrator's to change, and a group's member table is its
// creator's or a service administrator's. An owner rank carries the power to
// protect branches, so it is not any developer's to hand out; a repository
// or a group whose record names nobody is the administrators' alone.
import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// ledgerStack is the static topology the way cmd/banyand assembles it: the
// member ledger over the token layer over the static table, all on one
// metadata plane — a stack that answers "is this the repository owner" from
// the ledger and from the repository record.
func ledgerStack(t *testing.T) (*Server, *meta.MemoryMetaStore, *httptest.Server) {
	t.Helper()
	ms := meta.NewMemoryMetaStore()
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	s := NewServer(ms, objects, model.SHA1)
	s.Auth = &auth.MemberPolicy{Inner: &auth.TokenPolicy{Inner: &auth.StaticPolicy{
		Users:     map[string]string{"alice": "pw", "bob": "pw", "carol": "pw", "dana": "pw", "boss": "pw"},
		Admins:    []string{"boss"},
		RepoState: ms,
	}, Tokens: ms}, Members: ms}
	mux := http.NewServeMux()
	s.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	return s, ms, hs
}

// gatedWorld seeds every way to own and not own. "opened" names alice on its
// record; "team" is root's by record, with bob a direct owner and carol a
// developer; "inherited" is labelled eng, where dana is the creator and an
// owner; "open" and the group "old" were made where no identity was
// recorded.
func gatedWorld(t *testing.T, ms *meta.MemoryMetaStore, hs *httptest.Server) {
	t.Helper()
	ok := func(method, path, user string, body map[string]string) {
		t.Helper()
		resp := apiAs(t, hs.URL, method, path, user, body)
		require.Equal(t, http.StatusOK, resp.StatusCode, "%s %s as %s", method, path, user)
	}
	ok(http.MethodPost, "/api/v1/repos", "alice", map[string]string{"name": "opened"})
	ok(http.MethodPost, "/api/v1/repos", "boss", map[string]string{"name": "team"})
	ok(http.MethodPut, "/api/v1/repos/team/members", "boss", map[string]string{"user": "bob", "rank": "owner"})
	ok(http.MethodPut, "/api/v1/repos/team/members", "boss", map[string]string{"user": "carol", "rank": "developer"})
	ok(http.MethodPost, "/api/v1/groups", "dana", map[string]string{"name": "eng"})
	ok(http.MethodPut, "/api/v1/groups/eng/members", "dana", map[string]string{"user": "dana", "rank": "owner"})
	ok(http.MethodPost, "/api/v1/repos", "boss", map[string]string{"name": "inherited", "group": "eng"})

	ctx := context.Background()
	require.NoError(t, ms.CreateRepo(ctx, "open", model.SHA1))
	require.NoError(t, ms.CreateGroup(ctx, meta.GroupInfo{Name: "old"}))
}

// putStatus answers the status of one membership or label write.
func putStatus(t *testing.T, hs *httptest.Server, path, user string, body map[string]string) int {
	t.Helper()
	resp := apiAs(t, hs.URL, http.MethodPut, path, user, body)
	return resp.StatusCode
}

func TestRepoMembersAreTheOwnersToChange(t *testing.T) {
	_, ms, hs := ledgerStack(t)
	gatedWorld(t, ms, hs)
	set := func(repo, user string) int {
		return putStatus(t, hs, "/api/v1/repos/"+repo+"/members", user, map[string]string{"user": "newcomer", "rank": "viewer"})
	}

	// The three ways to own: the record, a direct rank, an inherited one.
	assert.Equal(t, http.StatusOK, set("opened", "alice"), "the owner on the record")
	assert.Equal(t, http.StatusOK, set("team", "bob"), "a direct owner rank")
	assert.Equal(t, http.StatusOK, set("inherited", "dana"), "an owner rank inherited through the group")
	// The service administrator stands above them all.
	assert.Equal(t, http.StatusOK, set("team", "boss"))

	// A developer is no owner, and an owner elsewhere is none here.
	assert.Equal(t, http.StatusForbidden, set("team", "carol"))
	assert.Equal(t, http.StatusForbidden, set("opened", "bob"))
	// A repository that names no owner is the administrators' alone.
	assert.Equal(t, http.StatusForbidden, set("open", "alice"))
	assert.Equal(t, http.StatusOK, set("open", "boss"))

	// Existence answers before ownership, and reads stay any member's.
	assert.Equal(t, http.StatusNotFound, set("no-such", "carol"))
	resp := apiAs(t, hs.URL, http.MethodGet, "/api/v1/repos/team/members", "carol", nil)
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// The credential's scope still comes first: an owner on a read token is
	// no writer.
	read := mintAs(t, hs, "alice", "pw", meta.ScopeRead)
	assert.Equal(t, http.StatusForbidden, statusAs(t, hs, http.MethodPut, "/api/v1/repos/opened/members", "alice", read,
		`{"user":"newcomer","rank":"viewer"}`))
}

func TestRepoLabelIsTheOwnersToMove(t *testing.T) {
	_, ms, hs := ledgerStack(t)
	gatedWorld(t, ms, hs)
	move := func(repo, user, group string) int {
		return putStatus(t, hs, "/api/v1/repos/"+repo+"/group", user, map[string]string{"group": group})
	}

	// The label decides whose members a repository inherits, so it moves on
	// the same three answers as the member table.
	assert.Equal(t, http.StatusOK, move("opened", "alice", "eng"))
	assert.Equal(t, http.StatusOK, move("team", "bob", "eng"))
	assert.Equal(t, http.StatusOK, move("inherited", "dana", ""))
	assert.Equal(t, http.StatusOK, move("open", "boss", "eng"))

	assert.Equal(t, http.StatusForbidden, move("team", "carol", ""))
	assert.Equal(t, http.StatusForbidden, move("opened", "bob", ""))
	assert.Equal(t, http.StatusForbidden, move("open", "alice", ""))

	// An unknown repository and an unknown group are the store's 404s.
	assert.Equal(t, http.StatusNotFound, move("no-such", "carol", "eng"))
	assert.Equal(t, http.StatusNotFound, move("opened", "alice", "missing"))

	// A read token does not move a label, owner or not.
	read := mintAs(t, hs, "alice", "pw", meta.ScopeRead)
	assert.Equal(t, http.StatusForbidden, statusAs(t, hs, http.MethodPut, "/api/v1/repos/opened/group", "alice", read, `{"group":""}`))
}

func TestGroupMembersAreTheCreatorsToChange(t *testing.T) {
	_, ms, hs := ledgerStack(t)
	gatedWorld(t, ms, hs)
	set := func(group, user string) int {
		return putStatus(t, hs, "/api/v1/groups/"+group+"/members", user, map[string]string{"user": "newcomer", "rank": "viewer"})
	}

	// The group's creator holds its table the way an owner holds a
	// repository's, and the administrator stands above.
	assert.Equal(t, http.StatusOK, set("eng", "dana"))
	assert.Equal(t, http.StatusOK, set("eng", "boss"))
	// Being an owner somewhere is being nobody here.
	assert.Equal(t, http.StatusForbidden, set("eng", "alice"))
	assert.Equal(t, http.StatusForbidden, set("eng", "bob"))

	// A group that names no creator is the administrators' alone.
	assert.Equal(t, http.StatusForbidden, set("old", "dana"))
	assert.Equal(t, http.StatusOK, set("old", "boss"))

	// A group that is not there is the store's 404, not the gate's 403.
	assert.Equal(t, http.StatusNotFound, set("no-such", "alice"))
	// Reads stay any member's.
	resp := apiAs(t, hs.URL, http.MethodGet, "/api/v1/groups/eng/members", "alice", nil)
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// The creator on a read token: the ceiling comes first.
	read := mintAs(t, hs, "dana", "pw", meta.ScopeRead)
	assert.Equal(t, http.StatusForbidden, statusAs(t, hs, http.MethodPut, "/api/v1/groups/eng/members", "dana", read,
		`{"user":"newcomer","rank":"viewer"}`))
}

// TestMembershipGatesBehindAConsole runs the gates on the console-fronted
// topology: the snapshot's owner role opens the repository's table and the
// administrator opens everything, a developer gets nothing, and no group
// names a creator there — the console creates as a service.
func TestMembershipGatesBehindAConsole(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	ctx := context.Background()
	require.NoError(t, ms.CreateRepo(ctx, "proj", model.SHA1))
	require.NoError(t, ms.CreateGroup(ctx, meta.GroupInfo{Name: "eng"}))
	console := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"version":2,"admins":["boss"],"users":["owner","dev","boss"],` +
			`"repos":{"proj":{"anchors":{"":{"members":{"owner":"owner","dev":"developer"}}}}}}`))
	}))
	t.Cleanup(console.Close)
	secret := []byte("s3cret")
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	s := NewServer(ms, objects, model.SHA1)
	s.Auth = auth.NewUpstreamPolicy(console.URL, secret)
	mux := http.NewServeMux()
	s.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	signed := func(path, user, body string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPut, hs.URL+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(auth.IdentityHeaderName, auth.SignIdentity(secret, user, time.Now()))
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		return resp.StatusCode
	}
	const member = `{"user":"newcomer","rank":"viewer"}`

	assert.Equal(t, http.StatusOK, signed("/api/v1/repos/proj/members", "owner", member), "the snapshot's owner role")
	assert.Equal(t, http.StatusOK, signed("/api/v1/repos/proj/members", "boss", member))
	assert.Equal(t, http.StatusForbidden, signed("/api/v1/repos/proj/members", "dev", member))
	assert.Equal(t, http.StatusOK, signed("/api/v1/repos/proj/group", "owner", `{"group":"eng"}`))
	assert.Equal(t, http.StatusForbidden, signed("/api/v1/repos/proj/group", "dev", `{"group":""}`))

	// The group's table names no creator behind a console: the administrator's alone.
	assert.Equal(t, http.StatusOK, signed("/api/v1/groups/eng/members", "boss", member))
	assert.Equal(t, http.StatusForbidden, signed("/api/v1/groups/eng/members", "owner", member))
	assert.Equal(t, http.StatusForbidden, signed("/api/v1/groups/eng/members", "dev", member))
}

// basicTable authenticates a fixed user table for the stub policies below.
type basicTable map[string]bool

func (b basicTable) identify(r *http.Request) auth.Identity {
	user, _, ok := r.BasicAuth()
	if !ok || !b[user] {
		return auth.Identity{}
	}
	return auth.Identity{User: user}
}

// ownerOnlyPolicy answers the owner question and has no administrator
// question — the shape the cluster gateway's RemotePolicy had before it
// answered that question from its snapshot.
type ownerOnlyPolicy struct {
	auth.Service
	users basicTable
}

func (p ownerOnlyPolicy) Identify(r *http.Request) auth.Identity { return p.users.identify(r) }
func (ownerOnlyPolicy) RepoOwner(id auth.Identity, _ string) bool {
	return id.User == "alice"
}

// adminOnlyPolicy answers the administrator question and has no owner one.
type adminOnlyPolicy struct {
	auth.Service
	users basicTable
}

func (p adminOnlyPolicy) Identify(r *http.Request) auth.Identity { return p.users.identify(r) }
func (adminOnlyPolicy) CanAdmin(id auth.Identity, _ string) bool {
	return id.User == "boss"
}

// identifiedOnlyPolicy authenticates and answers neither question.
type identifiedOnlyPolicy struct {
	auth.Service
	users basicTable
}

func (p identifiedOnlyPolicy) Identify(r *http.Request) auth.Identity { return p.users.identify(r) }

// TestMembershipGatesNeedBothQuestions pins what a policy that answers only
// one of the two questions gets. Without an owner answer owners cannot be
// told apart, and the tables are the administrators'. Without an
// administrator answer the gate still knows an owner, and an owner alone:
// it has no way to place anybody else, so those are refused — that used to
// be the cluster gateway's policy, and there every authenticated writer
// passed (T212). With neither answer nobody is placed and nobody passes.
// The dev plane has no identity, so it has no gate.
func TestMembershipGatesNeedBothQuestions(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	ctx := context.Background()
	require.NoError(t, ms.CreateRepo(ctx, "proj", model.SHA1))
	require.NoError(t, ms.SetRepoOwner(ctx, "proj", "alice"))
	require.NoError(t, ms.CreateGroup(ctx, meta.GroupInfo{Name: "eng", CreatedBy: "alice"}))
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	s := NewServer(ms, objects, model.SHA1)
	mux := http.NewServeMux()
	s.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	body := map[string]string{"user": "newface", "rank": "viewer"}
	groupBody := map[string]string{"user": "newmate", "rank": "viewer"}
	users := basicTable{"alice": true, "bob": true, "boss": true}

	s.Auth = ownerOnlyPolicy{users: users}
	assert.Equal(t, http.StatusOK, putStatus(t, hs, "/api/v1/repos/proj/members", "alice", body), "the owner the answer names")
	assert.Equal(t, http.StatusForbidden, putStatus(t, hs, "/api/v1/repos/proj/members", "bob", body), "no administrator question: an owner alone passes")
	assert.Equal(t, http.StatusForbidden, putStatus(t, hs, "/api/v1/repos/proj/members", "boss", body))
	assert.Equal(t, http.StatusOK, putStatus(t, hs, "/api/v1/repos/proj/group", "alice", map[string]string{"group": "eng"}))
	assert.Equal(t, http.StatusForbidden, putStatus(t, hs, "/api/v1/repos/proj/group", "bob", map[string]string{"group": "eng"}))
	// A group's creator is on the group's record, not behind the policy's
	// owner question: alice still holds her own group.
	assert.Equal(t, http.StatusOK, putStatus(t, hs, "/api/v1/groups/eng/members", "alice", groupBody))
	assert.Equal(t, http.StatusForbidden, putStatus(t, hs, "/api/v1/groups/eng/members", "bob", groupBody))

	s.Auth = adminOnlyPolicy{users: users}
	assert.Equal(t, http.StatusForbidden, putStatus(t, hs, "/api/v1/repos/proj/members", "alice", body), "the record names alice, but nobody can tell")
	assert.Equal(t, http.StatusOK, putStatus(t, hs, "/api/v1/repos/proj/members", "boss", body))
	assert.Equal(t, http.StatusOK, putStatus(t, hs, "/api/v1/groups/eng/members", "alice", groupBody))
	assert.Equal(t, http.StatusForbidden, putStatus(t, hs, "/api/v1/groups/eng/members", "bob", groupBody))

	s.Auth = identifiedOnlyPolicy{users: users}
	for _, user := range []string{"alice", "bob", "boss"} {
		assert.Equal(t, http.StatusForbidden, putStatus(t, hs, "/api/v1/repos/proj/members", user, body), "%s: nobody is placed", user)
	}
	for _, user := range []string{"bob", "boss"} {
		assert.Equal(t, http.StatusForbidden, putStatus(t, hs, "/api/v1/groups/eng/members", user, groupBody), "%s: nobody is placed", user)
	}
	// The one thing such a gate still knows: a group's creator is on the
	// record, not behind a policy question.
	assert.Equal(t, http.StatusOK, putStatus(t, hs, "/api/v1/groups/eng/members", "alice", groupBody), "the creator, off the record")
	assert.Equal(t, http.StatusForbidden, statusAs(t, hs, http.MethodPost, "/api/v1/repos/proj/rename", "boss", "pw", `{"to":"x"}`), "an administrator's gate with no administrator")

	// The dev plane has no identity, so it has no gate.
	s.Auth = nil
	assert.Equal(t, http.StatusOK, putStatus(t, hs, "/api/v1/repos/proj/members", "", body))
	assert.Equal(t, http.StatusOK, putStatus(t, hs, "/api/v1/groups/eng/members", "", groupBody))
}
