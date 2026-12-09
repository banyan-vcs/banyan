package rpc

import (
	"net/http"

	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/service"
)

// handleTree: GET /api/v1/tree?repo=<r>&rev=<branch>&path=/a/b[&sub=] —
// one directory level of the woven view as structured entries (the web
// code browser's lazy tree walk). rev "" = default branch, path "" = root.
func (s *Server) handleTree(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	repo := q.Get("repo")
	if repo == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARG", "repo required")
		return
	}
	if !s.requireFetch(w, r, repo, q.Get("sub")) || !s.requireVisibleRev(w, r, repo, q.Get("rev")) {
		return
	}
	if looksLikeOID(q.Get("rev")) && !s.requireVisibleCommit(w, r, repo, model.OID(q.Get("rev"))) {
		return
	}
	entries, err := s.Svc.ListTreeEntries(r.Context(), service.ResolveRequest{
		Repo: repo,
		Sub:  q.Get("sub"),
		Rev:  q.Get("rev"),
		Path: q.Get("path"),
	})
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	entries = nonNil(entries)
	writeJSON(w, http.StatusOK, treeResponse{
		Repo: repo, Rev: q.Get("rev"), Path: q.Get("path"),
		Count: len(entries), Entries: entries,
	})
}

type treeResponse struct {
	Repo    string                  `json:"repo"`
	Rev     string                  `json:"rev,omitempty"`
	Path    string                  `json:"path,omitempty"`
	Count   int                     `json:"count"`
	Entries []service.TreeEntryItem `json:"entries"`
}
