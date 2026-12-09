// Member-governed repositories as a decorator over any auth.Service
// (docs/gateway/authorization.md §8e, docs/design/data-model.md §16): the
// member ledger from the metadata plane (meta.MemberStore) decides who may
// download and commit on repositories it governs — a repo is governed when
// it carries ANY direct member row, or its group label's group carries ANY
// member row. Ungoverned repositories pass through to the inner policy
// unchanged, so deployments that never manage members behave exactly as
// before (the SubtreeRulePolicy philosophy, on the same seam).
//
// The ranks: viewer fetches, developer also pushes, owner manages — and the
// inner policy's admins outrank everything (they own the management plane
// that edits these tables; locking themselves out would brick it). The
// decorator only ever gates: an admitted member still passes through the
// inner policy, so scopes, protected branches and personal namespaces all
// keep applying underneath.
//
//	MemberPolicy{Inner: TokenPolicy{Inner: StaticPolicy{...}}, Members: ms}
package auth

import (
	"context"
	"net/http"

	"github.com/banyan-vcs/banyan/internal/meta"
)

// MemberPolicy wraps an inner Service with the member ledger. All methods
// are safe for concurrent use.
type MemberPolicy struct {
	Inner   Service
	Members meta.MemberStore
}

// Identify, IdentifyKey, VisibleRefs, CanAdmin and InvalidateCredentials
// are pure forwarding (passthrough.go) — the ledger only gates the two git
// decisions below, and answers the owner question itself (owner.go).
func (p *MemberPolicy) Identify(h *http.Request) Identity {
	return passthrough{Inner: p.Inner}.Identify(h)
}

func (p *MemberPolicy) IdentifyKey(user string, keyBlob []byte) Identity {
	return passthrough{Inner: p.Inner}.IdentifyKey(user, keyBlob)
}

func (p *MemberPolicy) InvalidateCredentials() {
	passthrough{Inner: p.Inner}.InvalidateCredentials()
}

func (p *MemberPolicy) VisibleRefs(id Identity, repo string, refs []Ref) []Ref {
	return passthrough{Inner: p.Inner}.VisibleRefs(id, repo, refs)
}

// rankOn answers the identity's effective rank and whether the repo is
// member-governed at all. A ledger error fails closed (the GitLab /allowed
// posture): governed-with-no-rank, so the caller denies quietly rather than
// falling open.
func (p *MemberPolicy) rankOn(id Identity, repo string) (rank string, governed bool) {
	rank, governed, err := p.Members.MemberRank(context.Background(), id.User, repo)
	if err != nil {
		return "", true
	}
	return rank, governed
}

// passes answers whether the identity clears the member gate for the wanted
// height: viewer for download, developer for commit.
func (p *MemberPolicy) passes(id Identity, repo, want string) bool {
	rank, governed := p.rankOn(id, repo)
	if !governed {
		return true // ungoverned — the inner policy decides alone
	}
	if ac, ok := p.Inner.(AdminChecker); ok && ac.CanAdmin(id, repo) {
		return true
	}
	return meta.RankVal(rank) >= meta.RankVal(want)
}

func (p *MemberPolicy) CanFetch(id Identity, repo, sub string) bool {
	if !p.passes(id, repo, meta.RankViewer) {
		return false
	}
	return p.Inner.CanFetch(id, repo, sub)
}

func (p *MemberPolicy) CanPush(id Identity, repo, sub, branch string) bool {
	if !p.passes(id, repo, meta.RankDeveloper) {
		return false
	}
	return p.Inner.CanPush(id, repo, sub, branch)
}

// CanFetchAll (auth.FetchAll): the same answers CanFetch would give at the
// root anchor, with the ledger read once for the list. What passes the
// ledger — the ungoverned repositories and the administrators', and the
// ranked members of governed ones — is handed on to the inner policy in
// bulk. A ledger that cannot be read fails closed as rankOn does: every
// repository governed, nobody ranked, an administrator still through.
func (p *MemberPolicy) CanFetchAll(id Identity, repos []string) map[string]bool {
	out := make(map[string]bool, len(repos))
	ranks, err := p.ranksOn(id, repos)
	inner := make([]string, 0, len(repos))
	for _, repo := range repos {
		out[repo] = false
		if rank, governed := ranks[repo]; governed || err != nil {
			admits := err == nil && meta.RankVal(rank) >= meta.RankVal(meta.RankViewer)
			if ac, ok := p.Inner.(AdminChecker); ok && ac.CanAdmin(id, repo) {
				admits = true
			}
			if !admits {
				continue
			}
		}
		inner = append(inner, repo)
	}
	admitted := passthrough{Inner: p.Inner}.CanFetchAll(id, inner)
	for repo, ok := range admitted {
		out[repo] = ok
	}
	return out
}

// ranksOn answers rankOn for every repository in one ledger round, where
// the store can serve the list (meta.MemberRankBatch), and otherwise one
// repository at a time.
func (p *MemberPolicy) ranksOn(id Identity, repos []string) (map[string]string, error) {
	if batch, ok := p.Members.(meta.MemberRankBatch); ok {
		return batch.MemberRanks(context.Background(), id.User, repos)
	}
	ranks := make(map[string]string, len(repos))
	for _, repo := range repos {
		rank, governed, err := p.Members.MemberRank(context.Background(), id.User, repo)
		if err != nil {
			return nil, err
		}
		if governed {
			ranks[repo] = rank
		}
	}
	return ranks, nil
}

func (p *MemberPolicy) CanAdmin(id Identity, repo string) bool {
	return passthrough{Inner: p.Inner}.CanAdmin(id, repo)
}
