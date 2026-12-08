package rpc

import (
	"net/http"

	"github.com/banyan-vcs/banyan/internal/meta"
)

// --- POST /api/v1/repack: merge a repo's pack fragments (docs/storage/storage.md §5, docs/storage/indexing-packing.md §3.2) ---

type repackRequest struct {
	Repo      string `json:"repo"`
	Threshold int    `json:"threshold"` // 0 = server default
}

func (s *Server) handleRepack(w http.ResponseWriter, r *http.Request) {
	var req repackRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if !s.requireAdmin(w, r, req.Repo) {
		return
	}
	res, err := s.Svc.Repack(r.Context(), req.Repo, req.Threshold)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- GET /api/v1/cluster/nodes: storage-node health view (cluster mode) ---

func (s *Server) handleClusterNodes(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r, "") {
		return
	}
	nodes, err, cluster := s.Svc.ClusterNodes(r.Context())
	if !cluster {
		writeJSON(w, http.StatusOK, map[string]any{"cluster": false, "nodes": []any{}})
		return
	}
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	nodes = nonNil(nodes)
	writeJSON(w, http.StatusOK, map[string]any{"cluster": true, "nodes": nodes})
}

// handleMetaBackup: POST /api/v1/meta/backup {"path": "..."} — online
// snapshot of the SQLite metadata plane (VACUUM INTO: readers and the
// single writer keep running; docs/storage/ha.md §8.4). Cluster backends answer 409:
// their backups belong to the database ecosystem's own tooling.
func (s *Server) handleMetaBackup(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r, "") {
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST only")
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Path == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARG", "path required")
		return
	}
	sql, ok := s.Meta.(*meta.SQLMetaStore)
	if !ok {
		writeErr(w, http.StatusConflict, "CONFLICT", "metadata backend does not support in-process backup")
		return
	}
	if err := sql.Backup(req.Path); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "path": req.Path})
}
