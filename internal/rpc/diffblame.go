// Path diff and blame on the JSON surface (docs/gateway/service-api.md §3, docs/project/roadmap.md M2/M3):
// /api/v1/diff and /api/v1/blame delegate to an injected DiffBlameEngine
// (wired to internal/gitaly.Engines at composition time in cmd/banyand) so
// internal/rpc stays decoupled from internal/gitaly.
package rpc

import (
	"context"
	"net/http"

	"github.com/banyan-vcs/banyan/internal/model"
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
		writeErr(w, http.StatusBadRequest, "INVALID_ARG", "repo, from and to required")
		return
	}
	if !s.requireFetch(w, r, repo, "") || !s.requireVisibleRev(w, r, repo, from) || !s.requireVisibleRev(w, r, repo, to) {
		return
	}
	if s.DiffBlame == nil {
		writeErr(w, http.StatusNotImplemented, "NOT_IMPLEMENTED", "diff/blame engine not configured")
		return
	}
	for _, side := range []string{from, to} {
		if base := refName(side); looksLikeOID(base) && !s.requireVisibleCommit(w, r, repo, model.OID(base)) {
			return
		}
	}
	text, err := s.DiffBlame.DiffText(r.Context(), repo, from, to, q.Get("path"))
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(text))
}

// handleBlame: GET /api/v1/blame?repo=&rev=&path=[&sub=/dir] — git blame
// --line-porcelain text at one revision. With sub the revision is read at
// the directory: its view head there, the commit a clone of the directory
// shows; the engine then blames that commit as any other.
func (s *Server) handleBlame(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	repo, rev, path, sub := q.Get("repo"), q.Get("rev"), q.Get("path"), q.Get("sub")
	if repo == "" || rev == "" || path == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARG", "repo, rev and path required")
		return
	}
	if !s.requireFetch(w, r, repo, sub) || !s.requireVisibleRev(w, r, repo, rev) {
		return
	}
	if s.DiffBlame == nil {
		writeErr(w, http.StatusNotImplemented, "NOT_IMPLEMENTED", "diff/blame engine not configured")
		return
	}
	if base := refName(rev); looksLikeOID(base) && !s.requireVisibleCommit(w, r, repo, model.OID(base)) {
		return
	}
	if sub != "" {
		head, err := s.Svc.SubtreeRev(r.Context(), repo, sub, rev)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		if head.IsZero() {
			writeErr(w, http.StatusNotFound, "NOT_FOUND", rev+": no commit at that path")
			return
		}
		rev = string(head)
	}
	text, err := s.DiffBlame.BlameText(r.Context(), repo, rev, path)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(text))
}
