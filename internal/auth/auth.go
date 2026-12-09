// Package auth is the authorization abstraction (docs/gateway/authorization.md, docs/project/roadmap.md M5):
// the git surface needs three granularities — repository, directory (a
// subtree virtual repo) and branch — for the two operations git has,
// download (fetch/clone) and commit (push). Implementations decide; the
// wire layers only ever enforce through this interface, so the all-in-one
// demo can carry an in-process static policy while a gateway delegates to
// a synced policy snapshot from the refs service. A nil Service means
// authorization is off (the pre-M5 behavior every test relies on).
package auth

import (
	"net/http"
)

// Identity is the authenticated caller. User "" is anonymous. Scope is the
// credential's own ceiling (storage.ScopeRead/Write/Admin): "" means the
// identity carries the policy's full rights (password login, SSH key);
// token identities carry the scope their token was minted with — the
// policy layers enforce it as an upper bound on top of their rules.
type Identity struct {
	User  string
	Name  string
	Scope string
}

func (i Identity) Anonymous() bool { return i.User == "" }

// Ref is one advertised ref, in the wire layer's shape.
type Ref struct {
	Name string // full ref name, e.g. refs/heads/main
	OID  string
}

// Service decides access. All methods must be safe for concurrent use.
type Service interface {
	// Identify maps request credentials to an identity. The demo carries
	// HTTP Basic against a static user table; production deployments
	// substitute token introspection or a corporate SSO at this one seam.
	Identify(h *http.Request) Identity

	// IdentifyKey maps a public key to an identity (SSH transport,
	// docs/gateway/authorization.md §7): keyBlob is the wire-format key body the SSH server
	// presents — the base64 payload of an authorized_keys line. The demo
	// matches per-user authorized keys in the static table.
	IdentifyKey(user string, keyBlob []byte) Identity

	// VisibleRefs filters a repo's advertised refs for the identity —
	// branch visibility. The personal-branch rule lives here:
	// refs/heads/<user>/* is visible only to its owner and the admins, so
	// one user's working branches never flood anyone else's ref list (the
	// monorepo too-many-branches problem, docs/gateway/authorization.md §3).
	VisibleRefs(id Identity, repo string, refs []Ref) []Ref

	// CanFetch decides download access at repository and directory
	// granularity: sub "" is the root repo, "/lib" the subtree virtual
	// repo at that anchor.
	CanFetch(id Identity, repo, sub string) bool

	// CanPush decides commit access for one branch update. branch is the
	// refname minus refs/heads/ ("" for auxiliary refs such as tags); sub
	// is the subtree anchor for virtual-repo pushes.
	CanPush(id Identity, repo, sub, branch string) bool
}

// FetchAll is CanFetch asked for many repositories at their root anchor in
// one go — a listing's question. The answer carries every repository asked.
// A policy without it is asked through CanFetch, one repository at a time;
// the answers are the same, only the cost differs: the member ledger reads
// once for a list where it would read two to five times per repository.
// Like the other optional questions it is found by type assertion on the
// outermost policy, so every decorator forwards it (passthrough.go).
type FetchAll interface {
	CanFetchAll(id Identity, repos []string) map[string]bool
}
