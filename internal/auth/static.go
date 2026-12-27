package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"

	"github.com/banyan-vcs/banyan/internal/meta"
)

// StaticPolicy is the demo authorization implementation (docs/gateway/authorization.md §2):
// a static user table with HTTP Basic, admin rules, a personal-branch
// namespace, and optional per-directory fetch restrictions. It names no
// protected branches: a branch is protected by its repository's rule, and
// only by that (docs/design/branch-protection.md §2).
// It is deliberately in-process and readable — production replaces it at
// the Service seam, never by weakening the wire enforcement points.
type StaticPolicy struct {
	Users  map[string]string // user → password (demo-grade; plaintext by design)
	Admins []string          // see and do everything (all personal refs, every rule)
	// RepoState, when set, is the metadata plane's repository state
	// (meta.RepoStateReader). The policy reads one thing from it: the
	// owner recorded on the repository, for the owner question a branch
	// rule asks (owner.go). Unwired, no identity is an owner by the record
	// — and the store never rides the cluster's policy snapshot.
	RepoState meta.RepoStateReader `json:"-"`
	// SubtreeAccess restricts a subtree virtual repo to the listed users
	// (directory granularity): its fetch and, with it, its push. Paths absent
	// from the map are open to every authenticated user.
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
	if !known || !p.configPasswordOK(user, want, pass) {
		return Identity{}
	}
	return Identity{User: user, Name: user}
}

// Snapshot answers the policy as the refs role hands it to the gateways
// (docs/gateway/authorization.md §4): the same policy with every config
// user's password replaced by its verifier. The password belongs to the
// configuration it was written in and to nothing downstream — not to the
// wire between the roles, not to a gateway's memory. A gateway checks a
// verifier the way it checks the account table; a policy built in-process
// holds the passwords and compares them as it always did. The account
// store never rides the snapshot, as before.
func (p *StaticPolicy) Snapshot() (*StaticPolicy, error) {
	snap := &StaticPolicy{
		Admins:        p.Admins,
		SubtreeAccess: p.SubtreeAccess,
		Keys:          p.Keys,
	}
	if len(p.Users) > 0 {
		snap.Users = make(map[string]string, len(p.Users))
		for user, password := range p.Users {
			verifier, err := HashPassword(password)
			if err != nil {
				return nil, fmt.Errorf("config user %s: %w", user, err)
			}
			snap.Users[user] = verifier
		}
	}
	return snap, nil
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
// authenticated user. The list is keyed by anchor path, and the root is one
// key under both of its spellings — "" as the JSON face passes it, "/" as
// the wire does — so a list set there holds on each.
func (p *StaticPolicy) CanFetch(id Identity, _, sub string) bool {
	if id.Anonymous() {
		return false
	}
	if sub == "" {
		sub = "/"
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
// admins); everything else by any authenticated user. A writer is a reader
// — a directory's list admits the push with the fetch, the way the runtime
// directory rules do (docs/gateway/authorization.md §8c). The branch's
// rule, where one is set, is asked after this at the enforcement point
// (docs/design/branch-protection.md §4) — a new repository has none, so
// its first push lands from whoever is admitted here.
func (p *StaticPolicy) CanPush(id Identity, _, sub, branch string) bool {
	if !p.CanFetch(id, "", sub) {
		return false
	}
	if owner := p.owner(branch); owner != "" {
		return owner == id.User || p.isAdmin(id.User)
	}
	return true
}

// CanAdmin (auth.AdminChecker): the static admins manage everything —
// repo "" (global) and any repo name alike.
func (p *StaticPolicy) CanAdmin(id Identity, _ string) bool {
	return !id.Anonymous() && p.isAdmin(id.User)
}
