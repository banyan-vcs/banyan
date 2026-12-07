package refs

// The branch rules across the cluster split
// (docs/design/branch-protection.md §1, §5). A gateway role holds
// RemoteMeta and no store of its own: a rule set through it lands on the
// refs service, reads back as the store kept it, and a malformed one keeps
// its refusal across the wire — the gateway's API answers 400 for it, not
// a server fault.
import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

func TestBranchRulesCrossTheClusterWire(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	mux := http.NewServeMux()
	NewServer(ms, Options{}).Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	ctx := t.Context()

	var rs meta.BranchRuleStore = &meta.RemoteMeta{Refs: &meta.RefsClient{BaseURL: hs.URL, HTTP: hs.Client()}}
	require.NoError(t, rs.PutBranchRule(ctx, meta.BranchRule{Repo: "r", Branch: "main"}))
	require.NoError(t, rs.PutBranchRule(ctx, meta.BranchRule{Repo: "r", Anchor: "/lib", Branch: "main",
		DirectPush: meta.RuleDeveloper, ForcePush: true, Approvals: 2}))
	require.NoError(t, rs.PutBranchRule(ctx, meta.BranchRule{Repo: "r", Branch: "stage"}))

	// What reads back is what the store kept: the settings it fills in, on
	// the root anchor, whichever way the caller spells it.
	main := meta.BranchRule{Repo: "r", Branch: "main", Level: meta.RuleProtected, Anchor: model.RootAnchor,
		DirectPush: meta.RuleOwner, Delete: meta.RuleNone}
	rule, has, err := rs.BranchRuleOf(ctx, "r", "", "main")
	require.NoError(t, err)
	require.True(t, has)
	require.Equal(t, main, rule, "an empty anchor reads the root")
	rule, has, err = rs.BranchRuleOf(ctx, "r", model.RootAnchor, "main")
	require.NoError(t, err)
	require.True(t, has)
	require.Equal(t, main, rule)
	lib := meta.BranchRule{Repo: "r", Anchor: "/lib", Branch: "main", Level: meta.RuleProtected,
		DirectPush: meta.RuleDeveloper, Delete: meta.RuleNone, ForcePush: true, Approvals: 2}
	rule, has, err = rs.BranchRuleOf(ctx, "r", "/lib", "main")
	require.NoError(t, err)
	require.True(t, has)
	require.Equal(t, lib, rule)
	_, has, err = rs.BranchRuleOf(ctx, "r", "/lib", "stage")
	require.NoError(t, err)
	require.False(t, has, "a rule on the root's stage is not /lib's")

	// The whole set, anchor-then-branch sorted — and the refs service's own
	// store is where it lies.
	stage := main
	stage.Branch = "stage"
	rules, err := rs.BranchRules(ctx, "r")
	require.NoError(t, err)
	require.Equal(t, []meta.BranchRule{main, stage, lib}, rules)
	own, has, err := ms.BranchRuleOf(ctx, "r", "/lib", "main")
	require.NoError(t, err)
	require.True(t, has, "the rule is the refs service's to keep")
	require.Equal(t, lib, own)

	// A malformed rule keeps its refusal, the store's sentence with it, and
	// writes nothing.
	err = rs.PutBranchRule(ctx, meta.BranchRule{Repo: "r", Branch: "bad name"})
	require.ErrorIs(t, err, meta.ErrBranchRuleInvalid)
	err = rs.PutBranchRule(ctx, meta.BranchRule{Repo: "r", Branch: "rel", DirectPush: meta.RuleNone, Approvals: 0})
	require.ErrorIs(t, err, meta.ErrBranchRuleInvalid)
	require.Contains(t, err.Error(), "at least one approval")
	_, has, err = ms.BranchRuleOf(ctx, "r", model.RootAnchor, "rel")
	require.NoError(t, err)
	require.False(t, has)

	// Removal is the store's as well, and a rule that is not there is no error.
	require.NoError(t, rs.DeleteBranchRule(ctx, "r", "/lib", "main"))
	require.NoError(t, rs.DeleteBranchRule(ctx, "r", "", "nope"))
	_, has, err = ms.BranchRuleOf(ctx, "r", "/lib", "main")
	require.NoError(t, err)
	require.False(t, has)

	// A refs service that is gone is an error, never an empty set: a gateway
	// reading it refuses the write rather than wave it through unruled.
	hs.Close()
	_, err = rs.BranchRules(ctx, "r")
	require.Error(t, err, "an unreachable refs service must not answer the rules")
}
