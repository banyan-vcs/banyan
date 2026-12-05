package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// firstPushPolicy is the static policy the way banyand wires it: the
// metadata plane behind it, main and release protected.
func firstPushPolicy(ms meta.RepoStateReader) *StaticPolicy {
	return &StaticPolicy{
		Users:             map[string]string{"alice": "a", "admin": "x"},
		Admins:            []string{"admin"},
		ProtectedBranches: []string{"main", "release"},
		RepoState:         ms,
	}
}

// failingState is a metadata plane that cannot be read — the fail-closed
// leg of the first-push exception. It answers the repo row and fails on the
// timelines, or fails on both.
type failingState struct {
	timelinesFail bool
}

func (f failingState) GetRepo(_ context.Context, repo string) (meta.RepoInfo, error) {
	if f.timelinesFail {
		return meta.RepoInfo{ID: repo}, nil
	}
	return meta.RepoInfo{}, errors.New("meta down")
}

func (f failingState) ListAllTimelines(context.Context, string) ([]model.Timeline, error) {
	return nil, errors.New("meta down")
}

func TestStaticProtectedBranchFirstPush(t *testing.T) {
	ctx := context.Background()
	ms := meta.NewMemoryMetaStore()
	p := firstPushPolicy(ms)
	alice, admin := Identity{User: "alice"}, Identity{User: "admin"}
	require.NoError(t, ms.CreateRepo(ctx, "fresh", model.SHA1))

	assert.False(t, p.CanPush(alice, "fresh", "", "release"),
		"a listed name that is not the default branch is admin-only, empty or not")
	assert.True(t, p.CanPush(alice, "fresh", "", "main"),
		"an empty repository takes its first push from any writer")
	assert.True(t, p.CanPush(admin, "fresh", "", "release"))

	// The first commit lands: the branch closes.
	head := model.Timeline{Repo: "fresh", Anchor: model.RootAnchor, Name: "main"}
	require.NoError(t, ms.CASHead(ctx, head, "", "c0ffee"))
	assert.False(t, p.CanPush(alice, "fresh", "", "main"),
		"from the first commit on the branch is admin-only")
	assert.True(t, p.CanPush(admin, "fresh", "", "main"))

	// A repository that started on another branch is not empty either: the
	// exemption is the repository's first commit, not the branch's.
	require.NoError(t, ms.CreateRepo(ctx, "sideways", model.SHA1))
	require.NoError(t, ms.CASHead(ctx, model.Timeline{Repo: "sideways", Anchor: model.RootAnchor, Name: "dev"}, "", "c0ffee"))
	assert.False(t, p.CanPush(alice, "sideways", "", "main"))

	// The default branch is whatever the repo row says.
	require.NoError(t, ms.CreateRepo(ctx, "trunk", model.SHA1))
	require.NoError(t, ms.SetDefaultBranch(ctx, "trunk", "trunk"))
	assert.True(t, p.CanPush(alice, "trunk", "", "trunk"))
	assert.False(t, p.CanPush(alice, "trunk", "", "main"), "main is an ordinary listed name here")
}

func TestStaticProtectedBranchFirstPushFailsClosed(t *testing.T) {
	ctx := context.Background()
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(ctx, "quiet", model.SHA1))
	p := firstPushPolicy(ms)
	alice, admin := Identity{User: "alice"}, Identity{User: "admin"}

	assert.False(t, p.CanPush(alice, "missing", "", "main"), "an unknown repository is not an empty one")

	p.RepoState = failingState{}
	assert.False(t, p.CanPush(alice, "quiet", "", "main"), "the repo row cannot be read")
	p.RepoState = failingState{timelinesFail: true}
	assert.False(t, p.CanPush(alice, "quiet", "", "main"), "the timelines cannot be read")

	p.RepoState = nil
	assert.False(t, p.CanPush(alice, "quiet", "", "main"), "unwired: the rule is admin-only, as before")
	assert.True(t, p.CanPush(admin, "quiet", "", "main"), "admins never consult the store")
}

// The exception sits inside the stack: whoever the outer decorators admit
// is a writer — a read-scoped token never is, a developer of a governed
// repository is.
func TestStaticProtectedBranchFirstPushUnderTheStack(t *testing.T) {
	ctx := context.Background()
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(ctx, "team", model.SHA1))
	require.NoError(t, ms.SetRepoMember(ctx, "team", meta.Member{User: "alice", Rank: meta.RankDeveloper, AddedBy: "admin"}))
	inner := firstPushPolicy(ms)
	p := &MemberPolicy{Inner: &TokenPolicy{Inner: inner, Tokens: ms}, Members: ms}

	read := Identity{User: "alice", Scope: meta.ScopeRead}
	write := Identity{User: "alice", Scope: meta.ScopeWrite}
	assert.False(t, p.CanPush(read, "team", "", "main"), "a read token cannot push, first commit or not")
	assert.True(t, p.CanPush(write, "team", "", "main"), "a developer of the repository makes its first commit")
	assert.False(t, p.CanPush(Identity{User: "bob"}, "team", "", "main"), "a non-member is not admitted at all")

	require.NoError(t, ms.CASHead(ctx, model.Timeline{Repo: "team", Anchor: model.RootAnchor, Name: "main"}, "", "c0ffee"))
	assert.False(t, p.CanPush(write, "team", "", "main"))
}
