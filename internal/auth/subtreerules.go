// Runtime subtree access rules as a decorator over any auth.Service
// (docs/gateway/authorization.md §8): rules from the metadata plane (meta.SubtreeRuleStore)
// narrow what the inner policy allows, at directory granularity, for both
// download and commit. The rule at the SHALLOWEST anchor covering the
// requested subtree governs — a rule on /src also protects /src/lib, because
// a subtree view's closure contains everything deeper (docs/web/console.md: "to hide a
// subpath, tighten at the shallowest anchor covering it"). The reverse is
// impossible by design and stays a documented boundary: a rule on /src/lib
// cannot hide /src, since fetching the shallower anchor serves the deeper
// content as part of its closure.
//
// Paths without a covering rule delegate to the inner policy unchanged —
// deployments that never manage rules behave exactly as before. This is the
// extensibility seam in action, the TokenPolicy composition pattern:
//
//	SubtreeRulePolicy{Inner: GitLabSSO{...}, Rules: meta}
//	SubtreeRulePolicy{Inner: TokenPolicy{Inner: StaticPolicy{...}}, Rules: meta}
//
// Rules only ever NARROW: a listed user still passes through the inner
// policy (scopes, protected branches, personal namespaces all keep applying).
package auth

import (
	"context"
	"net/http"
	"strings"

	"github.com/banyan-vcs/banyan/internal/meta"
)

// SubtreeRulePolicy wraps an inner Service with metadata-plane directory
// access rules. All methods are safe for concurrent use.
type SubtreeRulePolicy struct {
	Inner Service
	Rules meta.SubtreeRuleStore
}

// Identify, IdentifyKey, VisibleRefs, CanAdmin, RepoOwner and
// InvalidateCredentials are pure forwarding (passthrough.go) — the rules
// only narrow the two git decisions below.
func (p *SubtreeRulePolicy) Identify(h *http.Request) Identity {
	return passthrough{Inner: p.Inner}.Identify(h)
}

func (p *SubtreeRulePolicy) IdentifyKey(user string, keyBlob []byte) Identity {
	return passthrough{Inner: p.Inner}.IdentifyKey(user, keyBlob)
}

func (p *SubtreeRulePolicy) InvalidateCredentials() {
	passthrough{Inner: p.Inner}.InvalidateCredentials()
}

func (p *SubtreeRulePolicy) VisibleRefs(id Identity, repo string, refs []Ref) []Ref {
	return passthrough{Inner: p.Inner}.VisibleRefs(id, repo, refs)
}

func (p *SubtreeRulePolicy) CanAdmin(id Identity, repo string) bool {
	return passthrough{Inner: p.Inner}.CanAdmin(id, repo)
}

// ruleFor answers the shallowest rule covering the anchor (sub "" is the
// root repo, normalized to "/"), or nil when the path is unmanaged.
func (p *SubtreeRulePolicy) ruleFor(repo, sub string) *meta.SubtreeRule {
	if sub == "" {
		sub = "/"
	}
	rules, err := p.Rules.SubtreeRules(context.Background(), repo)
	if err != nil {
		// The rule plane is unavailable: deny quietly rather than fall open
		// (fail-closed, the same posture as the GitLab /allowed gate).
		return &meta.SubtreeRule{Path: sub, Users: []string{}}
	}
	var found *meta.SubtreeRule
	for i := range rules {
		path := rules[i].Path
		covers := path == "/" || sub == path || strings.HasPrefix(sub, path+"/")
		if !covers {
			continue
		}
		if found == nil || len(path) < len(found.Path) {
			r := rules[i]
			found = &r
		}
	}
	return found
}

// listed reports whether the identity passes a covering rule: named in the
// allowlist, or an admin of the inner policy (admins manage the rules, so
// locking themselves out would brick the management plane).
func (p *SubtreeRulePolicy) listed(id Identity, repo string, rule *meta.SubtreeRule) bool {
	for _, u := range rule.Users {
		if u == id.User {
			return true
		}
	}
	if ac, ok := p.Inner.(AdminChecker); ok {
		return ac.CanAdmin(id, repo)
	}
	return false
}

func (p *SubtreeRulePolicy) CanFetch(id Identity, repo, sub string) bool {
	if rule := p.ruleFor(repo, sub); rule != nil {
		if !p.listed(id, repo, rule) {
			return false
		}
	}
	return p.Inner.CanFetch(id, repo, sub)
}

func (p *SubtreeRulePolicy) CanPush(id Identity, repo, sub, branch string) bool {
	if rule := p.ruleFor(repo, sub); rule != nil {
		if !p.listed(id, repo, rule) {
			return false
		}
	}
	return p.Inner.CanPush(id, repo, sub, branch)
}

// CanFetchAll (auth.FetchAll): CanFetch at the root anchor for a list. At
// that anchor the root rule is the only one that covers, so the store is
// asked for it once (meta.SubtreeRootRules where it has the bulk read), and
// the repositories it does not keep out are handed on in bulk. A rule plane
// that cannot be read keeps out everyone but an administrator, as ruleFor
// does with its empty allowlist.
func (p *SubtreeRulePolicy) CanFetchAll(id Identity, repos []string) map[string]bool {
	out := make(map[string]bool, len(repos))
	inner := make([]string, 0, len(repos))
	roots := p.rootRules(repos)
	for _, repo := range repos {
		out[repo] = false
		if rule, ruled := roots[repo]; ruled && !p.listed(id, repo, &rule) {
			continue
		}
		inner = append(inner, repo)
	}
	admitted := passthrough{Inner: p.Inner}.CanFetchAll(id, inner)
	for repo, ok := range admitted {
		out[repo] = ok
	}
	return out
}

// rootRules answers ruleFor at the root anchor for every repository: the
// rule each carries at "/", nothing where none covers. A store that cannot
// be read answers ruleFor's empty allowlist for the whole list.
func (p *SubtreeRulePolicy) rootRules(repos []string) map[string]meta.SubtreeRule {
	if batch, ok := p.Rules.(meta.SubtreeRootRules); ok {
		if roots, err := batch.RootSubtreeRules(context.Background(), repos); err == nil {
			return roots
		}
		roots := make(map[string]meta.SubtreeRule, len(repos))
		for _, repo := range repos {
			roots[repo] = meta.SubtreeRule{Path: "/"}
		}
		return roots
	}
	roots := map[string]meta.SubtreeRule{}
	for _, repo := range repos {
		if rule := p.ruleFor(repo, ""); rule != nil {
			roots[repo] = *rule
		}
	}
	return roots
}
