package rpc

// The repository owner over HTTP (docs/design/branch-protection.md §6):
// who may protect a repository, change its rules and manage its members.
// The field grants that right and changes no access — the policy stack
// still decides who reads and pushes.

import (
	"net/http"
	"strings"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
)

// handleRepoOwner serves /api/v1/repos/<repo>/owner: GET answers the owner
// on the record and where the caller stands in the repository; PUT
// transfers the owner. The owner on the record — or a member of owner rank —
// and a service administrator may transfer; a repository that names no
// owner takes its first one from an administrator alone, where the policy
// can say who that is.
func (s *Server) handleRepoOwner(w http.ResponseWriter, r *http.Request, repo string) {
	info, err := s.Meta.GetRepo(r.Context(), repo)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	switch r.Method {
	case http.MethodGet:
		if !s.actingRead(w, r) {
			return
		}
		s.writeRepoOwner(w, r, info)
	case http.MethodPut:
		var req struct {
			Owner string `json:"owner"`
		}
		if !decodeBody(w, r, &req) {
			return
		}
		// A name is a name: no whitespace in it. The repository does not
		// check it against the deployment's users — which names can log in
		// is the policy stack's affair, and not every stack can say.
		if strings.ContainsAny(req.Owner, " \t\r\n") {
			writeJSON(w, http.StatusBadRequest, errEnvelope{Error: errBody{Code: "INVALID_ARG", Message: "owner: a user name, no whitespace; empty clears it"}})
			return
		}
		if info.Owner == "" {
			// Nobody holds the right yet: an administrator hands it out
			// first. A policy that cannot say who is an administrator keeps
			// the gate open, as it does for the membership tables — closing
			// it would lock the administrators out.
			if ac, ok := s.Auth.(auth.AdminChecker); ok {
				if !ac.CanAdmin(s.Auth.Identify(r), repo) {
					writeJSON(w, http.StatusForbidden, errEnvelope{Error: errBody{
						Code:    "FORBIDDEN",
						Message: "a repository without an owner takes its first one from a service administrator"}})
					return
				}
			}
		}
		if !s.requireRepoOwner(w, r, repo, "the repository owner") {
			return
		}
		if err := s.Meta.SetRepoOwner(r.Context(), repo, req.Owner); err != nil {
			writeServiceErr(w, err)
			return
		}
		info.Owner = req.Owner
		s.writeRepoOwner(w, r, info)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, errEnvelope{Error: errBody{Code: "INVALID_ARG", Message: "GET or PUT"}})
	}
}

// writeRepoOwner answers the owner and where the caller stands: a service
// administrator (above every rule), the repository owner, or a developer —
// which is everybody on the dev plane, where there is no identity.
func (s *Server) writeRepoOwner(w http.ResponseWriter, r *http.Request, info meta.RepoInfo) {
	var id auth.Identity
	if s.Auth != nil {
		id = s.Auth.Identify(r)
	}
	admin, rank := auth.WriteRank(s.Auth, id, info.ID)
	standing := rank
	if admin {
		standing = "admin"
	}
	writeJSON(w, http.StatusOK, map[string]string{"repo": info.ID, "owner": info.Owner, "viewer_rank": standing})
}
