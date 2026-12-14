// Package storenode implements the storage role (docs/storage/ha.md §3): a dumb pack
// warehouse on local disk — PUT/GET/DELETE by (repo, packOID), content
// addressed, no metadata of its own. It heartbeats its address to the refs
// service; placement, holder sets and recovery all live elsewhere.
package storenode

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/banyan-vcs/banyan/internal/clusterauth"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// Server serves the storage role for one node.
type Server struct {
	NodeID    string
	Root      string // shard root on local disk
	Refs      string // refs service address (heartbeat target)
	Advertise string // address other roles use to reach this node
	// Token is the credential this node asks of every caller on its
	// /internal/* surface and carries on its heartbeat (internal/clusterauth).
	// Empty leaves the surface open — dev mode; the production posture
	// refuses to start without it.
	Token clusterauth.Token
	local *storage.LocalShardStore
	http  *http.Client
}

func New(nodeID, root, refsAddr, advertise string) *Server {
	return &Server{
		NodeID:    nodeID,
		Root:      root,
		Refs:      refsAddr,
		Advertise: advertise,
		local:     storage.NewLocalShardStore(root),
		http:      &http.Client{Timeout: 10 * time.Second},
	}
}

// Register mounts the internal pack endpoints behind the cluster token,
// whole: an endpoint added here stands behind the same gate.
func (s *Server) Register(mux *http.ServeMux) {
	inner := http.NewServeMux()
	inner.HandleFunc("/internal/pack", s.hPack)
	inner.HandleFunc("/internal/pack/rename", s.hRename)
	inner.HandleFunc("/internal/pack/delete-repo", s.hDeleteRepo)
	inner.HandleFunc("/internal/pack/list", s.hListPacks)
	inner.HandleFunc("/internal/pack/clean-tmp", s.hCleanTmp)
	inner.HandleFunc("/internal/keys", s.hKeys)
	inner.HandleFunc("/internal/object", s.hObject)
	inner.HandleFunc("/internal/status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"role":"storage"}`))
	})
	mux.Handle("/internal/", s.Token.Guard(inner))
}

// hListPacks enumerates the pack files under one storage key (fleet sweep
// input, docs/storage/ha.md §8.7): [{oid, mtime}] — the sweep diffs this against the
// central registry, keyed by the same storage key the gateway writes.
func (s *Server) hListPacks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	key := r.URL.Query().Get("repo")
	if key == "" {
		http.Error(w, "repo required", http.StatusBadRequest)
		return
	}
	packs, err := s.local.ListRepoPacks(key)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"packs": packs})
}

// hKeys enumerates the storage keys present on this node (whole-key phase
// of the fleet sweep: deleted repos and rename laggards).
func (s *Server) hKeys(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	keys, err := s.local.ListKeys()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
}

// hCleanTmp removes crashed-landing leftovers older than min_age_sec under
// one storage key (bounded janitor of the tmp+rename landing protocol).
func (s *Server) hCleanTmp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Repo      string `json:"repo"`
		MinAgeSec int    `json:"min_age_sec"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Repo == "" {
		http.Error(w, "repo required", http.StatusBadRequest)
		return
	}
	removed, reclaimed, err := s.local.CleanTmp(req.Repo, time.Duration(req.MinAgeSec)*time.Second)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"removed": removed, "bytes": reclaimed})
}

// hRename moves a repo directory between storage keys (named addressing,
// docs/storage/storage.md §6). Missing source = OK (idempotent re-runs); existing target is
// refused — the node is a warehouse, not a merger.
func (s *Server) hRename(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.From == "" || req.To == "" ||
		strings.ContainsAny(req.From, `/\`) || strings.ContainsAny(req.To, `/\`) {
		http.Error(w, "from and to required (single path segments)", http.StatusBadRequest)
		return
	}
	if err := s.local.RenameRepo(req.From, req.To); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// hDeleteRepo drops a repo's whole storage directory. Missing = OK
// (deletion is idempotent by contract). Keys may nest under hashed
// addressing; the store validates the path shape (clean relative, no
// traversal).
func (s *Server) hDeleteRepo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Repo string `json:"repo"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Repo == "" {
		http.Error(w, "repo required", http.StatusBadRequest)
		return
	}
	if err := s.local.DeleteRepo(req.Repo); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// hObject serves single-object extraction (docs/operations/performance.md P1-1): the pack's idx
// locates the object's offset; only that entry (plus its delta base chain)
// inflates. The response body is the raw object; X-Banyan-Type carries the
// git object type. Missing pack/idx/object answer 404 — the gateway falls
// back to the whole-pack path.
func (s *Server) hObject(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	repo, pack, oid := q.Get("repo"), model.OID(q.Get("pack")), model.OID(q.Get("oid"))
	if repo == "" || pack.IsZero() || oid.IsZero() {
		http.Error(w, "repo, pack and oid required", http.StatusBadRequest)
		return
	}
	t, data, err := s.local.GetObject(repo, pack, oid, storage.AlgoFromQuery(q.Get("algo")))
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Banyan-Type", string(t))
	_, _ = w.Write(data)
}

func (s *Server) hPack(w http.ResponseWriter, r *http.Request) {
	repo := r.URL.Query().Get("repo")
	oid := model.OID(r.URL.Query().Get("oid"))
	if repo == "" || oid.IsZero() {
		http.Error(w, "repo and oid required", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPut:
		// One streaming landing with the trailer verified by a trailing
		// hash window: the whole pack never transits node memory (the
		// gateway's spool-then-stream chain ends here, docs/storage/storage.md §4).
		idx := decodeIdx(r.Header.Get("X-Banyan-Idx"))
		if err := s.local.ReceivePack(repo, oid, r.ContentLength, r.Body, idx); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	case http.MethodGet, http.MethodHead:
		f, size, err := s.local.OpenPack(repo, oid)
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		if r.Method == http.MethodHead {
			return
		}
		_, _ = io.Copy(w, f) // disk → response, no memory transit
	case http.MethodDelete:
		s.local.DeletePack(repo, oid)
		w.WriteHeader(http.StatusOK)
	default:
		http.Error(w, "PUT, GET, HEAD or DELETE", http.StatusMethodNotAllowed)
	}
}

func decodeIdx(v string) []byte {
	if v == "" {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return nil // idx is an optimization artifact, never a correctness one
	}
	return raw
}

// HeartbeatLoop registers this node with the refs service until ctx is done.
func (s *Server) HeartbeatLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 3 * time.Second
	}
	beat := func() {
		body := []byte(`{"node_id":"` + s.NodeID + `","addr":"` + s.Advertise + `"}`)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Refs+"/internal/heartbeat", bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		s.Token.Sign(req)
		resp, err := s.http.Do(req)
		if err != nil {
			log.Printf("storenode %s: heartbeat: %v", s.NodeID, err)
			return
		}
		resp.Body.Close()
	}
	beat() // register immediately
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			beat()
		}
	}
}
