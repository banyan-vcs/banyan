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

// unreadableState is a metadata plane that cannot be read.
type unreadableState struct{}

func (unreadableState) GetRepo(context.Context, string) (meta.RepoInfo, error) {
	return meta.RepoInfo{}, errors.New("meta down")
}

func (unreadableState) ListAllTimelines(context.Context, string) ([]model.Timeline, error) {
	return nil, errors.New("meta down")
}

// T169 (docs/design/branch-protection.md §7): the deployment-level list is
// gone, and with it the first-push exception that read the repository
// state. No branch name is protected at the policy layer — main is answered
// like any other name, before the first commit and after it alike — and
// the answer never consults the metadata plane. A rule on the branch is
// what protects it, asked at the enforcement point after this says yes.
func TestNoBranchNameIsProtected(t *testing.T) {
	ctx := context.Background()
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(ctx, "fresh", model.SHA1))
	inner := &StaticPolicy{
		Users:     map[string]string{"alice": "a", "admin": "x"},
		Admins:    []string{"admin"},
		RepoState: ms,
	}
	// The stack the way banyand wires it: the member ledger outside the
	// token layer, the same metadata plane behind both.
	p := &MemberPolicy{Inner: &TokenPolicy{Inner: inner, Tokens: ms}, Members: ms}
	writer := Identity{User: "alice"}

	// An empty repository takes any branch from any admitted writer.
	for _, branch := range []string{"main", "release", "release/2", "dev"} {
		assert.True(t, p.CanPush(writer, "fresh", "", branch), "an empty repository takes %s from any writer", branch)
	}
	// The first commit lands and nothing closes: the second is the first
	// one's equal.
	head := model.Timeline{Repo: "fresh", Anchor: model.RootAnchor, Name: "main"}
	require.NoError(t, ms.CASHead(ctx, head, "", "c0ffee"))
	assert.True(t, p.CanPush(writer, "fresh", "", "main"), "the second commit on main")
	assert.True(t, p.CanPush(Identity{User: "bob"}, "fresh", "", "main"), "a writer who owns nothing and rules nothing")

	// The repository state is not asked for a push: unwired or unreadable,
	// the answer stands (before T169 an unreadable plane closed main).
	inner.RepoState = nil
	assert.True(t, p.CanPush(writer, "fresh", "", "main"), "no metadata plane behind the policy")
	inner.RepoState = unreadableState{}
	assert.True(t, p.CanPush(writer, "fresh", "", "main"), "a metadata plane that cannot be read")
	inner.RepoState = ms

	// What still refuses is the policy's own business, unchanged.
	assert.False(t, p.CanPush(Identity{}, "fresh", "", "main"), "the anonymous")
	assert.False(t, p.CanPush(Identity{User: "alice", Scope: meta.ScopeRead}, "fresh", "", "main"), "a read-scoped token")
	assert.False(t, p.CanPush(writer, "fresh", "", "admin/wip"), "someone else's personal branch")
}
