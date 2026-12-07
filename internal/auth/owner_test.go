package auth

// The repository-owner question under each topology
// (docs/design/branch-protection.md §1, §6): the static stack reads the
// member ledger and the repository record, the console-fronted gateway
// reads the owner role out of its snapshot, and the cluster gateway asks
// the refs service. Every one owes the same answer for the same world —
// a service administrator is no owner by this answer, they outrank the
// rules elsewhere; the anonymous identity owns nothing.
import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// ownerWorld seeds one metadata plane with every way to own — or not own —
// a repository: an owner on the record, a direct owner rank, an owner rank
// inherited through a group, a plain developer, and an ungoverned
// repository nobody recorded.
func ownerWorld(t *testing.T) *meta.MemoryMetaStore {
	t.Helper()
	ms := meta.NewMemoryMetaStore()
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		require.NoError(t, err)
	}
	must(ms.CreateRepo(ctx, "opened", model.SHA1))
	must(ms.SetRepoOwner(ctx, "opened", "alice"))
	must(ms.CreateRepo(ctx, "team", model.SHA1))
	must(ms.SetRepoMember(ctx, "team", meta.Member{User: "bob", Rank: meta.RankOwner, AddedBy: "alice", AddedAt: 1}))
	must(ms.SetRepoMember(ctx, "team", meta.Member{User: "carol", Rank: meta.RankDeveloper, AddedBy: "alice", AddedAt: 1}))
	must(ms.CreateRepo(ctx, "inherited", model.SHA1))
	must(ms.CreateGroup(ctx, meta.GroupInfo{Name: "eng", CreatedBy: "alice", CreatedAt: 1}))
	must(ms.SetRepoGroup(ctx, "inherited", "eng"))
	must(ms.SetGroupMember(ctx, "eng", meta.Member{User: "dana", Rank: meta.RankOwner, AddedBy: "alice", AddedAt: 1}))
	must(ms.CreateRepo(ctx, "open", model.SHA1))
	return ms
}

// ownerMatrix is the answer every topology owes for the same world.
var ownerMatrix = []struct {
	user, repo string
	owner      bool
}{
	{"alice", "opened", true},   // the repository record
	{"bob", "team", true},       // a direct owner rank
	{"dana", "inherited", true}, // an owner rank inherited through the group
	{"carol", "team", false},    // a developer
	{"alice", "open", false},    // ungoverned, nobody recorded
	{"root", "opened", false},   // a service administrator is no owner here
	{"alice", "nope", false},    // an unknown repository
	{"", "opened", false},       // the anonymous identity
}

func askOwner(t *testing.T, svc Service, user, repo string) bool {
	t.Helper()
	oc, ok := svc.(OwnerChecker)
	require.True(t, ok, "%T does not answer the owner question", svc)
	return oc.RepoOwner(Identity{User: user}, repo)
}

func TestRepoOwnerStaticStack(t *testing.T) {
	ms := ownerWorld(t)
	static := &StaticPolicy{Admins: []string{"root"}, RepoState: ms}
	// The production shape cmd/banyand assembles: keys over the member
	// ledger over directory rules over tokens over the static table.
	stack := Service(&KeyPolicy{Inner: &MemberPolicy{Inner: &SubtreeRulePolicy{
		Inner: &TokenPolicy{Inner: static, Tokens: ms}, Rules: ms}, Members: ms}, Keys: ms})
	for _, tt := range ownerMatrix {
		assert.Equal(t, tt.owner, askOwner(t, stack, tt.user, tt.repo),
			"%s owns %s through the whole stack", tt.user, tt.repo)
	}

	// The bare static policy holds the record half alone.
	assert.True(t, askOwner(t, static, "alice", "opened"))
	assert.False(t, askOwner(t, static, "bob", "team"), "the ledger is not the static policy's to read")

	// The answer ignores a credential's scope: the gate that acts on it
	// applies the ceiling, as every other gate does.
	tokens := &TokenPolicy{Inner: static, Tokens: ms}
	assert.True(t, tokens.RepoOwner(Identity{User: "alice", Scope: meta.ScopeRead}, "opened"))

	// No metadata plane wired: nothing to read, no owner.
	assert.False(t, askOwner(t, &StaticPolicy{}, "alice", "opened"))
}

// ledgerOnly hides everything of a metadata plane but its member ledger.
type ledgerOnly struct{ meta.MemberStore }

// innerOwnerStub stands for a base policy that owns an owner source of its
// own; it answers for one identity and one repository.
type innerOwnerStub struct{ Service }

func (innerOwnerStub) RepoOwner(id Identity, repo string) bool {
	return id.User == "eve" && repo == "elsewhere"
}

func TestRepoOwnerStackWithoutAStaticBase(t *testing.T) {
	ms := ownerWorld(t)

	// The SSO stacks keep no repository records in their base policy: the
	// member policy reads the record half off the metadata plane it holds.
	sso := Service(&MemberPolicy{Inner: &MultiSSO{}, Members: ms})
	for _, tt := range []struct {
		user, repo string
		owner      bool
	}{
		{"alice", "opened", true},
		{"bob", "team", true},
		{"carol", "team", false},
		{"alice", "open", false},
	} {
		assert.Equal(t, tt.owner, askOwner(t, sso, tt.user, tt.repo), "%s owns %s under an SSO base", tt.user, tt.repo)
	}

	// A ledger that is nothing but a ledger answers its own half and
	// leaves the rest to the inner policy.
	split := Service(&MemberPolicy{Inner: innerOwnerStub{}, Members: ledgerOnly{ms}})
	assert.True(t, askOwner(t, split, "bob", "team"), "the ledger half")
	assert.False(t, askOwner(t, split, "alice", "opened"), "no record to read here")
	assert.True(t, askOwner(t, split, "eve", "elsewhere"), "the inner policy's own answer")
}

func TestRepoOwnerConsoleSnapshot(t *testing.T) {
	// Snapshot v2: a project owner and a developer at the root anchor, and
	// an owner at a directory anchor — a directory owner is not the
	// repository's.
	console := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"version":2,"admins":["root"],"users":["owner","dev","dirowner","root"],` +
			`"repos":{"proj":{"anchors":{"":{"members":{"owner":"owner","dev":"developer"}},` +
			`"lib":{"members":{"dirowner":"owner"}}}}}}`))
	}))
	t.Cleanup(console.Close)
	up := NewUpstreamPolicy(console.URL, nil)
	for _, tt := range []struct {
		user, repo string
		owner      bool
	}{
		{"owner", "proj", true},
		{"dev", "proj", false},
		{"dirowner", "proj", false},
		{"root", "proj", false}, // an instance administrator without the role
		{"owner", "unknown", false},
		{"", "proj", false},
	} {
		assert.Equal(t, tt.owner, askOwner(t, up, tt.user, tt.repo), "%s owns %s by the console snapshot", tt.user, tt.repo)
	}
}

func TestRepoOwnerRemoteFailsClosed(t *testing.T) {
	gone := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	refsURL := gone.URL
	gone.Close()
	remote := NewRemotePolicy(refsURL)
	assert.False(t, askOwner(t, remote, "alice", "opened"), "an unreachable refs service answers no owner")
	bare := &RemotePolicy{}
	assert.False(t, bare.RepoOwner(Identity{User: "alice"}, "opened"), "without an HTTP client nothing is asked")
}

func TestConsoleFronted(t *testing.T) {
	console := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(console.Close)
	assert.True(t, ConsoleFronted(NewUpstreamPolicy(console.URL, nil)))
	assert.False(t, ConsoleFronted(&StaticPolicy{}))
	assert.False(t, ConsoleFronted(&MemberPolicy{Inner: &StaticPolicy{}, Members: ownerWorld(t)}))
	assert.False(t, ConsoleFronted(NewRemotePolicy(console.URL)))
}

// adminOnlyStub answers the administrator question and nothing else — the
// shape of an SSO base with no member ledger over it.
type adminOnlyStub struct{ Service }

func (adminOnlyStub) CanAdmin(id Identity, _ string) bool { return id.User == "root" }

// The writer's standing under each shape of policy (T163): the production
// stack raises owners and lifts administrators, a policy with only one of
// the two questions answers that one alone, and the dev plane makes
// everybody a developer.
func TestWriteRank(t *testing.T) {
	ms := ownerWorld(t)
	stack := Service(&MemberPolicy{Inner: &TokenPolicy{Inner: &StaticPolicy{Admins: []string{"root"}, RepoState: ms}, Tokens: ms}, Members: ms})
	for _, tt := range []struct {
		user, repo string
		admin      bool
		rank       string
	}{
		{"alice", "opened", false, meta.RuleOwner},   // the record
		{"bob", "team", false, meta.RuleOwner},       // a direct owner rank
		{"dana", "inherited", false, meta.RuleOwner}, // an inherited one
		{"carol", "team", false, meta.RuleDeveloper}, // a developer
		{"alice", "open", false, meta.RuleDeveloper}, // ungoverned, nobody recorded
		{"root", "opened", true, meta.RuleDeveloper}, // a service administrator
		{"root", "nowhere", true, meta.RuleDeveloper},
	} {
		admin, rank := WriteRank(stack, Identity{User: tt.user}, tt.repo)
		assert.Equal(t, tt.admin, admin, "%s admin on %s", tt.user, tt.repo)
		assert.Equal(t, tt.rank, rank, "%s rank on %s", tt.user, tt.repo)
	}

	// Only the owner question (the cluster gateway's RemotePolicy): the
	// answer is an owner or a developer, never an administrator.
	ownerOnly := Service(innerOwnerStub{})
	admin, rank := WriteRank(ownerOnly, Identity{User: "eve"}, "elsewhere")
	assert.False(t, admin)
	assert.Equal(t, meta.RuleOwner, rank)
	_, rank = WriteRank(ownerOnly, Identity{User: "root"}, "elsewhere")
	assert.Equal(t, meta.RuleDeveloper, rank)

	// Only the administrator question (an SSO base without a ledger): the
	// owner of a record cannot be told from a developer.
	_, rank = WriteRank(adminOnlyStub{}, Identity{User: "alice"}, "opened")
	assert.Equal(t, meta.RuleDeveloper, rank)
	admin, _ = WriteRank(adminOnlyStub{}, Identity{User: "root"}, "opened")
	assert.True(t, admin)

	// The dev plane: no policy, no identity, everybody a developer.
	admin, rank = WriteRank(nil, Identity{}, "opened")
	assert.False(t, admin)
	assert.Equal(t, meta.RuleDeveloper, rank)
}
