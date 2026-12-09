// The forwarding half of the decorator policies (TokenPolicy, KeyPolicy,
// SubtreeRulePolicy, MemberPolicy): every question a decorator does not
// decide itself goes to the wrapped policy. The forwarding is
// correctness-critical, not plumbing — the optional capabilities
// (AdminChecker, OwnerChecker, CredentialInvalidator) are found by TYPE
// ASSERTION on the outermost policy of a stack, so a decorator that fails
// to forward one silently drops the capability from the whole stack: the
// management plane would answer "no admin" everywhere, the branch-rule
// gate would never see an owner, and a password change would leave the
// OLD value alive until the TTL lapses. passthrough keeps those semantics
// in exactly one place; each decorator delegates what it does not
// override. (Each decorator keeps its own named Inner field: the
// composite-literal construction across cmd/banyand, the api contract
// tests and the integration suites pins that shape — embedding would turn
// Inner into a promoted field, which literals cannot name.)
package auth

import "net/http"

// passthrough is the shared forwarding body of the decorator policies,
// against the inner policy it is built with.
type passthrough struct {
	Inner Service
}

// The core Service questions pass through untouched — decorators override
// only the decision they add.
func (p passthrough) Identify(h *http.Request) Identity { return p.Inner.Identify(h) }
func (p passthrough) IdentifyKey(user string, keyBlob []byte) Identity {
	return p.Inner.IdentifyKey(user, keyBlob)
}
func (p passthrough) VisibleRefs(id Identity, repo string, refs []Ref) []Ref {
	return p.Inner.VisibleRefs(id, repo, refs)
}
func (p passthrough) CanFetch(id Identity, repo, sub string) bool {
	return p.Inner.CanFetch(id, repo, sub)
}
func (p passthrough) CanPush(id Identity, repo, sub, branch string) bool {
	return p.Inner.CanPush(id, repo, sub, branch)
}

// CanFetchAll (auth.FetchAll): the inner policy's bulk form where it has
// one, and otherwise its CanFetch, repository by repository.
func (p passthrough) CanFetchAll(id Identity, repos []string) map[string]bool {
	if fa, ok := p.Inner.(FetchAll); ok {
		return fa.CanFetchAll(id, repos)
	}
	out := make(map[string]bool, len(repos))
	for _, repo := range repos {
		out[repo] = p.Inner.CanFetch(id, repo, "")
	}
	return out
}

// CanAdmin (auth.AdminChecker): the inner policy's admins — decorators
// authenticate and narrow, they never widen the management plane.
func (p passthrough) CanAdmin(id Identity, repo string) bool {
	if ac, ok := p.Inner.(AdminChecker); ok {
		return ac.CanAdmin(id, repo)
	}
	return false
}

// RepoOwner (auth.OwnerChecker): the decorators own no owner source of
// their own; the question passes inward.
func (p passthrough) RepoOwner(id Identity, repo string) bool {
	return innerOwner(p.Inner, id, repo)
}

// InvalidateCredentials (auth.CredentialInvalidator): forwards to the
// inner policy when it manages a verified-credential cache (the
// password-change path).
func (p passthrough) InvalidateCredentials() {
	if inv, ok := p.Inner.(CredentialInvalidator); ok {
		inv.InvalidateCredentials()
	}
}
