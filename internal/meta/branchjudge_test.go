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

		// A deletion is judged as one even when it also looks like a rewind.
		{"delete outranks rewind", defaults, RuleOwner, Write{Rewind: true, Delete: true}, RefuseDelete},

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
		RefuseMergeRequest: "protected branch: open a merge request",
		RefuseForcePush:    "non-fast-forward: update would rewind the timeline",
		RefuseDelete:       "protected branch: deletion is blocked",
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
	// The same branch name is a different timeline on another anchor: the
	// root's rule is closed, the directory's is the owner's.
	assert.Equal(t, RefuseMergeRequest, set.Refusal(model.RootAnchor, "main", RuleOwner, Write{}))
	assert.Equal(t, "", set.Refusal(model.AnchorPath("/lib"), "main", RuleOwner, Write{}))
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
