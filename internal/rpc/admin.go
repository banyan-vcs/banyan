package rpc

import (
	"errors"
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
// single writer keep running; docs/storage/ha.md, its status note). Two
// refusals answer 409, as the contract says: a metadata plane that is not
// SQLite — a cluster gateway's remote one, or a MySQL/PostgreSQL store —
// keeps no in-process backup, and a path that exists is never overwritten.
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
	const unsupported = "metadata backend does not support in-process backup; its backups belong to the database's own tooling"
	sql, ok := s.Meta.(*meta.SQLMetaStore)
	if !ok {
		writeErr(w, http.StatusConflict, "CONFLICT", unsupported)
		return
	}
	if err := sql.Backup(req.Path); err != nil {
		switch {
		case errors.Is(err, meta.ErrBackupUnsupported):
			writeErr(w, http.StatusConflict, "CONFLICT", unsupported)
		case errors.Is(err, meta.ErrBackupExists):
			writeErr(w, http.StatusConflict, "CONFLICT_BACKUP_PATH", "backup path already exists: a snapshot is never overwritten")
		default:
			writeInternalErr(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "path": req.Path})
}
