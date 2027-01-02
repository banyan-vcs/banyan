// RPC-layer authorization (docs/gateway/authorization.md §5, docs/project/roadmap.md M5): the JSON surface keeps
// its authentication gate on every /api/v1 route, and management/write
// operations additionally consult the policy — repo/cluster management
// through the optional auth.AdminChecker extension, content writes (commit,
// ref CAS) through the same CanPush the git wire enforces. Every policy the
// daemon wires answers the administrator question, and a gate that finds no
// answer admits nobody: a policy that cannot say who is an administrator
// cannot hold an administrator's gate. The dev plane (no Auth service) has
// no gates at all. The token management endpoints live here too.
package rpc

import (
	"net/http"
	"strings"
	"time"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/tokenid"
)

// requireAdmin answers whether the caller may manage repo ("" = global:
// cluster and metadata-plane operations). A policy that does not answer the
// administrator question admits nobody here (docs/gateway/authorization.md §5).
func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request, repo string) bool {
	if s.Auth == nil {
		return true
	}
	ac, ok := s.Auth.(auth.AdminChecker)
	id := s.Auth.Identify(r)
	if !ok || id.Anonymous() || !ac.CanAdmin(id, repo) {
		writeErr(w, http.StatusForbidden, "FORBIDDEN", "management requires admin")
		return false
	}
	return true
}

// requirePush gates content writes with the same rule the git wire applies
// (scope ceiling included, when the policy is the token decorator).
func (s *Server) requirePush(w http.ResponseWriter, r *http.Request, repo, sub, branch string) bool {
	if s.Auth == nil {
		return true
	}
	id := s.Auth.Identify(r)
	if id.Anonymous() || !s.Auth.CanPush(id, repo, sub, branch) {
		writeErr(w, http.StatusForbidden, "FORBIDDEN", "push permission required")
		return false
	}
	return true
}

// requireWriteRank gates repository creation: a metadata-plane write, so
// scoped credentials need write rank. Unscoped identities (password
// logins, the console's signed service identity) keep the authenticated
// gate — the console topology authorizes product-level creation on its own
// side, and the not-yet-existing repo is unknown to the gateway policy by
// construction, so a per-repo CanPush would fail-closed the whole flow.
func (s *Server) requireWriteRank(w http.ResponseWriter, r *http.Request) bool {
	if s.Auth == nil {
		return true
	}
	id := s.Auth.Identify(r)
	if id.Anonymous() || !writeRank(id) {
		writeErr(w, http.StatusForbidden, "FORBIDDEN", "write-rank credential required")
		return false
	}
	return true
}

// writeRank answers whether an already identified caller holds write rank:
// unscoped (a password login, the console's service identity) or scoped at
// write and above. The callers that already hold the identity ask this
// instead of identifying the request a second time.
func writeRank(id auth.Identity) bool {
	return id.Scope == "" || meta.ScopeRank(id.Scope) >= meta.ScopeRank(meta.ScopeWrite)
}

// requireRepoOwner gates the writes that are the repository owner's — its
// member table and its group label, since the label decides whose members
// the repository inherits (docs/design/branch-protection.md §1), and its
// branch rules (§6) — to the repository owner and the service
// administrators. An owner rank carries the power to protect branches, so
// it is not something any developer can hand out, and whoever holds it
// decides what protection is; a repository without an owner is the
// administrators' alone. what names the thing managed in the refusal. The
// credential's write-scope ceiling applies in front of it.
//
// The gate asks both optional questions and admits on either answer. A
// policy that answers only the admin one admits nobody but administrators —
// owners cannot be told apart — and one that answers only the owner
// question admits owners alone: it has no way to recognize an administrator,
// so the writers it cannot place are refused, not waved through. That was
// the cluster gateway's RemotePolicy until it answered the admin question
// from its snapshot (docs/gateway/authorization.md §8e).
func (s *Server) requireRepoOwner(w http.ResponseWriter, r *http.Request, repo, what string) bool {
	if !s.requireWriteRank(w, r) {
		return false
	}
	if s.Auth == nil {
		return true
	}
	id := s.Auth.Identify(r)
	if ac, ok := s.Auth.(auth.AdminChecker); ok && ac.CanAdmin(id, repo) {
		return true
	}
	if oc, ok := s.Auth.(auth.OwnerChecker); ok && oc.RepoOwner(id, repo) {
		return true
	}
	writeJSON(w, http.StatusForbidden, errEnvelope{Error: errBody{
		Code: "FORBIDDEN", Message: "the repository owner or an administrator manages " + what}})
	return false
}

// requireGroupOwner is the group's own gate, for its member table and for
// its deletion: the group's creator holds it the way a repository's owner
// holds theirs, and the service administrators stand above. A group whose
// record names no creator — made on the dev plane, or by a forwarding
// service — is the administrators' alone. A group that is not there passes
// on to the store, which answers NOT_FOUND. A policy that cannot say who is
// an administrator still knows the creator — that is on the group's record —
// and admits nobody else.
func (s *Server) requireGroupOwner(w http.ResponseWriter, r *http.Request, group string) bool {
	if !s.requireWriteRank(w, r) {
		return false
	}
	if s.Auth == nil {
		return true
	}
	id := s.Auth.Identify(r)
	if ac, ok := s.Auth.(auth.AdminChecker); ok && ac.CanAdmin(id, "") {
		return true
	}
	if gs := s.groupStore(); gs != nil {
		groups, err := gs.ListGroups(r.Context())
		if err != nil {
			writeServiceErr(w, err)
			return false
		}
		for _, g := range groups {
			if g.Name == group {
				if g.CreatedBy != "" && g.CreatedBy == id.User {
					return true
				}
				writeJSON(w, http.StatusForbidden, errEnvelope{Error: errBody{
					Code: "FORBIDDEN", Message: "the group's creator or an administrator manages membership"}})
				return false
			}
		}
		return true
	}
	writeJSON(w, http.StatusForbidden, errEnvelope{Error: errBody{
		Code: "FORBIDDEN", Message: "the group's creator or an administrator manages membership"}})
	return false
}

// requireIdentity gates the endpoints that name the account behind the
// credential: tokens, ssh keys, the password, whoami. authn is a no-op
// where the server has no auth service, and nobody stands behind any
// credential there — the 501 of login, not a nil dereference.
func (s *Server) requireIdentity(w http.ResponseWriter, r *http.Request) (auth.Identity, bool) {
	if s.Auth == nil {
		writeErr(w, http.StatusNotImplemented, "AUTH_DISABLED", "authorization is off")
		return auth.Identity{}, false
	}
	id := s.Auth.Identify(r)
	if id.Anonymous() {
		w.Header().Set("WWW-Authenticate", `Basic realm="banyan"`)
		writeErr(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
		return auth.Identity{}, false
	}
	return id, true
}

// tokenRegistry answers the metadata-plane token registry, or nil where the
// deployment has none (gateway behind an upstream console: the console's
// own PATs apply, docs/web/console.md §4).
func (s *Server) tokenRegistry() meta.TokenRegistry {
	tr, _ := s.Meta.(meta.TokenRegistry)
	return tr
}

// handleTokens: POST /api/v1/auth/tokens (mint — the plaintext is answered
// exactly once), GET /api/v1/auth/tokens[?all=1] (own tokens, or every
// user's with admin), DELETE /api/v1/auth/tokens/<hash> (own or admin).
func (s *Server) handleTokens(w http.ResponseWriter, r *http.Request) {
	tr := s.tokenRegistry()
	if tr == nil {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "token layer not available (this deployment fronts another authenticator)")
		return
	}
	id, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/auth/tokens")
	rest = strings.Trim(rest, "/")
	switch {
	case r.Method == http.MethodPost && rest == "":
		var req struct {
			Name        string `json:"name"`
			Scope       string `json:"scope"`
			ExpiresDays int    `json:"expires_days"`
		}
		if !decodeBody(w, r, &req) {
			return
		}
		if req.Scope == "" {
			req.Scope = meta.ScopeWrite
		}
		// A reset-but-unchanged account mints nothing that could outlive
		// the forced password change (the must-change fence).
		if !s.requireNoPasswordReset(w, r) {
			return
		}
		// Minting is a write-rank act, and the requested scope may never
		// exceed what the caller holds: a read PAT minting itself a write
		// or admin PAT (or a plain user minting admin) is the textbook
		// escalation — credentials only ever narrow.
		if !s.requireWriteRank(w, r) {
			return
		}
		if meta.ScopeRank(req.Scope) >= meta.ScopeRank(meta.ScopeAdmin) && !s.requireAdmin(w, r, "") {
			return
		}
		info := meta.TokenInfo{User: id.User, Name: req.Name, Scope: req.Scope, Created: time.Now().Unix()}
		if req.ExpiresDays > 0 {
			info.Expires = time.Now().Add(time.Duration(req.ExpiresDays) * 24 * time.Hour).Unix()
		}
		plaintext, err := meta.NewTokenPlaintext()
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		info.Hash = tokenid.Hash(plaintext)
		if err := info.Valid(); err != nil {
			writeErr(w, http.StatusBadRequest, "INVALID_ARG", err.Error())
			return
		}
		if err := tr.PutToken(r.Context(), info); err != nil {
			writeInternalErr(w, err)
			return
		}
		_, _ = tr.DeleteExpiredTokens(r.Context(), time.Now().Unix()) // lazy hygiene: sessions mint on every re-auth
		// The plaintext exists only in this response (docs/gateway/authorization.md §6).
		writeJSON(w, http.StatusOK, map[string]any{"token": plaintext, "hash": info.Hash, "scope": info.Scope, "expires": info.Expires})
	case r.Method == http.MethodGet && rest == "":
		user := id.User
		if r.URL.Query().Get("all") == "1" {
			if !s.requireAdmin(w, r, "") {
				return
			}
			user = ""
		}
		toks, err := tr.ListTokens(r.Context(), user)
		if err != nil {
			writeInternalErr(w, err)
			return
		}
		if toks == nil {
			toks = []meta.TokenInfo{} // "no tokens yet" is [], not null
		}
		writeJSON(w, http.StatusOK, map[string]any{"tokens": toks})
	case r.Method == http.MethodDelete && rest != "":
		hash := rest
		tok, err := tr.TokenByHash(r.Context(), hash)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		if tok.User != id.User && !s.requireAdmin(w, r, "") {
			return
		}
		if err := tr.RevokeToken(r.Context(), hash); err != nil {
			writeInternalErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"revoked": true})
	default:
		methodNotAllowed(w, "POST list, GET list, DELETE /<hash>")
	}
}
