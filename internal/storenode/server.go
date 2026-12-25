// Package storenode implements the storage role (docs/storage/ha.md §3): a dumb pack
// warehouse on local disk — PUT/GET/DELETE by (repo, packOID), content
// addressed, no metadata of its own. It heartbeats its address to the refs
// service; placement, holder sets and recovery all live elsewhere.
package storenode

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/banyan-vcs/banyan/internal/clusterauth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// Server serves the storage role for one node.
type Server struct {
	NodeID    string
	Refs      string // refs service address (heartbeat target)
	Advertise string // address other roles use to reach this node
	// Token is the credential this node asks of every caller on its
	// /internal/* surface and carries on its heartbeat (internal/clusterauth).
	// Empty leaves the surface open — dev mode; the production posture
	// refuses to start without it.
	Token clusterauth.Token
	local *storage.LocalShardStore
}

func New(nodeID, root, refsAddr, advertise string) *Server {
	return &Server{
		NodeID:    nodeID,
		Refs:      refsAddr,
		Advertise: advertise,
		local:     storage.NewLocalShardStore(root),
	}
}

// Register mounts the internal pack endpoints behind the cluster token,
// whole: an endpoint added here stands behind the same gate.
func (s *Server) Register(mux *http.ServeMux) {
	inner := http.NewServeMux()
	inner.HandleFunc("/internal/pack", s.hPack) // several methods: switches on its own
	inner.HandleFunc("/internal/pack/idx", s.hIdx)
	inner.HandleFunc("/internal/pack/idx/build", post(s.hBuildIdx))
	inner.HandleFunc("/internal/pack/rename", post(s.hRename))
	inner.HandleFunc("/internal/pack/delete-repo", post(s.hDeleteRepo))
	inner.HandleFunc("/internal/pack/list", get(s.hListPacks))
	inner.HandleFunc("/internal/pack/clean-tmp", post(s.hCleanTmp))
	inner.HandleFunc("/internal/keys", get(s.hKeys))
	inner.HandleFunc("/internal/object", get(s.hObject))
	inner.HandleFunc("/internal/status", get(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]string{"role": "storage"})
	}))
	mux.Handle("/internal/", s.Token.Guard(inner))
}

// --- what the handlers share ---

// get and post are the two spellings of a warehouse endpoint: the method
// is settled here, the handler starts on its own concerns.
func get(h http.HandlerFunc) http.HandlerFunc  { return oneMethod(http.MethodGet, h) }
func post(h http.HandlerFunc) http.HandlerFunc { return oneMethod(http.MethodPost, h) }

func oneMethod(method string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			http.Error(w, method+" only", http.StatusMethodNotAllowed)
			return
		}
		h(w, r)
	}
}

// decode reads a JSON request; a body that does not decode is answered 400
// and reports false.
func decode[T any](w http.ResponseWriter, r *http.Request) (T, bool) {
	var v T
	if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return v, false
	}
	return v, true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// The write endpoints' bodies.
type (
	renameReq struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	repoReq struct {
		Repo string `json:"repo"`
	}
	cleanTmpReq struct {
		Repo      string `json:"repo"`
		MinAgeSec int    `json:"min_age_sec"`
	}
)

// --- the handlers ---

// hListPacks enumerates the pack files under one storage key (fleet sweep
// input, docs/storage/ha.md §8.7): [{oid, mtime}] — the sweep diffs this against the
// central registry, keyed by the same storage key the gateway writes.
func (s *Server) hListPacks(w http.ResponseWriter, r *http.Request) {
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
	writeJSON(w, map[string]any{"packs": packs})
}

// hKeys enumerates the storage keys present on this node (whole-key phase
// of the fleet sweep: deleted repos and rename laggards).
func (s *Server) hKeys(w http.ResponseWriter, _ *http.Request) {
	keys, err := s.local.ListKeys()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"keys": keys})
}

// hCleanTmp removes crashed-landing leftovers older than min_age_sec under
// one storage key (bounded janitor of the tmp+rename landing protocol).
func (s *Server) hCleanTmp(w http.ResponseWriter, r *http.Request) {
	req, ok := decode[cleanTmpReq](w, r)
	if !ok {
		return
	}
	if req.Repo == "" {
		http.Error(w, "repo required", http.StatusBadRequest)
		return
	}
	removed, reclaimed, err := s.local.CleanTmp(req.Repo, time.Duration(req.MinAgeSec)*time.Second)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"removed": removed, "bytes": reclaimed})
}

// hRename moves a repo directory between storage keys (named addressing,
// docs/storage/storage.md §6). Missing source = OK (idempotent re-runs); existing target is
// refused — the node is a warehouse, not a merger.
func (s *Server) hRename(w http.ResponseWriter, r *http.Request) {
	req, ok := decode[renameReq](w, r)
	if !ok {
		return
	}
	if req.From == "" || req.To == "" ||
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
	req, ok := decode[repoReq](w, r)
	if !ok {
		return
	}
	if req.Repo == "" {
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

// hPack serves the pack itself: PUT lands it, GET and HEAD stream it out
// of disk, DELETE drops it.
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
		if r.Header.Get("X-Banyan-Idx") == storage.IdxBuildHeader {
			s.buildIdx(w, repo, oid, r)
			return
		}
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

// buildIdx is the pack PUT for a gateway that sends no idx
// (docs/storage/distribution.md §4.2 step 2): the pack lands as on any PUT,
// then this node writes the idx for it from the bytes on its disk. The
// status goes out before the pass begins — indexing a large pack takes
// minutes, and no client should hold a status line that long — so the
// verdict is the body: ok once the idx is beside the pack. A pack the pass
// refuses is taken off the disk first; nothing unregistered stays behind.
// A caller that went away during the pass leaves the pack for the sweep.
func (s *Server) buildIdx(w http.ResponseWriter, repo string, oid model.OID, r *http.Request) {
	if err := s.local.ReceivePack(repo, oid, r.ContentLength, r.Body, nil); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	_, err := s.local.BuildIdx(repo, oid)
	if err == nil && r.Context().Err() != nil {
		return
	}
	if err != nil {
		s.local.DeletePack(repo, oid)
		fmt.Fprintf(w, "error: %s\n", strings.ReplaceAll(err.Error(), "\n", " "))
		return
	}
	fmt.Fprint(w, storage.IdxBuildOK)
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

// hIdx serves a pack's idx as its own file: PUT lands the request body as
// the idx — the transport for an idx too large for the pack PUT's header —
// and GET streams it back out, the copy a replica makes of a pack it does
// not hold. The pack is landed first in both directions; an idx with no
// pack beside it is refused.
func (s *Server) hIdx(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	repo, oid := q.Get("repo"), model.OID(q.Get("oid"))
	if repo == "" || oid.IsZero() {
		http.Error(w, "repo and oid required", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPut:
		if err := s.local.ReceiveIdx(repo, oid, r.ContentLength, r.Body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		f, size, err := s.local.OpenIdx(repo, oid)
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		_, _ = io.Copy(w, f)
	default:
		http.Error(w, "PUT or GET", http.StatusMethodNotAllowed)
	}
}

// hBuildIdx writes the idx for a pack this node already holds — the repair
// of a copy that landed without one (a replica made from a source that had
// none) — and answers it. The pass is synchronous; the caller is the
// reconciler or the sweep, never a client's push.
func (s *Server) hBuildIdx(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	repo, oid := q.Get("repo"), model.OID(q.Get("oid"))
	if repo == "" || oid.IsZero() {
		http.Error(w, "repo and oid required", http.StatusBadRequest)
		return
	}
	idx, err := s.local.BuildIdx(repo, oid)
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(idx)))
	_, _ = w.Write(idx)
}

// HeartbeatLoop registers this node with the refs service until ctx is
// done. The beat rides the shared refs client (internal/meta): the same
// token, the same error handling as every other caller of that surface.
func (s *Server) HeartbeatLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 3 * time.Second
	}
	refs := meta.NewRefsClient(s.Refs)
	refs.Token = s.Token
	refs.HTTP.Timeout = 10 * time.Second // one small POST, nothing streams
	beat := func() {
		if err := refs.Heartbeat(ctx, s.NodeID, s.Advertise); err != nil {
			log.Printf("storenode %s: heartbeat: %v", s.NodeID, err)
		}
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
