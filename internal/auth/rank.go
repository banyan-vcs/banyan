package auth

// Where a writer stands as far as a branch rule is concerned
// (docs/design/branch-protection.md §4).

import "github.com/banyan-vcs/banyan/internal/meta"

// WriteRank answers what the writer is to a branch rule on repo: whether
// they are a service administrator, who stands above every rule, and
// otherwise their rank — meta.RuleDeveloper for anybody the policy stack
// admits, raised to meta.RuleOwner by the owner question.
//
// Admission is the caller's: the policy has said yes already (CanPush at
// the write's anchor), because token scopes, the member gate and the
// personal namespaces are all settled there and a rule may only narrow
// what they admit. The dev plane has no identity and no policy; everybody
// is a developer there, the posture merge-request-only always had.
func WriteRank(svc Service, id Identity, repo string) (admin bool, rank string) {
	if svc == nil {
		return false, meta.RuleDeveloper
	}
	if ac, ok := svc.(AdminChecker); ok && ac.CanAdmin(id, repo) {
		return true, meta.RuleDeveloper
	}
	if oc, ok := svc.(OwnerChecker); ok && oc.RepoOwner(id, repo) {
		return false, meta.RuleOwner
	}
	return false, meta.RuleDeveloper
}
