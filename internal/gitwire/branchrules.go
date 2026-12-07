package gitwire

// The branch-rule gate of a push (docs/design/branch-protection.md §4, §5).
//
// The policy layer has its say first — scopes, the member gate, personal
// namespaces, directory rules, CanPush on the ref — and the rules come
// after, where they can only narrow. Every write to a branch timeline goes
// past them: a root branch, a subtree clone's branch, and the projection
// refs a whole-repository front end pushes.

import (
	"context"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// pushRules is what one push needs to judge its writes: the repository's
// rules read once, where the writer stands, and the default branch's name.
type pushRules struct {
	rules *meta.RuleSet
	// err is a rule store that could not be read: the gate then refuses
	// every branch write rather than wave one through unprotected.
	err   error
	admin bool
	rank  string
	def   string
}

// defaultBranchDeleteMessage points at the API, where the deletion the wire
// cannot express is an explicit, deliberate call.
const defaultBranchDeleteMessage = "the default branch is not deleted over git: use banyan branch delete --force"

// loadPushRules reads the gate's inputs for one push.
func (s *Server) loadPushRules(ctx context.Context, id auth.Identity, vr VirtualRepo) *pushRules {
	rs, _ := s.Meta.(meta.BranchRuleStore)
	rules, err := meta.LoadRules(ctx, rs, vr.Repo)
	admin, rank := auth.WriteRank(s.Auth, id, vr.Repo)
	def := model.DefaultBranch
	if info, ierr := s.Meta.GetRepo(ctx, vr.Repo); ierr == nil {
		def = info.DefaultBranchName()
	}
	return &pushRules{rules: rules, err: err, admin: admin, rank: rank, def: def}
}

// refusal answers the report line for a write to the timeline (anchor,
// branch) that does not go on, or "" when it may.
//
// The root's default branch is never deleted over git, administrators
// included: the wire cannot carry the force the API demands for that
// deletion, and a clone would answer an empty repository from there on
// (docs/design/branch-protection.md §4). The rules themselves do not bind
// an administrator — they stand above the table, on the git face as
// everywhere else.
func (p *pushRules) refusal(anchor model.AnchorPath, branch string, w meta.Write) string {
	if w.Delete && anchor.IsRoot() && branch == p.def {
		return defaultBranchDeleteMessage
	}
	if p.admin {
		return ""
	}
	if p.err != nil {
		return "branch rules unavailable"
	}
	if reason := p.rules.Refusal(anchor, branch, p.rank, w); reason != "" {
		return meta.RefusalText(reason)
	}
	return ""
}
