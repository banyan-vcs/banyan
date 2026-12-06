package refs

// The repository-owner question across the cluster split
// (docs/design/branch-protection.md §1, §6). A gateway role holds
// RemoteMeta and RemotePolicy and no member store of its own: the owner
// it records rides the meta wire, and the owner question goes to the refs
// service, which reads the ledger and the record fresh every time.
import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

func TestRepoOwnerCrossesTheClusterWire(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	srv := NewServer(ms, Options{})
	mux := http.NewServeMux()
	srv.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	ctx := t.Context()

	remote := &meta.RemoteMeta{Refs: &meta.RefsClient{BaseURL: hs.URL, HTTP: hs.Client()}}
	require.NoError(t, remote.CreateRepo(ctx, "opened", model.SHA1))
	require.NoError(t, remote.SetRepoOwner(ctx, "opened", "alice"))
	info, err := remote.GetRepo(ctx, "opened")
	require.NoError(t, err)
	require.Equal(t, "alice", info.Owner, "the owner crosses the get-repo wire")
	require.NoError(t, remote.SetRepoOwner(ctx, "opened", "alice")) // same value again
	require.NoError(t, remote.CreateRepo(ctx, "team", model.SHA1))
	repos, err := remote.ListRepos(ctx)
	require.NoError(t, err)
	owners := map[string]string{}
	for _, r := range repos {
		owners[r.ID] = r.Owner
	}
	require.Equal(t, map[string]string{"opened": "alice", "team": ""}, owners, "the owner crosses the list-repos wire")
	err = remote.SetRepoOwner(ctx, "nope", "alice")
	require.ErrorIs(t, err, meta.ErrRepoNotFound, "an unknown repository keeps its sentinel across the wire")

	// The ledger side lives on the refs service's own store: a direct
	// owner, a developer, and an owner inherited through a group.
	require.NoError(t, ms.CreateGroup(ctx, meta.GroupInfo{Name: "eng", CreatedBy: "alice", CreatedAt: 1}))
	require.NoError(t, ms.SetRepoGroup(ctx, "team", "eng"))
	require.NoError(t, ms.SetGroupMember(ctx, "eng", meta.Member{User: "dana", Rank: meta.RankOwner, AddedBy: "alice", AddedAt: 1}))
	require.NoError(t, ms.SetRepoMember(ctx, "team", meta.Member{User: "bob", Rank: meta.RankOwner, AddedBy: "dana", AddedAt: 1}))
	require.NoError(t, ms.SetRepoMember(ctx, "team", meta.Member{User: "carol", Rank: meta.RankDeveloper, AddedBy: "dana", AddedAt: 1}))

	policy := auth.NewRemotePolicy(hs.URL)
	ask := func(user, repo string) bool {
		return policy.RepoOwner(auth.Identity{User: user}, repo)
	}
	require.True(t, ask("alice", "opened"), "the repository record names the owner")
	require.True(t, ask("bob", "team"), "a direct owner rank owns the repository")
	require.True(t, ask("dana", "team"), "an owner rank inherited through the group owns it too")
	require.False(t, ask("carol", "team"), "a developer does not own the repository")
	require.False(t, ask("bob", "opened"), "a ledger row elsewhere owns nothing here")
	require.False(t, ask("alice", "nope"), "an unknown repository has no owner")
	require.False(t, ask("", "opened"), "the anonymous identity owns nothing")

	// A refs service that is gone answers no owner.
	hs.Close()
	require.False(t, ask("alice", "opened"), "an unreachable refs service must not answer an owner")
}
