package rpc

import (
	"errors"
	"net/http"
	"strings"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/service"
)

// (docs/design/branch-protection.md §6): the acting user, except on the dev
// plane, which has no identity, and behind a console, which creates as a
// service and keeps ownership in its own snapshot. Empty records nothing.
func (s *Server) createdBy(r *http.Request) string {
	if s.Auth == nil || auth.ConsoleFronted(s.Auth) {
		return ""
	}
	return s.Auth.Identify(r).User
}

// --- GET /api/v1/repos: repo registry ---

func (s *Server) handleRepos(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		// Repository creation for the management surface (docs/gateway/authorization.md sec.5, the
		// web tier): the same registry the git-surface auto-create uses.
		// Parent (docs/design/data-model.md §14) optionally nests the new repo under an
		// existing one — organizational metadata only, names stay flat.
		var req struct {
			Name        string `json:"name"`
			Parent      string `json:"parent"`
			Group       string `json:"group"`
			Description string `json:"description"`
		}
		if !decodeBody(w, r, &req) {
			return
		}
		if req.Name == "" || strings.Contains(req.Name, "/") {
			writeErr(w, http.StatusBadRequest, "INVALID_ARG", "name required, single path segment")
			return
		}
		if req.Parent == req.Name {
			writeErr(w, http.StatusBadRequest, "INVALID_ARG", "a repo cannot be its own parent")
			return
		}
		// A metadata-plane write: scoped credentials need write rank
		// (docs/gateway/authorization.md §8b) — unscoped identities keep the authenticated gate;
		// the not-yet-existing repo is unknown to per-repo policy by
		// construction, and the console authorizes creation on its side.
		if !s.requireWriteRank(w, r) {
			return
		}
		err := s.Svc.CreateRepoWithMetadata(r.Context(), service.CreateRepoOptions{
			Name:        req.Name,
			Owner:       s.createdBy(r),
			Parent:      req.Parent,
			Group:       req.Group,
			Description: req.Description,
		})
		if errors.Is(err, service.ErrGroupsUnavailable) {
			writeErr(w, http.StatusNotFound, "NOT_FOUND", err.Error())
			return
		}
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"name": req.Name, "parent": req.Parent})
	default:
		repos, err := s.Svc.ListRepos(r.Context())
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		// The list is the caller's: a repository they may neither fetch nor
		// manage is not in it (the read gate, docs/gateway/authorization.md §2).
		rows := make([]stakeRow, 0, len(repos))
		for _, repo := range repos {
			rows = append(rows, stakeRow{ID: repo.ID, Owner: repo.Owner})
		}
		stake := s.stakes(r, rows)
		listed := make([]service.RepoSummary, 0, len(repos))
		for _, repo := range repos {
			if stake[repo.ID] {
				listed = append(listed, repo)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"repos": listed})
	}
}

// --- GET/PUT /api/v1/repos/<repo>/placement: per-repo replica target (docs/storage/ha.md §6) ---

// handleRepoDelete removes a repository (docs/storage/storage.md §6): the
// stored objects first, then the registry row and every row keyed by the
// name. Management, so admin (docs/gateway/authorization.md §5). An unknown
// repository answers 404 rather than a second 200: the caller may have
// misspelled the name.
func (s *Server) handleRepoDelete(w http.ResponseWriter, r *http.Request, repo string) {
	if r.Method != http.MethodDelete {
		methodNotAllowed(w, "DELETE")
		return
	}
	if !s.requireAdmin(w, r, repo) {
		return
	}
	if _, err := s.Meta.GetRepo(r.Context(), repo); err != nil {
		writeServiceErr(w, err)
		return
	}
	if err := s.Objects.DeleteRepo(r.Context(), repo); err != nil {
		writeServiceErr(w, err)
		return
	}
	s.tips.drop(repo)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

type repoSubRoute struct {
	minParts int
	maxParts int // 0 = unbounded
	// admin takes the administrator on every method. With readsToo the GET
	// is anyone's with a stake in the repository instead: the switch itself
	// is no secret, and a developer deciding whether a rollback push will
	// land reads it; changing it stays management.
	admin    bool
	readsToo bool
	handle   func(s *Server, w http.ResponseWriter, r *http.Request, parts []string)
}

// repoSubRoutes maps the second path segment of /api/v1/repos/<repo>/<sub>
// to its handler and access gate. Repo management is admin territory
// (docs/gateway/authorization.md §5); size stays a plain repo stat for any
// authenticated member; group and description are organizational/display
// metadata (write rank on PUT); owner is gated where it is served.
var repoSubRoutes = map[string]repoSubRoute{
	"merge-requests": {minParts: 2, handle: (*Server).handleMergeRequests},
	"branch-rules":   {minParts: 2, handle: (*Server).handleBranchRules},
	"members": {minParts: 2, handle: func(s *Server, w http.ResponseWriter, r *http.Request, parts []string) {
		s.handleRepoMembers(w, r, parts[0])
	}},
	"raw": {minParts: 3, handle: (*Server).handleRaw},
	"owner": {minParts: 2, maxParts: 2, handle: func(s *Server, w http.ResponseWriter, r *http.Request, parts []string) {
		s.handleRepoOwner(w, r, parts[0])
	}},
	"group": {minParts: 2, maxParts: 2, handle: func(s *Server, w http.ResponseWriter, r *http.Request, parts []string) {
		s.handleRepoGroup(w, r, parts[0])
	}},
	"description": {minParts: 2, maxParts: 2, handle: func(s *Server, w http.ResponseWriter, r *http.Request, parts []string) {
		s.handleRepoDescription(w, r, parts[0])
	}},
	"size": {minParts: 2, maxParts: 2, handle: func(s *Server, w http.ResponseWriter, r *http.Request, parts []string) {
		s.handleRepoSize(w, r, parts[0])
	}},
	"parent": {minParts: 2, maxParts: 2, admin: true, handle: func(s *Server, w http.ResponseWriter, r *http.Request, parts []string) {
		s.handleRepoParent(w, r, parts[0])
	}},
	"hooks": {minParts: 2, maxParts: 2, admin: true, handle: func(s *Server, w http.ResponseWriter, r *http.Request, parts []string) {
		s.handleRepoHooks(w, r, parts[0])
	}},
	"subtree-access": {minParts: 2, maxParts: 2, admin: true, handle: func(s *Server, w http.ResponseWriter, r *http.Request, parts []string) {
		s.handleRepoSubtreeAccess(w, r, parts[0])
	}},
	"rename": {minParts: 2, maxParts: 2, admin: true, handle: func(s *Server, w http.ResponseWriter, r *http.Request, parts []string) {
		s.handleRepoRename(w, r, parts[0])
	}},
	"force-push": {minParts: 2, maxParts: 2, admin: true, readsToo: true, handle: func(s *Server, w http.ResponseWriter, r *http.Request, parts []string) {
		s.handleRepoForcePush(w, r, parts[0])
	}},
	"placement": {minParts: 2, maxParts: 2, admin: true, readsToo: true, handle: func(s *Server, w http.ResponseWriter, r *http.Request, parts []string) {
		s.handleRepoPlacement(w, r, parts[0])
	}},
}

func (s *Server) handleRepoSub(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	// The repository itself, with no sub-resource after it.
	if len(parts) == 1 {
		s.handleRepoDelete(w, r, parts[0])
		return
	}
	route, ok := repoSubRoutes[parts[1]]
	if !ok || len(parts) < route.minParts || (route.maxParts > 0 && len(parts) > route.maxParts) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "want /api/v1/repos/<repo>/(placement|rename|force-push|size|hooks|subtree-access|parent|group|description|owner|members|raw/<path>)")
		return
	}
	// A route with readsToo answers its GET to anyone with a stake in the
	// repository; its every other method, and every method of the other
	// management routes, takes the administrator.
	read := r.Method == http.MethodGet
	if route.admin && !(read && route.readsToo) && !s.requireAdmin(w, r, parts[0]) {
		return
	}
	if read && route.readsToo && !s.requireStake(w, r, parts[0]) {
		return
	}
	// A non-management read under the repository takes a stake in it; the
	// content routes (raw, merge requests) ask fetch permission themselves,
	// at their own anchor.
	if !route.admin && read && parts[1] != "raw" && parts[1] != "merge-requests" {
		if !s.requireStake(w, r, parts[0]) {
			return
		}
	}
	route.handle(s, w, r, parts)
}

func (s *Server) handleRepoDescription(w http.ResponseWriter, r *http.Request, repo string) {
	// GET/PUT the display one-liner: both take a stake in the repository
	// (the read gate, readgate.go), PUT the write rank too.
	switch r.Method {
	case http.MethodGet:
		info, err := s.Meta.GetRepo(r.Context(), repo)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"repo": repo, "description": info.Description})
	case http.MethodPut:
		var req struct {
			Description string `json:"description"`
		}
		if !decodeBody(w, r, &req) {
			return
		}
		if !s.requireWriteRank(w, r) || !s.requireStake(w, r, repo) {
			return
		}
		if err := s.Meta.SetRepoDescription(r.Context(), repo, req.Description); err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"repo": repo, "description": req.Description})
	default:
		methodNotAllowed(w, "GET or PUT")
	}
}

func (s *Server) handleRepoParent(w http.ResponseWriter, r *http.Request, repo string) {
	// The hierarchy link (docs/design/data-model.md §14). Re-homing an existing repo is
	// repo management — the outer requireAdmin gate covers it; cycle
	// and depth validation live in the store.
	switch r.Method {
	case http.MethodGet:
		info, err := s.Meta.GetRepo(r.Context(), repo)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"repo": repo, "parent": info.Parent})
	case http.MethodPut:
		var req struct {
			Parent string `json:"parent"`
		}
		if !decodeBody(w, r, &req) {
			return
		}
		if err := s.Meta.SetRepoParent(r.Context(), repo, req.Parent); err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"repo": repo, "parent": req.Parent})
	default:
		methodNotAllowed(w, "GET or PUT")
	}
}

func (s *Server) handleRepoHooks(w http.ResponseWriter, r *http.Request, repo string) {
	// Receive-hook registry (docs/gateway/git-compat.md §7): registrations live in the
	// metadata plane so every gateway evaluates the same hooks. Same
	// authentication gate as repo administration.
	switch r.Method {
	case http.MethodGet:
		hooks, err := s.Meta.ListHooks(r.Context(), repo)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"repo": repo, "hooks": hooks})
	case http.MethodPut:
		var hook meta.HookInfo
		if !decodeBody(w, r, &hook) {
			return
		}
		// Asked here, not left to the store: its refusal is plain
		// text no table translates, and read as INTERNAL it was.
		if err := hook.Valid(); err != nil {
			writeErr(w, http.StatusBadRequest, "INVALID_ARG", err.Error())
			return
		}
		if err := s.Meta.SetHook(r.Context(), repo, hook); err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		if id == "" {
			writeErr(w, http.StatusBadRequest, "INVALID_ARG", "id query parameter required")
			return
		}
		if err := s.Meta.DeleteHook(r.Context(), repo, id); err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		methodNotAllowed(w, "GET, PUT or DELETE")
	}
}

func (s *Server) handleRepoSubtreeAccess(w http.ResponseWriter, r *http.Request, repo string) {
	// Runtime directory access rules (docs/gateway/authorization.md §8): fetch AND push of a
	// subtree anchor (and everything deeper) restricted to an allowlist.
	// Same admin gate as the other management rows; deployments whose
	// metadata plane carries no rule store answer 404 (the token-layer
	// precedent).
	rs, ok := s.Meta.(meta.SubtreeRuleStore)
	if !ok {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "subtree rules not available on this deployment's metadata plane")
		return
	}
	switch r.Method {
	case http.MethodGet:
		rules, err := rs.SubtreeRules(r.Context(), repo)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		rules = nonNil(rules)
		writeJSON(w, http.StatusOK, map[string]any{"repo": repo, "rules": rules})
	case http.MethodPut:
		var rule meta.SubtreeRule
		if !decodeBody(w, r, &rule) {
			return
		}
		if err := rule.Valid(); err != nil {
			writeErr(w, http.StatusBadRequest, "INVALID_ARG", err.Error())
			return
		}
		if err := rs.SetSubtreeRule(r.Context(), repo, rule); err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case http.MethodDelete:
		path := r.URL.Query().Get("path")
		if !meta.ValidSubtreePath(path) {
			writeErr(w, http.StatusBadRequest, "INVALID_ARG", "path query parameter required (anchor form: / or /a/b)")
			return
		}
		if err := rs.DeleteSubtreeRule(r.Context(), repo, path); err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		methodNotAllowed(w, "GET, PUT or DELETE")
	}
}

func (s *Server) handleRepoSize(w http.ResponseWriter, r *http.Request, repo string) {
	// Repo-scale statistics (docs/operations/performance.md §6): total pack bytes + pack count —
	// the number the full-clone budget enforces.
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	bytes, packs, err := s.Svc.RepoSize(r.Context(), repo)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repo": repo, "bytes": bytes, "packs": packs})
}

func (s *Server) handleRepoRename(w http.ResponseWriter, r *http.Request, repo string) {
	// Repository rename (docs/storage/storage.md §6): hashed addressing flips the
	// registry alone; named addressing moves every storage location
	// first. Same authentication gate as repo creation (docs/gateway/authorization.md §5 —
	// fine-grained RPC authz is the listed follow-up).
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	var req struct {
		To string `json:"to"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if req.To == "" || strings.Contains(req.To, "/") {
		writeErr(w, http.StatusBadRequest, "INVALID_ARG", "to required, single path segment")
		return
	}
	if err := s.Objects.RenameRepo(r.Context(), repo, req.To); err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"from": repo, "to": req.To})
}

func (s *Server) handleRepoForcePush(w http.ResponseWriter, r *http.Request, repo string) {
	// Repo-level force-push switch (docs/gateway/git-compat.md §6a): the subtree rollback
	// guard is default-on; enabling this switch is an explicit
	// administrative opt-in to history-rewriting subtree pushes. Same
	// authentication gate as repo creation.
	switch r.Method {
	case http.MethodGet:
		enabled, err := s.Svc.GetForcePush(r.Context(), repo)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"repo": repo, "enabled": enabled})
	case http.MethodPut:
		var req struct {
			Enabled bool `json:"enabled"`
		}
		if !decodeBody(w, r, &req) {
			return
		}
		if err := s.Svc.SetForcePush(r.Context(), repo, req.Enabled); err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		methodNotAllowed(w, "GET or PUT")
	}
}

func (s *Server) handleRepoPlacement(w http.ResponseWriter, r *http.Request, repo string) {
	switch r.Method {
	case http.MethodGet:
		replicas, err := s.Svc.GetPlacement(r.Context(), repo)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"repo": repo, "replicas": replicas})
	case http.MethodPut:
		var req struct {
			Replicas int `json:"replicas"`
		}
		if !decodeBody(w, r, &req) {
			return
		}
		if err := s.Svc.SetPlacement(r.Context(), repo, req.Replicas); err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		methodNotAllowed(w, "GET or PUT")
	}
}
