package auth

// CanFetchAll answers what CanFetch answers at the root anchor, repository
// by repository, over the whole decorated stack (T214) — and it reads the
// member ledger once for the list where the per-repository form reads it
// once per repository.
import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// countedMembers is the memory ledger behind two counters: singles counts
// the per-repository reads, batches the list reads.
type countedMembers struct {
	*meta.MemoryMetaStore
	singles, batches int
}

func (c *countedMembers) MemberRank(ctx context.Context, user, repo string) (string, bool, error) {
	c.singles++
	return c.MemoryMetaStore.MemberRank(ctx, user, repo)
}

func (c *countedMembers) MemberRanks(ctx context.Context, user string, repos []string) (map[string]string, error) {
	c.batches++
	return c.MemoryMetaStore.MemberRanks(ctx, user, repos)
}

// perRepositoryOnly answers MemberStore and nothing more: the shape of a
// store that has no bulk read. The interface is embedded by name so the
// counter's MemberRanks is not promoted with it.
type perRepositoryOnly struct {
	meta.MemberStore
	ledger *countedMembers
}

func (p *perRepositoryOnly) MemberRank(ctx context.Context, user, repo string) (string, bool, error) {
	return p.ledger.MemberRank(ctx, user, repo)
}

// brokenBulkStore errors on both reads.
type brokenBulkStore struct{ brokenMemberStore }

func (brokenBulkStore) MemberRanks(context.Context, string, []string) (map[string]string, error) {
	return nil, context.DeadlineExceeded
}

func TestCanFetchAllMatchesCanFetch(t *testing.T) {
	ledger := &countedMembers{MemoryMetaStore: meta.NewMemoryMetaStore()}
	ctx := context.Background()
	//        ledger                  rule at the root
	// team   group eng: alice owner  —
	//               bob viewer
	// skunk  carol developer         alice alone
	// vault  —                      dana alone
	// open   —                      —
	for _, repo := range []string{"team", "skunk", "vault", "open"} {
		require.NoError(t, ledger.CreateRepo(ctx, repo, model.SHA1))
	}
	require.NoError(t, ledger.CreateGroup(ctx, meta.GroupInfo{Name: "eng", CreatedBy: "x", CreatedAt: 1}))
	require.NoError(t, ledger.SetRepoGroup(ctx, "team", "eng"))
	require.NoError(t, ledger.SetGroupMember(ctx, "eng", meta.Member{User: "alice", Rank: meta.RankOwner}))
	require.NoError(t, ledger.SetGroupMember(ctx, "eng", meta.Member{User: "bob", Rank: meta.RankViewer}))
	require.NoError(t, ledger.SetRepoMember(ctx, "skunk", meta.Member{User: "carol", Rank: meta.RankDeveloper}))
	require.NoError(t, ledger.SetSubtreeRule(ctx, "skunk", meta.SubtreeRule{Path: "/", Users: []string{"alice"}}))
	require.NoError(t, ledger.SetSubtreeRule(ctx, "vault", meta.SubtreeRule{Path: "/", Users: []string{"dana"}}))

	// The production shape (cmd/banyand's decorateAuth): keys over the
	// member ledger over directory rules over tokens over the static table.
	stackWith := func(members meta.MemberStore) Service {
		static := &StaticPolicy{
			Users:  map[string]string{"alice": "pw", "bob": "pw", "carol": "pw", "dana": "pw", "root": "pw"},
			Admins: []string{"root"},
		}
		return Service(&KeyPolicy{Inner: &MemberPolicy{Inner: &SubtreeRulePolicy{
			Inner: &TokenPolicy{Inner: static, Tokens: ledger.MemoryMetaStore}, Rules: ledger.MemoryMetaStore},
			Members: members}, Keys: ledger.MemoryMetaStore})
	}

	repos := []string{"team", "skunk", "vault", "open", "nowhere"}
	users := []string{"alice", "bob", "carol", "dana", "root"}
	stack := stackWith(ledger)
	for _, user := range users {
		id := Identity{User: user}
		got := stack.(FetchAll).CanFetchAll(id, repos)
		assert.Len(t, got, len(repos), "%s: every repository asked is answered", user)
		for _, repo := range repos {
			assert.Equal(t, stack.CanFetch(id, repo, ""), got[repo], "%s fetches %s", user, repo)
		}
	}
	assert.False(t, stack.(FetchAll).CanFetchAll(Identity{}, repos)["open"], "the anonymous identity fetches nothing")
	assert.Empty(t, stack.(FetchAll).CanFetchAll(Identity{User: "alice"}, nil), "nothing asked, nothing answered")

	// The ledger is read once for the list, and not once per repository.
	ledger.singles, ledger.batches = 0, 0
	stack.(FetchAll).CanFetchAll(Identity{User: "alice"}, repos)
	assert.Equal(t, 1, ledger.batches, "one list read")
	assert.Zero(t, ledger.singles, "no per-repository read")

	// A store without the bulk read: the same answers, the ledger asked
	// once per repository.
	slow := stackWith(&perRepositoryOnly{MemberStore: ledger.MemoryMetaStore, ledger: ledger})
	for _, user := range users {
		id := Identity{User: user}
		got := slow.(FetchAll).CanFetchAll(id, repos)
		assert.Len(t, got, len(repos), "%s: every repository asked is answered, one at a time", user)
		for _, repo := range repos {
			assert.Equal(t, slow.CanFetch(id, repo, ""), got[repo], "%s fetches %s, one repository at a time", user, repo)
		}
	}
	ledger.singles, ledger.batches = 0, 0
	slow.(FetchAll).CanFetchAll(Identity{User: "alice"}, repos)
	assert.Equal(t, len(repos), ledger.singles, "the ledger is read once per repository")
	assert.Zero(t, ledger.batches, "this store has no bulk read")

	// A ledger that cannot be read fails closed, repository by repository,
	// and still lets an administrator through — as CanFetch does.
	broken := Service(&MemberPolicy{Inner: &StaticPolicy{
		Users:  map[string]string{"alice": "pw", "root": "pw"},
		Admins: []string{"root"},
	}, Members: brokenBulkStore{}})
	got := broken.(FetchAll).CanFetchAll(Identity{User: "alice"}, []string{"team", "open"})
	assert.Equal(t, map[string]bool{"team": false, "open": false}, got)
	got = broken.(FetchAll).CanFetchAll(Identity{User: "root"}, []string{"team", "open"})
	assert.Equal(t, map[string]bool{"team": true, "open": true}, got, "the administrator is not ranked by the ledger")
}
