package meta

// Branch protection rules in the metadata plane (docs/design/branch-protection.md
// §2). A rule is keyed (repo, anchor, branch) and carries four settings:
// who may push the branch directly, who may delete it, whether a
// non-fast-forward update may land, and how many approvals a merge into it
// needs. They stand on their own — a deletion asks two of them together
// (Judge): whoever could delete the branch and push it directly can
// replace what it held, so where no rewind is allowed that developer does
// not delete it. Like the merge request ledger it is cluster state — the
// push gates read it in the same process as the writers, no snapshot sync —
// and BranchRuleStore is deliberately NOT part of the MetaStore composite:
// consumers type-assert (meta.(BranchRuleStore)) so a store without rules
// still satisfies that. A gateway role answers it over the refs RPC
// (refsclient.go), so its gates read the same rules.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/banyan-vcs/banyan/internal/model"
)

// The ranks a rule can name for direct_push and delete. A rule names the
// widest circle it admits — "developer" lets every developer in, the
// repository owner included — so this is NOT the member rank order, where
// owner outranks developer.
const (
	RuleNone      = "none"
	RuleOwner     = "owner"
	RuleDeveloper = "developer"
)

// The two-level label the JSON surface speaks. It is derived — a rule is
// merge-request-only exactly when nobody may push the branch directly — and
// it is accepted as the write-side shorthand for the four settings.
const (
	RuleProtected        = "protected"
	RuleMergeRequestOnly = "merge-request-only"
)

// RuleRankVal answers a rule rank's ordering: none < owner < developer.
// Unknown values sort below none.
func RuleRankVal(rank string) int {
	switch rank {
	case RuleDeveloper:
		return 2
	case RuleOwner:
		return 1
	case RuleNone:
		return 0
	default:
		return -1
	}
}

// ErrBranchRuleInvalid is the store-level validation refusal — client input,
// not a server fault, so the JSON surface translates it to INVALID_ARG
// rather than INTERNAL.
var ErrBranchRuleInvalid = errors.New("invalid branch rule")

// BranchRule is one branch's protection entry on one anchor. The defaults
// (an unset setting) are the owner pushes, nobody deletes, no force push,
// one approval — a fresh rule protects without locking everybody out.
//
// The JSON shape is the contract's BranchRule (api/proto/banyan/v1,
// docs/design/branch-protection.md §8): anchor and the three settings ride
// every answer, and level stays on the wire as the derived label and as the
// two-level shorthand a PUT still accepts.
type BranchRule struct {
	Repo       string           `json:"repo"`
	Branch     string           `json:"branch"`
	Level      string           `json:"level"` // derived label: protected | merge-request-only
	Approvals  int              `json:"approvals"`
	Anchor     model.AnchorPath `json:"anchor"`
	DirectPush string           `json:"direct_push"`
	Delete     string           `json:"delete"`
	ForcePush  bool             `json:"force_push"`
}

// DefaultRuleApprovals is what a rule's approvals take when nothing says
// otherwise (docs/design/branch-protection.md §2): one, so a change needs a
// second person. The table default and the two-level backfill say the same
// count.
const DefaultRuleApprovals = 1

// DefaultBranchRule is a rule before anything is said for it. The store
// fills the settings whose zero value is not a setting of its own
// (direct_push, delete), but a count of zero is — "no approval needed" — so
// it cannot tell an unset approvals from a stated one: the count is what
// this adds. Every writer that means the default starts from here, and a
// rule made by any door protects the same on every store.
func DefaultBranchRule(repo string, anchor model.AnchorPath, branch string) BranchRule {
	return BranchRule{
		Repo:      repo,
		Anchor:    anchor,
		Branch:    branch,
		Approvals: DefaultRuleApprovals,
	}
}

// levelLabel derives the two-level label: a branch nobody may push directly
// is merge-request-only, everything else reads as protected.
func (r BranchRule) levelLabel() string {
	if r.DirectPush == RuleNone {
		return RuleMergeRequestOnly
	}
	return RuleProtected
}

// Valid is normalize on a copy: the check without the fill.
func (r BranchRule) Valid() error { return r.normalize() }

// normalize fills what a rule leaves unset and refuses what it gets wrong.
// Both stores run it before the write, so the level shorthand means the same
// on every backend and no reader meets a half-set rule.
func (r *BranchRule) normalize() error {
	if r.Repo == "" || r.Branch == "" {
		return fmt.Errorf("%w: repo and branch required", ErrBranchRuleInvalid)
	}
	if strings.ContainsAny(r.Branch, " \t\n") || strings.HasPrefix(r.Branch, "-") {
		return fmt.Errorf("%w: malformed branch name", ErrBranchRuleInvalid)
	}
	anchor, err := model.ParseAnchorPath(string(r.Anchor))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBranchRuleInvalid, err)
	}
	r.Anchor = anchor
	// An empty direct_push takes the level shorthand; a stated one must
	// agree with the label when the caller sent that too.
	switch r.DirectPush {
	case "":
		switch r.Level {
		case "", RuleProtected:
			r.DirectPush = RuleOwner
		case RuleMergeRequestOnly:
			r.DirectPush = RuleNone
		default:
			return fmt.Errorf("%w: level must be protected|merge-request-only", ErrBranchRuleInvalid)
		}
	case RuleNone, RuleOwner, RuleDeveloper:
	default:
		return fmt.Errorf("%w: direct_push must be none|owner|developer", ErrBranchRuleInvalid)
	}
	if r.Delete == "" {
		r.Delete = RuleNone
	} else if RuleRankVal(r.Delete) < 0 {
		return fmt.Errorf("%w: delete must be none|owner|developer", ErrBranchRuleInvalid)
	}
	if r.Approvals < 0 || r.Approvals > 9 {
		return fmt.Errorf("%w: approvals must be 0..9", ErrBranchRuleInvalid)
	}
	label := r.levelLabel()
	// A merge-request-only rule with no approval behind it would be a gate
	// nobody holds — the count is the level's only barrier.
	if label == RuleMergeRequestOnly && r.Approvals == 0 {
		return fmt.Errorf("%w: merge-request-only needs at least one approval", ErrBranchRuleInvalid)
	}
	if r.Level != "" && r.Level != label {
		return fmt.Errorf("%w: level %q contradicts direct_push %q", ErrBranchRuleInvalid, r.Level, r.DirectPush)
	}
	// A rule that lets nobody push directly has the merge request for its
	// way in, and only the root's branches have merge requests. On a
	// directory timeline it would freeze the branch for everyone but the
	// administrators (docs/design/branch-protection.md §3).
	if anchor != model.RootAnchor && r.DirectPush == RuleNone {
		return fmt.Errorf("%w: direct_push none belongs at the root, where a merge request is the way in", ErrBranchRuleInvalid)
	}
	r.Level = label
	return nil
}

// BranchRuleStore manages the branch protection rules. All methods are safe
// for concurrent use.
type BranchRuleStore interface {
	// PutBranchRule upserts by (repo, anchor, branch). The store fills
	// direct_push and delete when they are left out; a count of zero it
	// takes as written, so a writer that means the default starts from
	// DefaultBranchRule.
	PutBranchRule(ctx context.Context, r BranchRule) error
	// BranchRules answers the repo's rules across every anchor, anchor-
	// then branch-sorted — the root's rules come first.
	BranchRules(ctx context.Context, repo string) ([]BranchRule, error)
	// BranchRuleOf is the push gate's hot path: one rule, (BranchRule{},
	// false) when none. An empty anchor means the root.
	BranchRuleOf(ctx context.Context, repo string, anchor model.AnchorPath, branch string) (BranchRule, bool, error)
	// DeleteBranchRule removes one rule (missing = no-op). An empty anchor
	// means the root.
	DeleteBranchRule(ctx context.Context, repo string, anchor model.AnchorPath, branch string) error
}

// ruleAnchor reads an empty anchor as the root, the way ParseAnchorPath does.
func ruleAnchor(anchor model.AnchorPath) model.AnchorPath {
	if anchor == "" {
		return model.RootAnchor
	}
	return anchor
}

// --- memory implementation ---

// branchRuleKey is the rule's key inside a repository: anchor and branch.
type branchRuleKey struct {
	Anchor model.AnchorPath
	Branch string
}

func (m *MemoryMetaStore) PutBranchRule(_ context.Context, r BranchRule) error {
	if err := r.normalize(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.branchRules[r.Repo] == nil {
		m.branchRules[r.Repo] = map[branchRuleKey]BranchRule{}
	}
	m.branchRules[r.Repo][branchRuleKey{r.Anchor, r.Branch}] = r
	return nil
}

func (m *MemoryMetaStore) BranchRules(_ context.Context, repo string) ([]BranchRule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]BranchRule, 0, len(m.branchRules[repo]))
	for _, r := range m.branchRules[repo] {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Anchor != out[j].Anchor {
			return out[i].Anchor < out[j].Anchor
		}
		return out[i].Branch < out[j].Branch
	})
	return out, nil
}

func (m *MemoryMetaStore) BranchRuleOf(_ context.Context, repo string, anchor model.AnchorPath, branch string) (BranchRule, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.branchRules[repo][branchRuleKey{ruleAnchor(anchor), branch}]
	return r, ok, nil
}

func (m *MemoryMetaStore) DeleteBranchRule(_ context.Context, repo string, anchor model.AnchorPath, branch string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.branchRules[repo] != nil {
		delete(m.branchRules[repo], branchRuleKey{ruleAnchor(anchor), branch})
	}
	return nil
}

// --- SQL implementation (sqlite / mysql / postgres share it) ---

func (s *SQLMetaStore) PutBranchRule(ctx context.Context, r BranchRule) error {
	if err := r.normalize(); err != nil {
		return err
	}
	return s.orm.WithContext(ctx).Clauses(clause.OnConflict{UpdateAll: true}).
		Create(branchRuleRowOf(r)).Error
}

func (s *SQLMetaStore) BranchRules(ctx context.Context, repo string) ([]BranchRule, error) {
	var rows []branchRuleRow
	if err := s.orm.WithContext(ctx).Where("repo = ?", repo).Order("anchor, branch").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]BranchRule, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.rule())
	}
	return out, nil
}

func (s *SQLMetaStore) BranchRuleOf(ctx context.Context, repo string, anchor model.AnchorPath, branch string) (BranchRule, bool, error) {
	var row branchRuleRow
	err := s.orm.WithContext(ctx).Where("repo = ? AND anchor = ? AND branch = ?", repo, ruleAnchor(anchor), branch).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return BranchRule{}, false, nil
	}
	if err != nil {
		return BranchRule{}, false, err
	}
	return row.rule(), true, nil
}

func (s *SQLMetaStore) DeleteBranchRule(ctx context.Context, repo string, anchor model.AnchorPath, branch string) error {
	return s.orm.WithContext(ctx).
		Where("repo = ? AND anchor = ? AND branch = ?", repo, ruleAnchor(anchor), branch).Delete(&branchRuleRow{}).Error
}
