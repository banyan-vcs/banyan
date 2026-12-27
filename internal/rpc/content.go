package rpc

import (
	"log"
	"net/http"
	"strings"

	"github.com/banyan-vcs/banyan/internal/cliproto"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/service"
)

// --- POST /api/v1/objects: batch per-object locate (lazy backfill, docs/gateway/git-compat.md §4) ---

type objectsRequest struct {
	Repo string      `json:"repo"`
	OIDs []model.OID `json:"oids"`
}

type objectMeta struct {
	Type string `json:"type"`
	Size int64  `json:"size"`
	Pack string `json:"pack"`
	Node string `json:"node"`
}

type objectsResponse struct {
	Found   map[string]objectMeta `json:"found"`
	Missing []string              `json:"missing"`
}

func (s *Server) handleObjects(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.objectsGet(w, r)
	case http.MethodPost:
		s.objectsLocate(w, r)
	default:
		methodNotAllowed(w, "GET or POST")
	}
}

// objectsGet: GET /api/v1/objects?repo=<r>&oid=<o> — single-object content
// fetch (cat / thin-client pending-blob backfill).
func (s *Server) objectsGet(w http.ResponseWriter, r *http.Request) {
	repo, oid := r.URL.Query().Get("repo"), model.OID(r.URL.Query().Get("oid"))
	if repo == "" || oid.IsZero() {
		writeErr(w, http.StatusBadRequest, "INVALID_ARG", "repo and oid required")
		return
	}
	if !s.requireFetch(w, r, repo, "") {
		return
	}
	t, data, err := s.Svc.GetObject(r.Context(), repo, oid)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Banyan-Type", string(t))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) objectsLocate(w http.ResponseWriter, r *http.Request) {
	var req objectsRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if !s.requireFetch(w, r, req.Repo, "") {
		return
	}
	locs, err := s.Meta.LocateObjects(r.Context(), req.Repo, req.OIDs)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	resp := objectsResponse{Found: map[string]objectMeta{}, Missing: []string{}}
	known := map[string]bool{}
	for _, oid := range req.OIDs {
		known[string(oid)] = true
	}
	for oid, loc := range locs {
		if !known[string(oid)] {
			continue
		}
		t := "unknown"
		if ot, _, rerr := s.Objects.Raw(r.Context(), req.Repo, oid); rerr == nil {
			t = string(ot)
		}
		resp.Found[string(oid)] = objectMeta{Type: t, Pack: string(loc.PackOID), Node: loc.NodeID}
	}
	for _, oid := range req.OIDs {
		if _, ok := resp.Found[string(oid)]; !ok {
			resp.Missing = append(resp.Missing, string(oid))
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// --- POST /api/v1/objects/content: verified object upload (CLI pre-commit blobs) ---

type contentRequest struct {
	Repo    string              `json:"repo"`
	Objects []service.PutObject `json:"objects"`
}

func (s *Server) handleObjectsContent(w http.ResponseWriter, r *http.Request) {
	// Binary frames (Content-Type negotiation, docs/operations/performance.md
	// §9 A2): per-record zlib, no base64 — the CLI's default uplink. The JSON
	// body stays for older clients and non-CLI consumers.
	if strings.HasPrefix(r.Header.Get("Content-Type"), cliproto.ContentTypeObjects) {
		repo, objs, err := cliproto.ParseObjectsFrame(r.Body)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "INVALID_BODY", err.Error())
			return
		}
		if !s.requirePush(w, r, repo, "", "") {
			return
		}
		if err := s.Svc.PutObjects(r.Context(), repo, putObjectsFromFrame(objs)); err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	var req contentRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if !s.requirePush(w, r, req.Repo, "", "") {
		return
	}
	if err := s.Svc.PutObjects(r.Context(), req.Repo, req.Objects); err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func putObjectsFromFrame(objs []cliproto.ObjectRecord) []service.PutObject {
	out := make([]service.PutObject, 0, len(objs))
	for _, o := range objs {
		out = append(out, service.PutObject{OID: model.OID(o.OID), Type: o.Type, Data: o.Data})
	}
	return out
}

// handleProto: GET /api/v1/proto — the CLI protocol capability broadcast
// (docs/client/cli.md §4.4, the multi-version contract). A banyand that

// handleObjectsBatch: POST /api/v1/objects/batch {repo, oids} — the blob
// backfill downlink (docs/operations/performance.md §9 D): the thin
// client's pending blobs (>inlineLimit) stop being one serial GET each —
// a chunk rides ONE connection as a zlib-framed stream. Missing oids are
// simply absent from the frame; the caller's per-oid fallback reports
// them with context. The client bounds each chunk, so the gathered slice
// stays inside one request's memory window.
func (s *Server) handleObjectsBatch(w http.ResponseWriter, r *http.Request) {
	var req objectsRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Repo == "" || len(req.OIDs) == 0 {
		writeErr(w, http.StatusBadRequest, "INVALID_ARG", "repo and oids required")
		return
	}
	if !s.requireFetch(w, r, req.Repo, "") {
		return
	}
	var records []cliproto.ObjectRecord
	for _, oid := range req.OIDs {
		t, data, err := s.Svc.GetObject(r.Context(), req.Repo, oid)
		if err != nil {
			continue // absent from the frame: the client falls back per-oid
		}
		records = append(records, cliproto.ObjectRecord{OID: string(oid), Type: string(t), Data: data})
	}
	w.Header().Set("Content-Type", cliproto.ContentTypeObjects)
	w.WriteHeader(http.StatusOK)
	if err := cliproto.WriteObjectsFrame(w, req.Repo, cliproto.AlgoName(s.Algo), records); err != nil {
		log.Printf("objects/batch %s: frame encode: %v", req.Repo, err)
	}
}

// --- GET /api/v1/timelines: anchor/timeline enumeration ---

func (s *Server) handleTimelines(w http.ResponseWriter, r *http.Request) {
	repo := r.URL.Query().Get("repo")
	if repo == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARG", "repo required")
		return
	}
	if !s.requireFetch(w, r, repo, "") {
		return
	}
	tls, err := s.Svc.Timelines(r.Context(), repo)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	tls = s.visibleTimelines(r, repo, tls)
	writeJSON(w, http.StatusOK, map[string]any{"repo": repo, "timelines": tls})
}

// --- GET /api/v1/subtrees: the repo's directory timelines as a management
// listing (docs/gateway/authorization.md §8, docs/integration/gitlab-integration.md) — /.woven internals and aux refs filtered,
// branch heads decorated with their last commit, projected marks the
// refs/banyan/tree/<dir> projection set. ---

func (s *Server) handleSubtrees(w http.ResponseWriter, r *http.Request) {
	repo := r.URL.Query().Get("repo")
	if repo == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARG", "repo required")
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	if !s.requireFetch(w, r, repo, "") {
		return
	}
	subs, err := s.Svc.Subtrees(r.Context(), repo)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	branch, err := s.Svc.DefaultBranch(r.Context(), repo)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repo": repo, "defaultBranch": branch, "subtrees": subs})
}

// --- POST /api/v1/fetch-trees: thin-client materialization (docs/client/cli.md §4.1) ---

func (s *Server) handleFetchTrees(w http.ResponseWriter, r *http.Request) {
	var req service.FetchRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if !s.requireFetch(w, r, req.Repo, req.Sub) || !s.requireVisibleRev(w, r, req.Repo, req.Rev) {
		return
	}
	if looksLikeOID(req.Rev) {
		if !s.requireVisibleCommit(w, r, req.Repo, model.OID(req.Rev)) {
			return
		}
	}
	res, err := s.Svc.FetchTrees(r.Context(), req)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	if !res.Head.IsZero() {
		w.Header().Set("ETag", "\""+string(res.Head)+"\"")
	}
	// The contract types these collections as non-null (api/README.md): where
	// the service has none, every framing carries empty ones. The binary
	// header is JSON too, and must decode to what the JSON face decodes to.
	if res.Trees == nil {
		res.Trees = map[string][]byte{}
	}
	if res.Blobs == nil {
		res.Blobs = map[string][]byte{}
	}
	res.Pending = nonNil(res.Pending)
	// Binary framing on request ("format":"bin") — the thin CLI's dominant
	// transfer drops JSON's base64 +33% (docs/operations/performance.md P1-2). JSON stays default.
	// "binz" is the v2 framing: per-record zlib + delta records (§9 A1+C) —
	// the response Content-Type tells the client which one it got, so an
	// older server silently degrades to v1/JSON and a newer one upgrades.
	switch req.Format {
	case "binz":
		w.Header().Set("Content-Type", cliproto.ContentTypeV2)
		w.WriteHeader(http.StatusOK)
		if err := cliproto.WriteV2(w, cliproFetch(res), s.Algo); err != nil {
			log.Printf("fetch-trees %s: binary v2 encode: %v", req.Repo, err)
		}
	case "bin":
		w.Header().Set("Content-Type", cliproto.ContentTypeV1)
		w.WriteHeader(http.StatusOK)
		if err := cliproto.WriteV1(w, cliproFetch(res), s.Algo); err != nil {
			log.Printf("fetch-trees %s: binary encode: %v", req.Repo, err)
		}
	default:
		writeJSON(w, http.StatusOK, res)
	}
}

// cliproFetch converts the service-layer result into the shared CLI
// protocol shape (string OIDs; internal/cliproto owns the framing both
// ends speak).
func cliproFetch(res *service.FetchResult) *cliproto.FetchResult {
	out := &cliproto.FetchResult{
		Branch: res.Branch, Head: string(res.Head), Tree: string(res.Tree), Full: res.Full,
		Trees:   make(map[string][]byte, len(res.Trees)),
		Blobs:   make(map[string][]byte, len(res.Blobs)),
		Pending: res.Pending,
	}
	for k, v := range res.Trees {
		out.Trees[k] = v
	}
	for k, v := range res.Blobs {
		out.Blobs[k] = v
	}
	if res.Deltas != nil {
		out.Deltas = make(map[string]cliproto.Delta, len(res.Deltas))
		for k, d := range res.Deltas {
			out.Deltas[k] = cliproto.Delta{Base: string(d.Base), Size: d.Size, Delta: d.Delta}
		}
	}
	return out
}

// --- POST /api/v1/commit: server-side changeset assembly (docs/client/cli.md §4.2) ---

// gateTimelineWrite is the gate the two timeline-writing endpoints share,
// commit and sync. "" resolves to the repo's default branch, as on the git
// wire, so protected-branch policy sees the real name and the write lands
// under the one name; the caller is asked for push, then the branch rule
// is asked for a plain push onto the timeline the write lands on. The
// client has been answered by the time it returns false.
func (s *Server) gateTimelineWrite(w http.ResponseWriter, r *http.Request, repo, sub, branch string) (string, bool) {
	if branch == "" {
		branch, _ = s.Svc.DefaultBranch(r.Context(), repo)
	}
	if !s.requirePush(w, r, repo, sub, branch) {
		return branch, false
	}
	if anchor, ok := subAnchor(sub); ok {
		if reason, _, rerr := s.ruleRefusal(r, repo, anchor, branch, meta.Write{}); rerr != nil {
			writeServiceErr(w, rerr)
			return branch, false
		} else if reason != "" {
			s.refuseRule(w, repo, "refs/heads/"+branch, anchor, branch, reason)
			return branch, false
		}
	}
	return branch, true
}

func (s *Server) handleCommit(w http.ResponseWriter, r *http.Request) {
	var req service.CommitRequest
	if !decodeBody(w, r, &req) {
		return
	}
	// A commit only ever advances its timeline, so the rule's push row is
	// the whole question (docs/design/branch-protection.md §5).
	branch, ok := s.gateTimelineWrite(w, r, req.Repo, req.Sub, req.Branch)
	if !ok {
		return
	}
	req.Branch = branch
	res, err := s.Svc.CreateCommit(r.Context(), req)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.tips.drop(req.Repo)
	writeJSON(w, http.StatusOK, res)
}

// --- POST /api/v1/sync: explicit subtree→root alignment (docs/design/data-model.md §12) ---

// handleSync replays a subtree timeline's local-only commits onto the root's
// current projection (docs/client/cli.md §3.9). The commit endpoint's gate:
// sync rewrites the subtree timeline's head, so the rule there is asked for
// the push alone — a content-preserving rebase is how a timeline recovers,
// and it must stay open under a rule (docs/design/branch-protection.md §4).
func (s *Server) handleSync(w http.ResponseWriter, r *http.Request) {
	var req service.SyncRequest
	if !decodeBody(w, r, &req) {
		return
	}
	branch, ok := s.gateTimelineWrite(w, r, req.Repo, req.Sub, req.Branch)
	if !ok {
		return
	}
	req.Branch = branch
	res, err := s.Svc.SyncSubtree(r.Context(), req)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.tips.drop(req.Repo)
	writeJSON(w, http.StatusOK, res)
}

// --- GET/POST /api/v1/refs: ref listing and CAS (docs/gateway/service-api.md §3.3) ---

func (s *Server) handleRefs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		repo, sub := r.URL.Query().Get("repo"), r.URL.Query().Get("sub")
		if repo == "" {
			writeErr(w, http.StatusBadRequest, "INVALID_ARG", "repo required")
			return
		}
		if !s.requireFetch(w, r, repo, sub) {
			return
		}
		refs, err := s.Svc.ListRefs(r.Context(), repo, sub)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		if refs == nil {
			refs = []service.Ref{} // JSON null would crash a typed client (the token-layer precedent)
		}
		refs = s.visibleRefs(r, repo, refs) // the advertisement's filter
		writeJSON(w, http.StatusOK, map[string]any{"repo": repo, "refs": refs})
	case http.MethodPost:
		var req service.RefUpdate
		if !decodeBody(w, r, &req) {
			return
		}
		branch := strings.TrimPrefix(req.Name, "refs/heads/")
		// A subtree's write is judged at the directory's anchor — the rule
		// composed for it, the root's reaching down
		// (docs/design/branch-protection.md §12).
		anchor := model.RootAnchor
		if req.Sub != "" {
			ap, perr := model.ParseAnchorPath(req.Sub)
			if perr != nil {
				writeErr(w, http.StatusBadRequest, "INVALID_ARG", perr.Error())
				return
			}
			anchor = ap
		}
		if !s.requirePush(w, r, req.Repo, req.Sub, branch) {
			return
		}
		// The same judgement the git wire makes of a push
		// (docs/design/branch-protection.md §5): creating a branch and
		// moving it forward are one question, a rewind and a deletion are
		// their own. On a ruled branch they are also the API's one
		// exception to an administrator's standing — the call has to say
		// force, under the default branch's own code: a guard against a
		// slip, not a rank (docs/design/branch-protection.md §4).
		var followed func()
		if branch != req.Name {
			rules, rerr := s.rulesOf(r, req.Repo)
			if rerr != nil {
				writeServiceErr(w, rerr)
				return
			}
			// The ancestry test is work a timeline under a rule alone needs;
			// the git wire asks it the same way — and refuses the write the
			// same way when the advertised tip cannot be read. A subtree's
			// write creates or deletes; there is no rewind to test.
			var rewind bool
			if _, ruled := rules.Effective(anchor, branch); ruled && anchor == model.RootAnchor {
				rewound, terr := s.Views.Rewinds(r.Context(), req.Repo, branch, req.New)
				if terr != nil {
					writeServiceErr(w, terr)
					return
				}
				rewind = rewound
			}
			reason, ruled := s.rulesRefusal(r, rules, req.Repo, anchor, branch,
				meta.Write{Rewind: rewind, Delete: req.New.IsZero()})
			if reason != "" {
				s.refuseRule(w, req.Repo, req.Name, anchor, branch, reason)
				return
			}
			if ruled {
				switch {
				case !req.Force && (rewind || req.New.IsZero()):
					writeServiceErr(w, &service.ErrForceRequired{Repo: req.Repo, Ref: req.Name, Rule: true})
					return
				case rewind:
					// The rewrite lands with the rule's leave or above it:
					// the woven view follows the new history, as on the git
					// face.
					repo := req.Repo
					followed = func() {
						if err := s.Views.ResetWoven(r.Context(), repo, branch); err != nil {
							log.Printf("refs %s: /%s rewound, woven reset failed: %v", repo, branch, err)
						}
					}
				}
			}
		}
		// The checked write: the API client's Old is the head it read.
		if err := s.Svc.UpdateRefChecked(r.Context(), req); err != nil {
			writeServiceErr(w, err)
			return
		}
		s.tips.drop(req.Repo)
		if followed != nil {
			followed()
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		methodNotAllowed(w, "GET or POST")
	}
}

// createdBy names the identity a new repository is recorded under

// --- POST /api/v1/resolve: rev:path → object pointer (CLI cat) ---

func (s *Server) handleResolve(w http.ResponseWriter, r *http.Request) {
	var req service.ResolveRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if !s.requireFetch(w, r, req.Repo, req.Sub) || !s.requireVisibleRev(w, r, req.Repo, req.Rev) {
		return
	}
	if looksLikeOID(req.Rev) && !s.requireVisibleCommit(w, r, req.Repo, model.OID(req.Rev)) {
		return
	}
	res, err := s.Svc.Resolve(r.Context(), req)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
