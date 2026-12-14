package auth

// The repository-owner question (docs/design/branch-protection.md §1, §6).
//
// A branch rule names ranks: nobody, the repository owner, any developer.
// Of the three only "is this the repository owner" needs the policy stack.
// The member ledger sits in MemberPolicy, the console topology's roles sit
// in UpstreamPolicy's snapshot, and an enforcement point must not go
// looking through either. OwnerChecker is the optional seam (the
// AdminChecker precedent): every decorator passes it inward, each policy
// that owns a source answers from it, and the rest of the stack is never
// asked what an owner is.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"

	"github.com/banyan-vcs/banyan/internal/meta"
)

// OwnerChecker is the optional extension of Service that decides whether an
// identity owns a repository.
type OwnerChecker interface {
	// RepoOwner answers whether id owns repo: a member of owner rank —
	// direct, or inherited through the repository's group — or the owner
	// recorded on the repository. It says nothing about a credential's
	// scope; the gate that uses the answer applies the ceiling, and a
	// service administrator outranks the whole question elsewhere.
	RepoOwner(id Identity, repo string) bool
}

// ConsoleFronted reports whether the policy is the console-fronted one. The
// console vouches for callers itself and keeps project ownership in its
// snapshot, so a repository created through it records no owner.
func ConsoleFronted(svc Service) bool {
	_, fronted := svc.(*UpstreamPolicy)
	return fronted
}

// innerOwner asks the inner policy's owner question; an inner policy
// without one answers false.
func innerOwner(inner Service, id Identity, repo string) bool {
	if oc, ok := inner.(OwnerChecker); ok {
		return oc.RepoOwner(id, repo)
	}
	return false
}

// RepoOwner (auth.OwnerChecker): the repository record names the identity.
// Without a wired metadata plane there is no record to read.
func (p *StaticPolicy) RepoOwner(id Identity, repo string) bool {
	if p.RepoState == nil || id.Anonymous() {
		return false
	}
	return meta.RecordOwner(context.Background(), p.RepoState, id.User, repo)
}

// RepoOwner (auth.OwnerChecker): the member ledger's owner rank, then the
// repository record. A ledger that cannot be read fails closed for its own
// half. The member store is the metadata plane's own store wherever it is
// wired, so it answers the record half too — for the SSO stacks, whose base
// policy keeps no repository records, as much as for the static one.
func (p *MemberPolicy) RepoOwner(id Identity, repo string) bool {
	if id.Anonymous() || p.Members == nil {
		return false
	}
	ctx := context.Background()
	if rank, governed, err := p.Members.MemberRank(ctx, id.User, repo); err == nil && governed && rank == meta.RankOwner {
		return true
	}
	if rs, ok := p.Members.(meta.RepoStateReader); ok {
		return meta.RecordOwner(ctx, rs, id.User, repo)
	}
	return innerOwner(p.Inner, id, repo)
}

// RepoOwner (auth.OwnerChecker): the project's owner role at the root
// anchor, as the console snapshot records it. An instance administrator is
// no owner by this answer — they outrank the rules elsewhere.
func (p *UpstreamPolicy) RepoOwner(id Identity, repo string) bool {
	r, ok := p.repo(repo)
	if !ok || id.Anonymous() {
		return false
	}
	return RoleRank(r.Anchors[""].Members[id.User]) >= RoleRank("owner")
}

// RepoOwner (auth.OwnerChecker): the refs service holds the member ledger
// and the repository records, so the question goes there, read fresh every
// time. A refs service that cannot be reached answers no owner.
func (p *RemotePolicy) RepoOwner(id Identity, repo string) bool {
	if id.Anonymous() || p.HTTP == nil {
		return false
	}
	query := url.Values{"repo": {repo}, "user": {id.User}}
	req, err := http.NewRequest(http.MethodGet, p.RefsURL+"/internal/authz/repo-owner?"+query.Encode(), nil)
	if err != nil {
		return false
	}
	p.Token.Sign(req)
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var out struct {
		Owner bool `json:"owner"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return false
	}
	return out.Owner
}

// RepoOwner (auth.OwnerChecker) passes inward for the decorators that own
// no source of their own: tokens apply their scope at the gates that act
// on the answer, directory rules narrow git traffic, the key table only
// authenticates. The bodies are the shared passthrough forwarding.
func (p *TokenPolicy) RepoOwner(id Identity, repo string) bool {
	return passthrough{Inner: p.Inner}.RepoOwner(id, repo)
}

func (p *SubtreeRulePolicy) RepoOwner(id Identity, repo string) bool {
	return passthrough{Inner: p.Inner}.RepoOwner(id, repo)
}

func (p *KeyPolicy) RepoOwner(id Identity, repo string) bool {
	return passthrough{Inner: p.Inner}.RepoOwner(id, repo)
}
