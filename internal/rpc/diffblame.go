// Path diff and blame on the JSON surface (docs/gateway/service-api.md §3, docs/project/roadmap.md M2/M3):
// /api/v1/diff and /api/v1/blame delegate to an injected DiffBlameEngine
// (wired to internal/gitaly.Engines at composition time in cmd/banyand) so
// internal/rpc stays decoupled from internal/gitaly.
package rpc

import (
	"context"
	"net/http"
)

// DiffBlameEngine renders git-format unified diffs and blame porcelain text.
type DiffBlameEngine interface {
	DiffText(ctx context.Context, repo, from, to, path string) (string, error)
	BlameText(ctx context.Context, repo, rev, path string) (string, error)
}

// handleDiff: GET /api/v1/diff?repo=&from=&to=&path=
// (path optional: exact file, or directory prefix with a trailing slash).
func (s *Server) handleDiff(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	repo, from, to := q.Get("repo"), q.Get("from"), q.Get("to")
	if repo == "" || from == "" || to == "" {
		writeJSON(w, http.StatusBadRequest, errEnvelope{Error: errBody{Code: "INVALID_ARG", Message: "repo, from and to required"}})
		return
	}
	if s.DiffBlame == nil {
		writeJSON(w, http.StatusNotImplemented, errEnvelope{Error: errBody{Code: "NOT_IMPLEMENTED", Message: "diff/blame engine not configured"}})
		return
	}
	text, err := s.DiffBlame.DiffText(r.Context(), repo, from, to, q.Get("path"))
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(text))
}

// handleBlame: GET /api/v1/blame?repo=&rev=&path= — git blame
// --line-porcelain text at one revision.
func (s *Server) handleBlame(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	repo, rev, path := q.Get("repo"), q.Get("rev"), q.Get("path")
	if repo == "" || rev == "" || path == "" {
		writeJSON(w, http.StatusBadRequest, errEnvelope{Error: errBody{Code: "INVALID_ARG", Message: "repo, rev and path required"}})
		return
	}
	if s.DiffBlame == nil {
		writeJSON(w, http.StatusNotImplemented, errEnvelope{Error: errBody{Code: "NOT_IMPLEMENTED", Message: "diff/blame engine not configured"}})
		return
	}
	text, err := s.DiffBlame.BlameText(r.Context(), repo, rev, path)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(text))
}
