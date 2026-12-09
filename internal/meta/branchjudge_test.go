package meta

// The judgement of one write against one rule
// (docs/design/branch-protection.md §4, T163): a table-driven sweep of the
// pure function every enforcement point asks — the three settings against
// the writer's standing and the shape of the write — and the in-memory set
// a push reads its rules into.

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/model"
)

// ruleOf builds a stored rule from its three settings: what is left out
// takes the defaults, the way the store fills them before a write.
func ruleOf(t *testing.T, directPush, del string, force bool) BranchRule {
	t.Helper()
	r := BranchRule{Repo: "r", Branch: "main", Approvals: 1, DirectPush: directPush, Delete: del, ForcePush: force}
	require.NoError(t, r.normalize())
	return r
}

func TestJudgeTable(t *testing.T) {
	defaults := ruleOf(t, "", "", false) // owner / none / false
	requestOnly := ruleOf(t, RuleNone, "", false)
	everyone := ruleOf(t, RuleDeveloper, RuleDeveloper, true)
	ownerDeletes := ruleOf(t, "", RuleOwner, false)
	mergesLoosely := ruleOf(t, RuleNone, RuleDeveloper, true)
	// Rules a developer deletes under, with no rewind allowed: whether the
	// developer could also rebuild the branch is what tells them apart.
	developersErase := ruleOf(t, RuleDeveloper, RuleDeveloper, false)
	ownerRebuilds := ruleOf(t, "", RuleDeveloper, false)
	mergesLocked := ruleOf(t, RuleNone, RuleDeveloper, false)

	advance, rewind, erase := Write{}, Write{Rewind: true}, Write{Delete: true}
	cases := []struct {
		name   string
		rule   BranchRule
		writer string
		write  Write
		want   string
	}{
		// The defaults: the owner pushes, nobody else does, nobody deletes,
		// nobody rewinds.
		{"owner advances", defaults, RuleOwner, advance, ""},
		{"developer advances", defaults, RuleDeveloper, advance, RefuseMergeRequest},
		{"nobody advances", defaults, RuleNone, advance, RefuseMergeRequest},
		{"owner rewinds", defaults, RuleOwner, rewind, RefuseForcePush},
		{"developer rewinds", defaults, RuleDeveloper, rewind, RefuseMergeRequest},
		{"owner deletes", defaults, RuleOwner, erase, RefuseDelete},
		{"developer deletes", defaults, RuleDeveloper, erase, RefuseDelete},

		// Nobody pushes a merge-request-only branch; its deletions are as
		// closed as the defaults'.
		{"owner advances onto request-only", requestOnly, RuleOwner, advance, RefuseMergeRequest},
		{"developer advances onto request-only", requestOnly, RuleDeveloper, advance, RefuseMergeRequest},
		{"owner deletes request-only", requestOnly, RuleOwner, erase, RefuseDelete},

		// A rule open to developers admits the owner too — "developer"
		// names everybody — and a permitted rewind is not a refusal.
		{"developer advances on the open rule", everyone, RuleDeveloper, advance, ""},
		{"owner advances on the open rule", everyone, RuleOwner, advance, ""},
		{"developer rewinds with leave", everyone, RuleDeveloper, rewind, ""},
		{"owner rewinds with leave", everyone, RuleOwner, rewind, ""},
		{"developer deletes with leave", everyone, RuleDeveloper, erase, ""},
		{"owner deletes with leave", everyone, RuleOwner, erase, ""},
		{"nobody advances on the open rule", everyone, RuleNone, advance, RefuseMergeRequest},
		{"nobody deletes on the open rule", everyone, RuleNone, erase, RefuseDelete},

		// "owner" on delete is the owner alone: a developer is not let in.
		{"owner deletes where owners may", ownerDeletes, RuleOwner, erase, ""},
		{"developer deletes where owners may", ownerDeletes, RuleDeveloper, erase, RefuseDelete},
		{"owner advances where owners may", ownerDeletes, RuleOwner, advance, ""},

		// The settings stand on their own: a branch nobody pushes may still
		// let its developers delete it.
		{"developer deletes a request-only branch", mergesLoosely, RuleDeveloper, erase, ""},
		{"developer advances a loose request-only branch", mergesLoosely, RuleDeveloper, advance, RefuseMergeRequest},

		// A deletion is half of a rewrite for whoever could rebuild the
		// branch: where no rewind is allowed, a developer who may delete it
		// and push it may not delete it — the next push would be any history
		// the developer likes (T220). The owner is not asked; a developer who
		// could not rebuild it deletes as the rule says; and with the rewind
		// allowed the two steps are the one the rule already permits.
		{"developer deletes what they could rebuild", developersErase, RuleDeveloper, erase, RefuseDeleteRewrite},
		{"developer deletes what only the owner rebuilds", ownerRebuilds, RuleDeveloper, erase, ""},
		{"developer deletes a branch nobody pushes", mergesLocked, RuleDeveloper, erase, ""},
		{"developer deletes with leave to rewind", everyone, RuleDeveloper, erase, ""},
		{"owner deletes what they could rebuild", developersErase, RuleOwner, erase, ""},
		{"owner deletes where developers push", ownerRebuilds, RuleOwner, erase, ""},
		{"nobody deletes what could be rebuilt", developersErase, RuleNone, erase, RefuseDelete},

		// A deletion is judged as one even when it also looks like a rewind.
		{"delete outranks rewind", defaults, RuleOwner, Write{Rewind: true, Delete: true}, RefuseDelete},
		{"a rebuilding deletion outranks rewind", developersErase, RuleDeveloper, Write{Rewind: true, Delete: true}, RefuseDeleteRewrite},

		// A writer who is nobody, or whose rank is unknown, is refused.
		{"unknown rank", defaults, "root", advance, RefuseMergeRequest},
		{"unknown rank deletes", everyone, "", erase, RefuseDelete},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.rule.Judge(tc.writer, tc.write))
		})
	}

	// Every refusal has its sentence, and an unknown one still reads as
	// protection.
	for reason, text := range map[string]string{
		RefuseMergeRequest:  "protected branch: open a merge request",
		RefuseForcePush:     "non-fast-forward: update would rewind the timeline",
		RefuseDelete:        "protected branch: deletion is blocked",
		RefuseDeleteRewrite: "protected branch: deleting it would let its history be replaced (allow force pushes, or keep deletion to the owner)",
	} {
		assert.Equal(t, text, RefusalText(reason))
	}
	assert.Equal(t, "protected branch", RefusalText("nonsense"))
}

func TestRuleSetMatchesInMemory(t *testing.T) {
	ms := NewMemoryMetaStore()
	ctx := context.Background()
	require.NoError(t, ms.PutBranchRule(ctx, BranchRule{Repo: "r", Branch: "main", Level: RuleMergeRequestOnly, Approvals: 2}))
	require.NoError(t, ms.PutBranchRule(ctx, BranchRule{
		Repo: "r", Branch: "main", Anchor: model.AnchorPath("/lib"), Level: RuleProtected, Approvals: 1}))
	require.NoError(t, ms.PutBranchRule(ctx, BranchRule{Repo: "other", Branch: "main", Level: RuleMergeRequestOnly, Approvals: 1}))

	set, err := LoadRules(ctx, ms, "r")
	require.NoError(t, err)
	// The same branch name is a different timeline on another anchor, and a
	// timeline's rule is its chain: the root's rule reaches the directory's
	// main, where it is the stricter of the two (T166).
	assert.Equal(t, RefuseMergeRequest, set.Refusal(model.RootAnchor, "main", RuleOwner, Write{}))
	assert.Equal(t, RefuseMergeRequest, set.Refusal(model.AnchorPath("/lib"), "main", RuleOwner, Write{}))
	assert.Equal(t, RefuseMergeRequest, set.Refusal(model.AnchorPath("/lib"), "main", RuleDeveloper, Write{}))
	// An unruled branch, and an anchor read off its stored form.
	assert.Equal(t, "", set.Refusal(model.RootAnchor, "feat", RuleNone, Write{Rewind: true}))
	rule, ok := set.At("", "main")
	require.True(t, ok, "an empty anchor reads as the root")
	assert.Equal(t, model.RootAnchor, rule.Anchor)

	// A metadata plane with no rule store protects nothing, and so does an
	// empty repository.
	none, err := LoadRules(ctx, nil, "r")
	require.NoError(t, err)
	assert.Equal(t, "", none.Refusal(model.RootAnchor, "main", RuleNone, Write{}))
	other, err := LoadRules(ctx, ms, "elsewhere")
	require.NoError(t, err)
	assert.Equal(t, "", other.Refusal(model.RootAnchor, "main", RuleNone, Write{}))
	assert.Equal(t, "", (*RuleSet)(nil).Refusal(model.RootAnchor, "main", RuleNone, Write{}))

	// A store that cannot be read is an error, never an empty set.
	broken := brokenRuleStore{}
	_, err = LoadRules(ctx, broken, "r")
	assert.ErrorIs(t, err, errBroken)
}

// The rule of a timeline is its chain (docs/design/branch-protection.md §3,
// T166): composed field by field to the strictest, reaching down from the
// root, never loosened by a directory.
func TestRuleSetComposesTheChain(t *testing.T) {
	ms := NewMemoryMetaStore()
	ctx := context.Background()
	put := func(anchor, branch, directPush, del string, force bool, approvals int) {
		t.Helper()
		require.NoError(t, ms.PutBranchRule(ctx, BranchRule{
			Repo: "r", Branch: branch, Anchor: model.AnchorPath(anchor),
			DirectPush: directPush, Delete: del, ForcePush: force, Approvals: approvals}))
	}
	const lib, nested, docs = model.AnchorPath("/lib"), model.AnchorPath("/lib/nested"), model.AnchorPath("/docs")
	// main: request-only at the root, the owner's in lib, wide open below it.
	put("", "main", RuleNone, RuleNone, false, 2)
	put("/lib", "main", "", "", false, 1) // the defaults: owner / none / false
	put("/lib/nested", "main", RuleDeveloper, RuleDeveloper, true, 3)
	// release: protected at the root, and in docs the owner's line again —
	// a directory cannot state none (only the root has the merge request
	// for a way in), so it narrows deletion and asks for more instead.
	put("", "release", "", "", false, 1)
	put("/docs", "release", RuleOwner, RuleDeveloper, true, 4)
	// wide: open at the root, narrowed by lib to the owner — without force
	// push, without deletions, with more approvals.
	put("", "wide", RuleDeveloper, RuleDeveloper, true, 0)
	put("/lib", "wide", RuleOwner, RuleNone, false, 5)
	// feature: in lib only.
	put("/lib", "feature", RuleDeveloper, RuleOwner, true, 0)

	set, err := LoadRules(ctx, ms, "r")
	require.NoError(t, err)

	// Each field takes the strictest of the chain: nobody pushes, nobody
	// deletes, no rewind, the largest approval count.
	main, ok := set.Effective(lib, "main")
	require.True(t, ok)
	assert.Equal(t, RuleNone, main.DirectPush)
	assert.Equal(t, RuleNone, main.Delete)
	assert.False(t, main.ForcePush)
	assert.Equal(t, 2, main.Approvals)
	assert.Equal(t, RuleMergeRequestOnly, main.Level, "the label follows the composed rule")
	deep, ok := set.Effective(nested, "main")
	require.True(t, ok)
	assert.Equal(t, RuleNone, deep.DirectPush, "a wide rule below does not loosen the root")
	assert.Equal(t, RuleNone, deep.Delete)
	assert.False(t, deep.ForcePush, "force push needs every rule's leave")
	assert.Equal(t, 3, deep.Approvals)

	// The stricter circle wins whichever anchor states it: root open and the
	// directory narrow reads as the directory's; root narrow and the
	// directory open reads as the root's. What a branch has at the root is
	// the root's rule alone.
	wide, ok := set.Effective(lib, "wide")
	require.True(t, ok)
	assert.Equal(t, RuleOwner, wide.DirectPush)
	assert.Equal(t, RuleNone, wide.Delete)
	assert.False(t, wide.ForcePush)
	assert.Equal(t, 5, wide.Approvals)
	root, ok := set.Effective(model.RootAnchor, "wide")
	require.True(t, ok)
	assert.Equal(t, RuleDeveloper, root.DirectPush)
	assert.True(t, root.ForcePush)
	assert.Equal(t, 0, root.Approvals)
	release, ok := set.Effective(docs, "release")
	require.True(t, ok)
	assert.Equal(t, RuleOwner, release.DirectPush, "the owner's line, stated at both anchors")
	assert.Equal(t, RuleNone, release.Delete, "the root closes what the directory left to developers")
	assert.False(t, release.ForcePush, "the root's no outranks the directory's yes")
	assert.Equal(t, 4, release.Approvals, "the directory asks for more")
	root, ok = set.Effective(model.RootAnchor, "release")
	require.True(t, ok)
	assert.Equal(t, RuleOwner, root.DirectPush)
	assert.Equal(t, RuleNone, root.Delete)
	assert.False(t, root.ForcePush)

	// A directory's rule governs its chain below it and nothing above.
	_, ok = set.Effective(model.RootAnchor, "feature")
	assert.False(t, ok, "the root's feature carries no rule")
	for _, a := range []model.AnchorPath{lib, nested, model.AnchorPath("/lib/nested/deeper")} {
		feature, ok := set.Effective(a, "feature")
		require.True(t, ok, "%s", a)
		assert.Equal(t, RuleDeveloper, feature.DirectPush)
		assert.Equal(t, RuleOwner, feature.Delete)
		assert.True(t, feature.ForcePush)
	}

	// The chain is what the judgement asks.
	assert.Equal(t, RefuseMergeRequest, set.Refusal(nested, "main", RuleOwner, Write{}))
	assert.Equal(t, RefuseMergeRequest, set.Refusal(lib, "wide", RuleDeveloper, Write{}))
	assert.Equal(t, "", set.Refusal(lib, "wide", RuleOwner, Write{}))
	assert.Equal(t, RefuseForcePush, set.Refusal(lib, "wide", RuleOwner, Write{Rewind: true}))
	assert.Equal(t, "", set.Refusal(nested, "release", RuleOwner, Write{}))
	assert.Equal(t, RefuseForcePush, set.Refusal(nested, "release", RuleOwner, Write{Rewind: true}))
	assert.Equal(t, RefuseDelete, set.Refusal(nested, "release", RuleDeveloper, Write{Delete: true}))
	assert.Equal(t, "", set.Refusal(docs, "release", RuleOwner, Write{}))
	assert.Equal(t, RefuseMergeRequest, set.Refusal(docs, "release", RuleDeveloper, Write{}), "the directory holds the owner's line")
	assert.Equal(t, "", set.Refusal(nested, "feature", RuleDeveloper, Write{Rewind: true}))
	assert.Equal(t, RefuseDelete, set.Refusal(nested, "feature", RuleDeveloper, Write{Delete: true}))
	assert.Equal(t, "", set.Refusal(docs, "wide", RuleDeveloper, Write{Rewind: true}))
	assert.True(t, set.Protects(nested, "main"))
	assert.False(t, set.Protects(docs, "feature"))
	assert.False(t, set.Protects(model.RootAnchor, "feature"))

	// Nothing ruled, nothing composed — and a set that was never loaded.
	_, ok = set.Effective(model.RootAnchor, "unruled")
	assert.False(t, ok)
	_, ok = (*RuleSet)(nil).Effective(nested, "main")
	assert.False(t, ok)
	assert.False(t, (*RuleSet)(nil).Protects(nested, "main"))

	// A setting no value names — a rule older than the store's checks — is
	// the strictest of its chain: nobody gets past it.
	odd := &RuleSet{rules: map[branchRuleKey]BranchRule{
		{model.RootAnchor, "odd"}: {Repo: "r", Branch: "odd", DirectPush: RuleDeveloper, Approvals: 1},
		{lib, "odd"}:              {Repo: "r", Branch: "odd", DirectPush: "whatever", Approvals: 1},
	}}
	oddRule, ok := odd.Effective(lib, "odd")
	require.True(t, ok)
	assert.Equal(t, "whatever", oddRule.DirectPush)
	assert.Equal(t, RefuseMergeRequest, odd.Refusal(lib, "odd", RuleOwner, Write{}))
	assert.Equal(t, "", odd.Refusal(model.RootAnchor, "odd", RuleOwner, Write{}))
}

var errBroken = errors.New("rules unavailable")

// brokenRuleStore fails every read.
type brokenRuleStore struct{}

func (brokenRuleStore) PutBranchRule(context.Context, BranchRule) error { return errBroken }
func (brokenRuleStore) BranchRules(context.Context, string) ([]BranchRule, error) {
	return nil, errBroken
}
func (brokenRuleStore) BranchRuleOf(context.Context, string, model.AnchorPath, string) (BranchRule, bool, error) {
	return BranchRule{}, false, errBroken
}
func (brokenRuleStore) DeleteBranchRule(context.Context, string, model.AnchorPath, string) error {
	return errBroken
}
