package meta

// Judging one write against a rule (docs/design/branch-protection.md §4).
//
// The judgement is a pure function of three things — the rule, what the
// writer does to the timeline, and where the writer stands — so every
// enforcement point (the git wire's receive-pack, the ref CAS, the commit
// and sync APIs) asks the same question and gets the same answer. Who the
// writer is gets settled before the question is asked (auth.WriteRank): the
// policy stack has already admitted the write, and a service administrator
// never reaches the table. The rule asked is the timeline's whole chain —
// its own and every ancestor anchor's, composed to the strictest (§3).

import (
	"context"

	"github.com/banyan-vcs/banyan/internal/model"
)

// Write is what a writer does to one timeline. Creating a branch and moving
// it forward sit on the same row of the table, so they are not told apart;
// a deletion is judged before anything else.
type Write struct {
	// Rewind is an update that is not a fast-forward.
	Rewind bool
	// Delete removes the timeline.
	Delete bool
}

// The reasons a rule refuses a write. They are values, not prose: the API's
// error and the git face's report line are both chosen by them.
const (
	RefuseMergeRequest  = "merge-request-required"
	RefuseForcePush     = "force-push-blocked"
	RefuseDelete        = "delete-blocked"
	RefuseDeleteRewrite = "delete-rewrites"
)

// Judge answers why a writer of rank — RuleOwner, or RuleDeveloper for
// anybody the policy admits — may not make the write on a branch under this
// rule; "" admits it. A rule names the narrowest circle that lets the
// writer in (admits), a rewind needs the rule's own leave on top of the
// push, and a writer who is nobody (RuleNone, or an unknown value) is
// refused every write.
//
// A deletion carries one more question, for a developer alone. A branch
// once deleted can be created again from any history, so whoever may delete
// it and may also push it directly can replace what it held — a rewind in
// two steps, which the rule's force push row refuses in one. Where no rewind
// is allowed, a developer who could rebuild the branch may not delete it.
// The owner is not asked: the rule is the owner's to change, so no rewrite
// is being kept from the owner by this one.
func (r BranchRule) Judge(rank string, w Write) string {
	if w.Delete {
		if !admits(r.Delete, rank) {
			return RefuseDelete
		}
		if rank == RuleDeveloper && !r.ForcePush && admits(r.DirectPush, rank) {
			return RefuseDeleteRewrite
		}
		return ""
	}
	if !admits(r.DirectPush, rank) {
		return RefuseMergeRequest
	}
	if w.Rewind && !r.ForcePush {
		return RefuseForcePush
	}
	return ""
}

// admits answers whether a rule's setting lets the writer in. The three
// values name circles that widen — nobody, the repository owner, every
// developer with the owner among them — and a writer stands at the narrowest
// circle that holds them: an owner clears "owner" and "developer" alike, a
// developer clears "developer" only.
func admits(setting, rank string) bool {
	return RuleRankVal(setting) > 0 && RuleRankVal(rank) > 0 && RuleRankVal(setting) >= RuleRankVal(rank)
}

// RefusalText is the sentence a refusal explains itself with — the same on
// the git face and in the API's message.
func RefusalText(reason string) string {
	switch reason {
	case RefuseForcePush:
		return "non-fast-forward: update would rewind the timeline"
	case RefuseDelete:
		return "protected branch: deletion is blocked"
	case RefuseDeleteRewrite:
		return "protected branch: deleting it would let its history be replaced (allow force pushes, or keep deletion to the owner)"
	case RefuseMergeRequest:
		return "protected branch: open a merge request"
	}
	return "protected branch"
}

// RuleSet is a repository's rules read once and matched in memory: a push
// reads them per push, not per ref.
type RuleSet struct {
	rules map[branchRuleKey]BranchRule
}

// LoadRules reads a repository's rules for matching. A metadata plane that
// keeps no rules answers an empty set — nothing is protected there.
func LoadRules(ctx context.Context, rs BranchRuleStore, repo string) (*RuleSet, error) {
	set := &RuleSet{rules: map[branchRuleKey]BranchRule{}}
	if rs == nil {
		return set, nil
	}
	rules, err := rs.BranchRules(ctx, repo)
	if err != nil {
		return nil, err
	}
	for _, r := range rules {
		set.rules[branchRuleKey{ruleAnchor(r.Anchor), r.Branch}] = r
	}
	return set, nil
}

// At answers the rule set on the timeline (anchor, branch).
func (set *RuleSet) At(anchor model.AnchorPath, branch string) (BranchRule, bool) {
	if set == nil {
		return BranchRule{}, false
	}
	r, ok := set.rules[branchRuleKey{ruleAnchor(anchor), branch}]
	return r, ok
}

// Effective answers the rule a write to the timeline (anchor, branch) is
// judged by (docs/design/branch-protection.md §3): the branch's rule on the
// anchor composed with its rules on every ancestor anchor, each field at its
// strictest. A rule on the root reaches the branch of that name in every
// directory — the root's view is woven from the directories, so a protection
// that stopped at the root would protect nothing — and no directory's rule
// loosens what an ancestor set. false when no anchor of the chain carries a
// rule for the branch.
func (set *RuleSet) Effective(anchor model.AnchorPath, branch string) (BranchRule, bool) {
	var eff BranchRule
	found := false
	for a := ruleAnchor(anchor); ; a = a.Parent() {
		if r, ok := set.At(a, branch); ok {
			if found {
				eff = strictest(eff, r)
			} else {
				eff, found = r, true
			}
		}
		if a.IsRoot() {
			return eff, found
		}
	}
}

// strictest composes two rules of one branch, field by field: the narrower
// circle on direct_push and on delete, force push only where both allow it,
// and the larger approval count. A setting the values do not name is the
// strictest of all — it admits nobody.
func strictest(a, b BranchRule) BranchRule {
	if RuleRankVal(b.DirectPush) < RuleRankVal(a.DirectPush) {
		a.DirectPush = b.DirectPush
	}
	if RuleRankVal(b.Delete) < RuleRankVal(a.Delete) {
		a.Delete = b.Delete
	}
	a.ForcePush = a.ForcePush && b.ForcePush
	if b.Approvals > a.Approvals {
		a.Approvals = b.Approvals
	}
	a.Level = a.levelLabel()
	return a
}

// Protects answers whether a rule is set on the timeline's chain — on the
// anchor (anchor, branch) or on any of its ancestors.
func (set *RuleSet) Protects(anchor model.AnchorPath, branch string) bool {
	_, ok := set.Effective(anchor, branch)
	return ok
}

// Refusal judges a write to the timeline (anchor, branch): the reason its
// composed rule refuses the writer, or "" when no anchor of the chain carries
// a rule for the branch or the writer clears it.
func (set *RuleSet) Refusal(anchor model.AnchorPath, branch, rank string, w Write) string {
	rule, ok := set.Effective(anchor, branch)
	if !ok {
		return ""
	}
	return rule.Judge(rank, w)
}
