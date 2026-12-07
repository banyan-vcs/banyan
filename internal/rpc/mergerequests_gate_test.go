package rpc

// The merge's rank gate reads the target's rule
// (docs/design/branch-protection.md §5). A rule store that cannot be read
// is an error, never a pass — the rule every direct write already keeps
// (ruleRefusal): read as "no rule" here, a merge into a protected branch
// would clear the rank gate as an ordinary branch.
import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// unreadableRules is a metadata plane whose rule reads fail. The
// capability interfaces embed, so the server's other assertions still find
// the store.
type unreadableRules struct {
	meta.MetaStore
	meta.MergeRequestStore
	meta.BranchRuleStore
}

func (m *unreadableRules) BranchRuleOf(context.Context, string, model.AnchorPath, string) (meta.BranchRule, bool, error) {
	return meta.BranchRule{}, false, errors.New("rules: the store is away")
}

func TestMergeRefusesWhenTheRuleStoreCannotBeRead(t *testing.T) {
	s, ms, hs := newAuthStack(t)
	iid := seedMergeRequestRepo(t, s, hs.URL)
	ctx := context.Background()
	require.NoError(t, ms.PutBranchRule(ctx, meta.BranchRule{Repo: "r", Branch: "main", Approvals: 1}))

	// The JSON face's gate reads through the server's metadata plane; the
	// service behind it keeps the real one, so the refusal is the gate's.
	s.Meta = &unreadableRules{MetaStore: ms, MergeRequestStore: ms, BranchRuleStore: ms}
	resp := apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos/r/merge-requests/1/merge", "alice", nil)
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&env))
	require.Contains(t, env.Error.Message, "the store is away")

	// Nothing was reserved and nothing landed.
	got, err := ms.MergeRequestByIID(ctx, "r", iid)
	require.NoError(t, err)
	require.Equal(t, meta.MergeRequestStateOpen, got.State)
}
