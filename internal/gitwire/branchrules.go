package gitwire

// The branch-rule gate of a push (docs/design/branch-protection.md §4, §5).
//
// The policy layer has its say first — scopes, the member gate, personal
// namespaces, directory rules, CanPush on the ref — and the rules come
// after, where they can only narrow. Every write to a branch timeline goes
// past them: a root branch, a subtree clone's branch, and the projection
// refs a whole-repository front end pushes. The rule asked is the
// timeline's chain — the anchor's own rule composed with every ancestor's
// (docs/design/branch-protection.md §3).

import (
	"context"
	"log"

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

// protects answers whether a rule is set on the timeline's chain — its own
// anchor or an ancestor's — whether the writer clears it or stands above it.
func (p *pushRules) protects(anchor model.AnchorPath, branch string) bool {
	return p.rules != nil && p.rules.Protects(anchor, branch)
}

// allowsRewind answers whether the rule on the timeline's chain lets a rewind
// land: force_push on every rule of the chain. Where the writer is a service
// administrator the caller does not ask.
func (p *pushRules) allowsRewind(anchor model.AnchorPath, branch string) bool {
	rule, ok := p.rules.Effective(anchor, branch)
	return ok && rule.ForcePush
}

// rewindMayLand answers whether a rewind of a directory's timeline may land
// (docs/design/branch-protection.md §4). A rule on the timeline's chain
// decides alone — its force_push lets the rewind, or an administrator's
// standing — and the repository's force-push switch is not asked. A timeline
// without a rule keeps to the switch (docs/gateway/git-compat.md §6a).
func (s *Server) rewindMayLand(ctx context.Context, gate *pushRules, vr VirtualRepo, branch string) bool {
	if gate != nil && gate.protects(vr.Sub, branch) {
		return gate.admin || gate.allowsRewind(vr.Sub, branch)
	}
	return s.repoForcePush(ctx, vr.Repo)
}

// followRewind makes the woven view follow a rewind that landed under a
// rule — with the rule's leave, or above it, for a service administrator.
// The weave is monotonic by itself: left alone it can keep the commits the
// rewind dropped (T43). The branch's /.woven family is dropped instead, so
// the next read weaves every scope again from the new source chains: the
// dropped commits leave the view, directory timelines stay. A branch
// without a rule keeps the older behaviour — the rewind lands and the
// weave is left to itself.
func (s *Server) followRewind(ctx context.Context, repo, branch string) {
	if err := s.Views.ResetWoven(ctx, repo, branch); err != nil {
		log.Printf("receive-pack %s: /%s rewound, woven reset failed: %v", repo, branch, err)
		return
	}
	log.Printf("receive-pack %s: /%s rewound, woven views reset", repo, branch)
}
