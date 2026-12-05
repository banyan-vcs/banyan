package auth

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"strings"

	"github.com/banyan-vcs/banyan/internal/meta"
)

// StaticPolicy is the demo authorization implementation (docs/gateway/authorization.md §2):
// a static user table with HTTP Basic, admin/protected-branch rules, a
// personal-branch namespace, and optional per-directory fetch restrictions.
// It is deliberately in-process and readable — production replaces it at
// the Service seam, never by weakening the wire enforcement points.
type StaticPolicy struct {
	Users             map[string]string // user → password (demo-grade; plaintext by design)
	Admins            []string          // see and do everything (protected branches, all personal refs)
	ProtectedBranches []string          // push restricted to admins (e.g. main)
	// RepoState, when set, is the metadata plane's repository state
	// (meta.RepoStateReader). It opens the one exception to that rule: a
	// repository with no timeline yet takes the first push to its default
	// branch from anyone admitted this far (docs/gateway/authorization.md §2b).
	// Unwired, the rule is admin-only — and the store never rides the
	// cluster's policy snapshot.
	RepoState meta.RepoStateReader `json:"-"`
	// SubtreeAccess restricts fetch of a subtree virtual repo to the listed
	// users (directory granularity). Paths absent from the map are open to
	// every authenticated user.
	SubtreeAccess map[string][]string
	// Keys are per-user SSH authorized keys (authorized_keys-style lines,
	// "algo base64 comment" — extra fields ignored). The base64 payload is
	// the wire-format key blob an SSH server presents.
	Keys map[string][]string
	// UserSource, when set, is the metadata-plane account table: server-
	// managed bcrypt accounts answer BEFORE the config table (the verified-
	// credential cache lives in passwords.go). Deployments without it keep
	// the config-only behavior byte for byte.
	UserSource meta.UserStore
	verified   credentialCache
}

func (p *StaticPolicy) isAdmin(user string) bool {
	// The account table's admin flag outranks nothing and nothing outranks
	// it — either source grants management rank.
	if p.UserSource != nil {
		if u, err := p.UserSource.UserByName(context.Background(), user); err == nil && u.Admin {
			return true
		}
	}
	for _, a := range p.Admins {
		if a == user {
			return true
		}
	}
	return false
}

// owner reports the personal-branch owner of a branch name: "alice/wip"
// belongs to alice when alice is a known user.
func (p *StaticPolicy) owner(branch string) string {
	user, _, ok := strings.Cut(branch, "/")
	if !ok {
		return ""
	}
	if _, known := p.Users[user]; !known {
		return ""
	}
	return user
}

func (p *StaticPolicy) isProtected(branch string) bool {
	for _, b := range p.ProtectedBranches {
		if b == branch {
			return true
		}
	}
	return false
}

// Identify verifies HTTP Basic credentials: the account table first (when
// wired), the config table as the fallback. A missing or wrong
// Authorization header yields the anonymous identity. A password always
// names its account: a nameless credential is a token's shape, and only
// the token policy resolves it (TokenPolicy).
func (p *StaticPolicy) Identify(h *http.Request) Identity {
	user, pass, ok := basicAuth(h)
	if !ok || user == "" {
		return Identity{}
	}
	if id, handled := p.identifyStored(user, pass); handled {
		return id
	}
	want, known := p.Users[user]
	if !known || subtle.ConstantTimeCompare([]byte(pass), []byte(want)) != 1 {
		return Identity{}
	}
	return Identity{User: user, Name: user}
}

// basicAuth splits a Basic header into its two halves. ok is false
// without a decodable header. An empty user is left to the caller: a
// token resolves on its own against the registry (docs/gateway/
// authorization.md §8 — only a non-empty name has to match its owner),
// a password never does.
func basicAuth(h *http.Request) (user, pass string, ok bool) {
	v := h.Header.Get("Authorization")
	const prefix = "Basic "
	if len(v) <= len(prefix) || !strings.EqualFold(v[:len(prefix)], prefix) {
		return "", "", false
	}
	raw, err := base64.StdEncoding.DecodeString(v[len(prefix):])
	if err != nil {
		return "", "", false
	}
	user, pass, ok = strings.Cut(string(raw), ":")
	return user, pass, ok
}

// IdentifyKey matches the presented key blob (the base64 payload of an
// authorized_keys line) against the user's authorized keys.
func (p *StaticPolicy) IdentifyKey(user string, keyBlob []byte) Identity {
	if _, known := p.Users[user]; !known {
		return Identity{}
	}
	for _, line := range p.Keys[user] {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if raw, err := base64.StdEncoding.DecodeString(fields[1]); err == nil && bytes.Equal(raw, keyBlob) {
			return Identity{User: user, Name: user}
		}
	}
	return Identity{}
}

// VisibleRefs: personal branches (refs/heads/<user>/*) are visible to their
// owner and admins; everything else to any authenticated user.
func (p *StaticPolicy) VisibleRefs(id Identity, _ string, refs []Ref) []Ref {
	out := make([]Ref, 0, len(refs))
	for _, ref := range refs {
		if strings.HasPrefix(ref.Name, "refs/heads/") {
			branch := strings.TrimPrefix(ref.Name, "refs/heads/")
			if owner := p.owner(branch); owner != "" && owner != id.User && !p.isAdmin(id.User) {
				continue
			}
		}
		out = append(out, ref)
	}
	return out
}

// CanFetch: anonymous is always denied; subtree virtual repos may carry a
// user allowlist; the root repo and unrestricted subtrees are open to every
// authenticated user.
func (p *StaticPolicy) CanFetch(id Identity, _, sub string) bool {
	if id.Anonymous() {
		return false
	}
	if allow, restricted := p.SubtreeAccess[sub]; restricted {
		for _, u := range allow {
			if u == id.User || p.isAdmin(id.User) {
				return true
			}
		}
		return false
	}
	return true
}

// CanPush: anonymous denied; personal branches only by their owner (and
// admins); protected branches by admins — with one exception, a repository
// that has no commit yet takes the first push to its default branch from
// anyone admitted this far (unborn); everything else by any authenticated
// user.
func (p *StaticPolicy) CanPush(id Identity, repo, _, branch string) bool {
	if id.Anonymous() {
		return false
	}
	if owner := p.owner(branch); owner != "" {
		return owner == id.User || p.isAdmin(id.User)
	}
	if p.isProtected(branch) {
		return p.isAdmin(id.User) || p.unborn(repo, branch)
	}
	return true
}

// unborn reports the protected-branch rule's one exception
// (docs/gateway/authorization.md §2b): repo has no timeline yet and branch
// is the default branch it will be born on. There is nothing to protect in
// a repository without a commit, and a deployment that lists main would
// otherwise need an administrator for every new repository's first push. A
// listed name that is not the default branch stays admin-only, and so does
// everything once any timeline exists. An unwired store, an unknown
// repository and a read that fails all answer false — the rule is
// admin-only before it is ever open.
func (p *StaticPolicy) unborn(repo, branch string) bool {
	if p.RepoState == nil {
		return false
	}
	info, err := p.RepoState.GetRepo(context.Background(), repo)
	if err != nil || branch != info.DefaultBranchName() {
		return false
	}
	timelines, err := p.RepoState.ListAllTimelines(context.Background(), repo)
	return err == nil && len(timelines) == 0
}

// CanAdmin (auth.AdminChecker): the static admins manage everything —
// repo "" (global) and any repo name alike.
func (p *StaticPolicy) CanAdmin(id Identity, _ string) bool {
	return !id.Anonymous() && p.isAdmin(id.User)
}
