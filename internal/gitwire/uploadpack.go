package gitwire

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// fetchReq accumulates one upload-pack request (shared by the stateless
// HTTP loop and the stateful SSH loop).
type fetchReq struct {
	wants          []model.OID
	haves          []model.OID
	clientShallow  []model.OID // client's current shallow boundary (reported by deepen/unshallow requests)
	filter         *FilterSpec // active partial-clone filter (blob:none / tree:0, docs/gateway/git-compat.md §4)
	clientOfsDelta bool        // client accepted OFS_DELTA (v1 want-line capability)
	clientThin     bool        // client asked for a thin pack (v1 cap / v2 arg)
	depth          int         // deepen N; 0 = no deepen
	done           bool
}

// applyFetchLine folds one request pkt-line into st. Returns a wire error
// message ("" = ok) and whether the transport should surface it as an ERR
// pkt (true — the filter contract, docs/gateway/git-compat.md §4) or as a protocol error
// (HTTP 400 / session failure).
func applyFetchLine(st *fetchReq, line string) (string, bool) {
	switch {
	case strings.HasPrefix(line, "want "):
		fields := strings.Fields(strings.TrimPrefix(line, "want "))
		if len(fields) == 0 {
			return "malformed want", false
		}
		st.wants = append(st.wants, model.OID(strings.SplitN(fields[0], "\x00", 2)[0]))
		// Capabilities trail the first want (gitprotocol-pack); OFS_DELTA
		// packs may only go to clients that asked for it, thin packs only
		// to clients that promised to --fix-thin.
		if strings.Contains(line, " ofs-delta") {
			st.clientOfsDelta = true
		}
		if strings.Contains(line, " thin-pack") {
			st.clientThin = true
		}
	case strings.HasPrefix(line, "have "):
		st.haves = append(st.haves, model.OID(strings.TrimPrefix(line, "have ")))
	case strings.HasPrefix(line, "shallow "):
		st.clientShallow = append(st.clientShallow, model.OID(strings.TrimSpace(strings.TrimPrefix(line, "shallow "))))
	case strings.HasPrefix(line, "deepen "):
		if n, derr := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "deepen "))); derr == nil && n > 0 {
			st.depth = n // ultra-deep values like 2147483647 (--unshallow) naturally cover full history
		}
	case strings.HasPrefix(line, "filter "):
		spec := strings.TrimSpace(strings.TrimPrefix(line, "filter "))
		fs, ferr := ParseFilterSpec(spec)
		if ferr != nil || !fs.ServeSupported() {
			// Mirrors upload-pack.c: an unsupported filter is answered with
			// an ERR pkt the client surfaces as "remote error: ...".
			why := ferr
			if why == nil {
				why = fmt.Errorf("unsupported filter %q", spec)
			}
			return "filter: " + why.Error(), true
		}
		st.filter = fs
	case line == "done":
		st.done = true
	}
	return "", false
}

// serveUploadPack serves the fetch/clone data phase (docs/gateway/git-compat.md §3).
//
// v1 session (mirrors the upload-pack.c state machine):
//
//	client POST body (pkt-line stream):
//	  <want OID> [caps]           ← capabilities trail the first want
//	  ...
//	  [<have OID>...]             ← negotiation: commits the client has (MVP ignores, returns full closure)
//	  flush / done
//	server response:
//	  NAK pkt (no common commit negotiated)
//	  packfile raw bytes (side-band not advertised ⇒ client reads a bare pack)
func (s *Server) serveUploadPack(w http.ResponseWriter, r *http.Request, vr VirtualRepo) {
	w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
	w.Header().Set("Cache-Control", "no-cache")
	r = r.WithContext(WithTipsMemo(r.Context()))

	if _, err := s.Meta.GetRepo(r.Context(), vr.Repo); err != nil {
		http.Error(w, "repository not found: "+vr.Repo, http.StatusNotFound)
		return
	}

	// Identity resolved up front (the gate itself runs in finishFetch, after
	// the request body — same wire behavior: the 401 either way makes the
	// client retry with Basic credentials).
	id, ok := s.requireAuth(w, r)
	if !ok {
		return
	}

	br := bodyReader(r, 64*1024)
	out := newAbortBufWriter(w)

	st := &fetchReq{}
	// Stateless HTTP negotiation (mirrors remote-curl.c / upload-pack.c get_common_commits):
	// each POST = the client writes everything once, then reads (want [+haves] [+flush] [done]).
	// The server writes only **one** response line at POST end — writing mid-stream makes the done
	// round emit a double ACK, and the client's do{ACK}while(ACK) parses PACK bytes as an ACK line
	// (bad pack header). done round = terminal ACK/NAK + pack; negotiation round =
	// ACK/NAK + flush-pkt.
	// shallow (deepen) requests are the exception (mirrors git 2.50 http-backend observed reference traffic):
	// every response starts with a shallow section — shallow lines (new boundary) + unshallow lines
	// (client-reported boundaries now completed) + flush-pkt; a negotiation round sends **only** the shallow section
	// (no NAK), and the done round follows with ACK/NAK + pack pruned at the boundary.
	for !st.done {
		line, _, err := ReadPacketText(br)
		if err != nil {
			if len(st.wants) == 0 && len(st.haves) == 0 {
				http.Error(w, "read request: "+err.Error(), http.StatusBadRequest)
				return
			}
			if st.depth > 0 {
				s.writeShallowSection(out, vr.Repo, st.wants, st.clientShallow, st.depth)
				_ = out.Flush()
				return
			}
			// Negotiation round (request body ended, no done) — mirrors the basic
			// mode of upload-pack.c get_common_commits: with a common commit the ACK is terminal,
			// so the pack must go in the same response (the client reads the pack right after a bare ACK);
			// with no common commit, NAK + flush-pkt ends this round and the client continues with the next POST.
			if common := s.firstKnown(r.Context(), vr.Repo, st.haves); !common.IsZero() {
				_ = WritePacket(out, []byte("ACK "+string(common)+"\n"))
				break // terminal ACK, go straight to the pack phase
			}
			_ = WritePacket(out, []byte("NAK\n"))
			_ = WriteFlush(out)
			_ = out.Flush()
			return
		}
		if msg, errPkt := applyFetchLine(st, line); msg != "" {
			if errPkt {
				_ = WritePacket(out, []byte("ERR "+msg+"\n"))
				_ = out.Flush()
				return
			}
			http.Error(w, msg, http.StatusBadRequest)
			return
		}
	}

	if st.done {
		if st.depth > 0 {
			s.writeShallowSection(out, vr.Repo, st.wants, st.clientShallow, st.depth)
		}
		if common := s.firstKnown(r.Context(), vr.Repo, st.haves); !common.IsZero() {
			_ = WritePacket(out, []byte("ACK "+string(common)+"\n"))
		} else {
			_ = WritePacket(out, []byte("NAK\n"))
		}
	}

	if len(st.wants) == 0 {
		_ = out.Flush()
		return
	}
	s.finishFetch(r.Context(), out, vr, id, st)
}

// finishFetch serves the pack for an accumulated request: authorization
// gates, then the serve ladder (docs/operations/performance.md P2-2).
// Shared by the HTTP and SSH transports.
func (s *Server) finishFetch(ctx context.Context, out *bufWriter, vr VirtualRepo, id auth.Identity, st *fetchReq) {
	// Consolidate quiescence — the v1/SSH twin of fetchV2's hold.
	s.Objects.ServeHold(vr.Repo)
	defer s.Objects.ServeRelease(vr.Repo)
	// Authorization gates (docs/gateway/authorization.md): identity + repository/directory fetch
	// permission, then the want-coverage check against the identity's
	// VISIBLE tips — with auth on this replaces (and strengthens) the
	// reachability gate: an oid reachable only through someone else's
	// personal branch is not fetchable even by raw OID.
	if s.Auth != nil {
		if !s.Auth.CanFetch(id, vr.Repo, string(vr.Sub)) {
			_ = WritePacket(out, []byte("ERR upload-pack: permission denied\n"))
			_ = out.Flush()
			return
		}
		if bad := s.wantsBeyondTips(ctx, vr, st.wants, id); !bad.IsZero() {
			_ = WritePacket(out, []byte("ERR upload-pack: not our ref "+string(bad)+"\n"))
			_ = out.Flush()
			return
		}
	} else if bad := s.unadvertisedWant(ctx, vr, st.wants); !bad.IsZero() {
		// allow-reachable-sha1-in-want (advertised): wants that are not
		// themselves advertised refs must be reachable from the advertised
		// tips — partial-clone lazy fetches name missing blobs/trees by OID
		// and rely on exactly this ("not our ref" is what git expects).
		_ = WritePacket(out, []byte("ERR upload-pack: not our ref "+string(bad)+"\n"))
		_ = out.Flush()
		return
	}

	shape := st.serveShape()
	if s.gateFullClone(ctx, out, vr, &shape) {
		return // the budget refusal is already on the wire
	}
	s.serveFetchPack(ctx, out, vr, &shape)
	_ = out.Flush()
}

// serveShape is a v1 request's ladder input.
func (st *fetchReq) serveShape() fetchServe {
	return fetchServe{
		wants: st.wants, haves: st.haves, clientShallow: st.clientShallow,
		depth: st.depth, filter: st.filter,
		ofsDelta:  st.clientOfsDelta,
		thin:      st.clientThin,
		logPrefix: "upload-pack",
	}
}

// fetchServe is the request state the shared pack-serve ladder consumes —
// everything after the transport has finished its own framing (auth
// gates, ACK/shallow sections). The shape predicates carry the ladder's
// routing; they are the exact conditions the v0/v1 and v2 paths used to
// evaluate inline.
type fetchServe struct {
	wants, haves, clientShallow []model.OID
	depth                       int
	filter                      *FilterSpec
	ofsDelta                    bool // client accepted OFS_DELTA
	thin                        bool // client asked for a thin pack
	// emptyPackOnErr: the v2 packfile section is already open when the
	// closure fails — serve a valid empty pack so the client fails cleanly
	// at index-pack. v0/v1 end the response quietly instead (the client
	// reports the missing objects).
	emptyPackOnErr bool
	// logPrefix labels the serve logs ("upload-pack" / "v2 fetch").
	logPrefix string
}

// cloneShaped is the whole-history signature: no haves, depth, filter or
// shallow boundary — the client wants everything.
func (f *fetchServe) cloneShaped() bool {
	return len(f.haves) == 0 && f.depth == 0 && f.filter == nil && len(f.clientShallow) == 0
}

// cacheable is the clone-shaped response-cache gate: the shallow boundary
// does not disqualify (the pack shape is decided by depth/haves/filter
// alone).
func (f *fetchServe) cacheable() bool {
	return len(f.haves) == 0 && f.depth == 0 && f.filter == nil
}

// deepenShaped: shallow clone / deepen / unshallow carry depth/shallow
// state the streaming rung prunes typed.
func (f *fetchServe) deepenShaped() bool {
	return f.filter == nil && (f.depth > 0 || len(f.clientShallow) > 0)
}

// gateFullClone refuses an oversized clone-shaped fetch against the
// repo-size budget (docs/operations/performance.md §6). It runs in the
// caller because the v2 refusal must precede the packfile section header —
// an ERR pkt after it would be parsed as sideband framing. True = the
// refusal is on the wire.
func (s *Server) gateFullClone(ctx context.Context, budgetOut *bufWriter, vr VirtualRepo, f *fetchServe) bool {
	if !f.cloneShaped() {
		return false
	}
	if bytes, banned := s.fullCloneExceeded(ctx, vr, f.wants); banned {
		s.rejectFullClone(budgetOut, vr.Repo, bytes, s.fullCloneBudget())
		return true
	}
	return false
}

// serveFetchPack is the serve ladder shared by the v0/v1 finishFetch and
// the v2 fetch (docs/storage/storage.md §5, docs/operations/performance.md P2-2): verbatim
// fast path → streaming rungs → deepen rung → closure + thin plan →
// serveClosurePack. w receives the pack bytes (v0/v1: the response; v2:
// the sideband-framed packfile section). The caller owns the transport's
// end-of-response framing and flush.
func (s *Server) serveFetchPack(ctx context.Context, w io.Writer, vr VirtualRepo, f *fetchServe) {
	// Clone-shaped fast path (docs/storage/storage.md §5): one stored pack may hold
	// exactly the wanted object set and stream verbatim without building
	// the closure — multi-hundred-MB repos serve in a small memory window.
	if f.cloneShaped() {
		if served, ok := s.tryExactPackStream(ctx, w, vr, f.wants, true); ok {
			log.Printf("%s %s%s: %d wants → %s (closure skipped)", f.logPrefix, vr.Repo, vr.Sub, len(f.wants), served)
			return
		}
		// Multi-pack closure: streaming encode (docs/storage/storage.md §3) — nothing
		// beyond the current object resident, small repos fall back to the
		// closure ladder below.
		if s.tryStreamingServe(ctx, w, vr, f.wants, f.ofsDelta) {
			return
		}
	}

	// Deepen-shaped (docs/storage/storage.md §3): the ladder's closure would
	// materialize every object body, the streaming rung carries the same
	// depth/graft/have pruning typed (the shallow section is already on
	// the wire above).
	if f.deepenShaped() {
		if s.tryDeepenServe(ctx, w, vr, f.wants, f.depth, f.clientShallow, f.haves, f.ofsDelta) {
			return
		}
	}

	closureStart := time.Now()
	blobs, trees, commits, tags, exclude, err := s.closure(ctx, vr, f.wants, f.depth, f.clientShallow, f.haves, f.filter)
	closureDur := time.Since(closureStart)
	if err != nil {
		log.Printf("%s %s%s: closure: %v", f.logPrefix, vr.Repo, vr.Sub, err)
		if !f.emptyPackOnErr {
			// The stream is live; finish with an empty response. The client
			// will report missing objects.
			return
		}
		// The packfile section is open: finish with an empty pack (valid:
		// header + trailer) so the client fails cleanly at index-pack.
		blobs, trees, commits, tags, exclude = nil, nil, nil, nil, nil
	}
	// Thin pack (docs/operations/performance.md P2-6): with haves and a thin-pack
	// client, delta the served objects against same-path predecessors the
	// client holds.
	var plan *thinPackPlan
	if f.thin && len(f.haves) > 0 {
		plan = &thinPackPlan{
			bases:    s.thinBases(ctx, vr, commits, exclude),
			loadBase: func(oid model.OID) (model.ObjectType, []byte, error) { return s.Objects.Raw(ctx, vr.Repo, oid) },
		}
	}
	encodeStart := time.Now()
	served := s.serveClosurePack(ctx, w, vr, f.wants, blobs, trees, commits, tags, f.cacheable(), f.ofsDelta, plan)
	countServeRung(served)
	log.Printf("%s %s%s: %d wants → %d commits, %d trees, %d blobs (have-subtracted %d, filter %s, closure %s, serve %s/%s)",
		f.logPrefix, vr.Repo, vr.Sub, len(f.wants), len(commits), len(trees), len(blobs), len(exclude), filterSpecName(f.filter),
		closureDur.Round(time.Millisecond), served, time.Since(encodeStart).Round(time.Millisecond))
}

// serveDeltaMinBytes is the raw-payload threshold at which the online serve
// path switches from delta-free to delta encoding (docs/operations/performance.md P1-4/B5): below
// it the pack-objects window cost buys almost nothing, above it similar
// blobs/trees compress 2-5×.
const serveDeltaMinBytes = 64 << 10

// serveObjectPack writes the response pack: delta-free below the threshold,
// OFS_DELTA above it when the client accepted ofs-delta (v1 advertisement /
// v2 arg), REF_DELTA otherwise.
func serveObjectPack(w io.Writer, blobs, trees, commits, tags map[model.OID][]byte, ofsDelta bool) error {
	total := 0
	for _, m := range []map[model.OID][]byte{blobs, trees, commits, tags} {
		for _, b := range m {
			total += len(b)
		}
	}
	if total < serveDeltaMinBytes {
		return storage.EncodePack(w, blobs, trees, commits, tags)
	}
	if ofsDelta {
		return storage.EncodePackDelta(w, blobs, trees, commits, tags)
	}
	return storage.EncodePackDeltaRef(w, blobs, trees, commits, tags)
}

// defaultFullCloneMaxBytes is the repo-scale budget for full clones when
// the server doesn't override it (docs/operations/performance.md §6): a clone-shaped fetch of a
// repo at or above it is rejected with a pointer to partial/shallow
// clones. Lazy single-object fetches (partial clones), shallow/deepen and
// incremental fetches are never affected — only the "send me everything"
// shape.
const defaultFullCloneMaxBytes = 100 << 30

// fullCloneBudget resolves the effective budget (0 = default, negative = off).
func (s *Server) fullCloneBudget() int64 {
	if s.FullCloneMaxBytes != 0 {
		return s.FullCloneMaxBytes
	}
	return defaultFullCloneMaxBytes
}

// fullCloneExceeded reports the repo's byte total when a full clone should
// be refused. Root view only: subtree views are inherently scoped. Fails
// open (a stats error must not brick fetching); a want that is not an
// advertised tip is a lazy/incremental-shaped fetch and passes.
func (s *Server) fullCloneExceeded(ctx context.Context, vr VirtualRepo, wants []model.OID) (int64, bool) {
	if s.FullCloneMaxBytes < 0 {
		return 0, false
	}
	max := s.FullCloneMaxBytes
	if max == 0 {
		max = defaultFullCloneMaxBytes
	}
	if !vr.Sub.IsRoot() || len(wants) == 0 {
		return 0, false
	}
	// The full-clone signature: every want is an advertised tip (what a
	// fresh clone asks for). A lazy partial-clone fetch wants a blob/tree
	// OID that is not a tip and passes through.
	refs, err := s.ResolveRefs(ctx, vr)
	if err != nil {
		return 0, false
	}
	tips := map[model.OID]bool{}
	for _, r := range refs {
		if !r.OID.IsZero() {
			tips[r.OID] = true
		}
	}
	for _, w := range wants {
		if !tips[w] {
			return 0, false
		}
	}
	bytes, err := s.Objects.RepoBytes(ctx, vr.Repo)
	if err != nil || bytes < max {
		return 0, false
	}
	return bytes, true
}

// rejectFullClone writes the budget refusal (v0 fetch stream / v2 ERR pkt).
func (s *Server) rejectFullClone(out *bufWriter, repo string, bytes, max int64) {
	_ = WritePacket(out, []byte(fmt.Sprintf(
		"ERR full clone rejected: %s holds %.1f GiB ≥ the %.1f GiB budget — use a partial clone (--filter=blob:none) or a shallow clone (--depth 1)\n",
		repo, float64(bytes)/(1<<30), float64(max)/(1<<30))))
	_ = out.Flush()
}

func filterSpecName(f *FilterSpec) string {
	if f == nil {
		return "off"
	}
	return f.Spec()
}

// enumerateOpts carries the non-clone-shaped fetch state into the typed
// enumeration. Zero value = clone-shaped (the original semantics). The
// pruning mirrors closure() exactly — the two must stay set-equivalent
// (pinned by TestEnumerateClosureEquivalence): depth bounds the commit walk
// (boundary commits are included with their trees, parents pruned; the
// client grafts via .git/shallow), and haves bound the exclusion set with
// the walk traversing THROUGH client-shallow grafts (what sits below an
// excluded commit may still be wanted by deepen/unshallow).
type enumerateOpts struct {
	depth         int         // >0: deepen/shallow fetch — parent chains prune at the shallow boundary
	clientShallow []model.OID // the client's graft points (deepen/unshallow reports)
	haves         []model.OID // client-held tips; their closure (bounded by clientShallow) is excluded
}

// enumerateClosure walks the want closure collecting OIDs and their types
// only (docs/storage/storage.md §5, the streaming-serve enumeration) — type-directed, so
// object bodies never enter memory: commits and trees resolve through the
// metadata indexes, tree entries classify their children by mode (dir →
// subtree, gitlink → a commit in another repo this store does not hold,
// everything else → blob leaf), and only wants/tags the index cannot type
// pay one Raw (tags are small; a blob/tree want is not clone-shaped but
// stays correct). With zero opts the set equals what closure() yields for
// the same clone-shaped request; with depth/shallow/haves it equals the
// ladder's deepen/have-subtracted set — at a fraction of the memory (no
// object bytes). The types feed both the exact-pack probe and the streaming
// encoder (pack entries need the type bits; re-reading each object through
// Raw re-derives them as the authoritative check).
func (s *Server) enumerateClosure(ctx context.Context, vr VirtualRepo, wants []model.OID, opts enumerateOpts) (map[model.OID]model.ObjectType, error) {
	s.Objects.Prefetch(ctx, vr.Repo, append(append(append([]model.OID{}, wants...), opts.haves...), opts.clientShallow...))
	exclude := map[model.OID]bool{}
	if len(opts.haves) > 0 {
		exclude = s.haveClosure(ctx, vr.Repo, opts.haves, opts.clientShallow)
		for _, w := range wants {
			delete(exclude, w) // a degenerate client that wants what it has must still receive it
		}
	}
	var boundary map[model.OID]bool
	switch {
	case opts.depth > 0:
		_, boundary = s.shallowCut(vr.Repo, wants, opts.depth)
	case len(opts.clientShallow) > 0:
		boundary = map[model.OID]bool{}
		for _, oid := range opts.clientShallow {
			boundary[oid] = true
		}
	}
	types := make(map[model.OID]model.ObjectType, 1024)
	type item struct {
		oid model.OID
		t   model.ObjectType
	}
	queue := make([]item, 0, len(wants))
	for _, w := range wants {
		if t, ok := s.Objects.IndexTypeOf(vr.Repo, w); ok {
			queue = append(queue, item{w, t})
			continue
		}
		t, raw, err := s.Objects.Raw(ctx, vr.Repo, w)
		if err != nil {
			return nil, err
		}
		queue = append(queue, item{w, t})
		if t == model.TagType { // peel annotated tags: git's closure does
			tg, terr := model.DecodeTag(raw)
			if terr != nil {
				return nil, terr
			}
			queue = append(queue, item{tg.Object, tg.Type})
		}
	}
	seen := map[model.OID]bool{}
	// BANYAN_CLOSURE_DEBUG prints walk progress every quarter million
	// objects — a stall's walk rate is diagnosis (发现⑤: six minutes past
	// the hang budget with no attribution). Zero cost when off.
	closureDebug := os.Getenv("BANYAN_CLOSURE_DEBUG") != ""
	closureStart := time.Now()
	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		if seen[it.oid] {
			continue
		}
		seen[it.oid] = true
		if closureDebug && len(seen)%250000 == 0 {
			log.Printf("closure %s%s: %d walked, queue %d, %s",
				vr.Repo, vr.Sub, len(seen), len(queue), time.Since(closureStart).Round(time.Millisecond))
		}
		if exclude[it.oid] {
			// The client provably has it (reachable from haves, bounded by
			// its grafts) — same traverse-through rule as closure(): a
			// shallow client's history is grafted at the boundary, and what
			// sits BELOW an excluded commit may still be wanted.
			if len(opts.clientShallow) > 0 && !boundary[it.oid] {
				if ci, err := s.Objects.CommitInfo(vr.Repo, it.oid); err == nil {
					for _, p := range ci.Parents {
						queue = append(queue, item{p, model.CommitType})
					}
				}
			}
			continue
		}
		types[it.oid] = it.t
		switch it.t {
		case model.BlobType: // leaf: bytes stay wherever they are stored
		case model.CommitType:
			ci, err := s.Objects.CommitInfo(vr.Repo, it.oid)
			if err != nil {
				return nil, err
			}
			queue = append(queue, item{ci.Tree, model.TreeType})
			if !boundary[it.oid] { // boundary commits: parents stay out, client grafts
				for _, p := range ci.Parents {
					queue = append(queue, item{p, model.CommitType})
				}
			}
		case model.TreeType:
			entries, err := s.Objects.TreeEntries(vr.Repo, it.oid)
			if err != nil {
				return nil, err
			}
			children := make([]model.OID, 0, len(entries))
			for _, e := range entries {
				if e.Mode == "160000" {
					continue // gitlink: never part of this repo's packs
				}
				if exclude[e.Target] {
					continue // the walk never visits excluded objects (closure() parity)
				}
				if e.IsDir {
					children = append(children, e.Target)
					queue = append(queue, item{e.Target, model.TreeType})
				} else {
					types[e.Target] = model.BlobType // blob leaf, no bytes fetched
				}
			}
			s.Objects.Prefetch(ctx, vr.Repo, children)
		case model.TagType: // tag → tag chains: rare, small, not indexed
			_, raw, err := s.Objects.Raw(ctx, vr.Repo, it.oid)
			if err != nil {
				return nil, err
			}
			tg, terr := model.DecodeTag(raw)
			if terr != nil {
				return nil, terr
			}
			queue = append(queue, item{tg.Object, tg.Type})
		default:
			return nil, fmt.Errorf("closure walk: unsupported object type %q for %s", it.t, it.oid)
		}
	}
	return types, nil
}

// streamPackVerbatim copies one stored pack to the response. A break
// mid-copy is terminal (bytes already on the wire, same as any dropped
// response); an open failure answers false so callers can fall back before
// their first byte.
func (s *Server) streamPackVerbatim(ctx context.Context, out io.Writer, vr VirtualRepo, packOID model.OID, rung string) (string, bool) {
	rc, _, oerr := s.Objects.OpenPackStream(ctx, vr.Repo, packOID)
	if oerr != nil {
		return "", false // before the first byte: the closure path still can
	}
	defer rc.Close()
	bufp := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufp)
	if _, cerr := io.CopyBuffer(out, rc, *bufp); cerr != nil {
		log.Printf("upload-pack %s%s: %s %s broke mid-copy: %v", vr.Repo, vr.Sub, rung, packOID, cerr)
		fetchExactPackStream.Add(1)
		// Bytes are on the wire; ending here would dress the break as a
		// complete response. HTTP kills the connection (abortStream); SSH
		// ends the stream short as before.
		abortStream(out)
		return rung + " " + string(packOID) + " (broken)", true
	}
	fetchExactPackStream.Add(1)
	return rung + " " + string(packOID), true
}

// tryExactPackStream is the clone-shaped fast path (docs/storage/storage.md §5): enumerate
// the wanted set (OIDs + types), probe for a stored pack with exactly that
// object set, and stream the pack verbatim — node disk → network →
// response in one small window, the closure's object bytes never resident
// in gateway memory. Any miss before the first byte falls back (streaming
// encode for multi-pack closures, then the full closure path); a break
// MID-copy is terminal (bytes are already on the wire, same as any dropped
// response).
//
// shaped (every want is an advertised tip, verified by the clone-shaped
// gate) unlocks the zero-enumeration rung first: a single-pack repository
// contains the wants' closure by construction, so the whole pack streams
// verbatim without the walk (发现⑤: at git.git scale the walk is a million
// index misses over the streamed pack).
func (s *Server) tryExactPackStream(ctx context.Context, out io.Writer, vr VirtualRepo, wants []model.OID, shaped bool) (string, bool) {
	if shaped {
		// A push right before this clone leaves the repo multi-pack with
		// the background merge deferred by our own hold: fold it inline
		// first when we are the only serve (seconds vs the un-indexed walk).
		s.Objects.ConsolidateIfIdle(ctx, vr.Repo)
		if packOID, ok := s.Objects.SinglePackCover(ctx, vr.Repo, wants); ok {
			if rung, ok := s.streamPackVerbatim(ctx, out, vr, packOID, "single-pack-stream"); ok {
				return rung, true
			}
			return "", false // open failed before any byte: fall through to the ladder
		}
	}
	oids, err := s.enumerateClosure(ctx, vr, wants, enumerateOpts{})
	if err != nil {
		return "", false
	}
	packOID, hit := s.Objects.ExactPackHit(vr.Repo, oids)
	rung := "exact-pack-stream"
	if !hit {
		// The consolidated repository (post-materialization 合笼) keeps one
		// pack holding the pushed objects plus the woven/projection
		// synthetics — a clone wants a SUBSET of it. A superset pack
		// streams verbatim too: git tolerates extra objects, and the few
		// extra bytes beat the closure walk + online re-encode whole.
		packOID, hit = s.Objects.PackSupersetHit(vr.Repo, oids)
		rung = "pack-superset-stream"
	}
	if !hit {
		return "", false
	}
	return s.streamPackVerbatim(ctx, out, vr, packOID, rung)
}

// streamServeMinPackBytes is the small-repo cutoff for the streaming
// encode: below it the closure path's maps are bounded and its response
// cache keeps repeat clones cheap, so the old ladder stays. Above it the
// O(closure) maps are exactly the hazard the streaming rung exists to
// avoid. Aligns with storage's packMemoMaxBytes (the same "small enough to
// hold" judgment the memoize ladder makes).
const streamServeMinPackBytes = 32 << 20

// defaultFetchMemBudget bounds what ONE download (clone/fetch) request's
// serving path may pin on this node (docs/operations/performance.md §8.2):
// per request, not per process — a gateway serves many in parallel, and
// each stays inside its own window. The ladder enforces it by routing:
// the materializing closure ladder only serves repos whose pack bytes fit
// a quarter of the budget, response-cache entries are capped at half, and
// the ObjectService twin (FetchMemBudget) tightens the whole-pack memoize
// cap to the same quarter. Configurable via fetch_mem_budget; 100 MiB
// (half the default) is the validated extreme.
const defaultFetchMemBudget = 200 << 20

// fetchMemBudget resolves the effective budget (0 = default; negative = off).
func (s *Server) fetchMemBudget() int64 {
	if s.FetchMemBudget != 0 {
		return s.FetchMemBudget
	}
	return defaultFetchMemBudget
}

// streamServeMin is the pack-byte cutoff for the streaming rung under the
// current budget: min(32 MiB, budget/4), so a budget squeezed to 100 MiB
// pushes every repo ≥ 25 MiB of packs onto the streaming rungs — the
// closure ladder's maps plus its encoded buffer then always fit the
// budget with room to spare. Negative budgets keep the fixed cutoff.
func (s *Server) streamServeMin() int64 {
	if b := s.fetchMemBudget(); b > 0 {
		return min(streamServeMinPackBytes, b/4)
	}
	return streamServeMinPackBytes
}

// respEntryMax is the per-entry byte cap of the clone-shaped response
// cache under the current budget: min(128 MiB, budget/2). The cap governs
// what a single request may DOUBLE (its closure maps are resident, the
// cached entry is the same bytes re-encoded) — over it the response is
// written but not cached.
func (s *Server) respEntryMax() int64 {
	if b := s.fetchMemBudget(); b > 0 {
		return min(storage.ResponsePackCacheMax, b/2)
	}
	return storage.ResponsePackCacheMax
}

// copyBufPool recycles the 256 KiB verbatim-copy windows across requests —
// a gateway serving many clones otherwise allocates one per serve, and the
// window is exactly the reuse the streaming paths want (get, copy, put).
var copyBufPool = sync.Pool{New: func() any {
	b := make([]byte, 256<<10)
	return &b
}}

// tryStreamingServe is the multi-pack clone-shaped rung (docs/storage/storage.md §3, the
// "way in is the way out" fix for streamed imports): the exact-pack fast
// path missed because the closure spans packs, and no stored pack equals
// the set. Three stages, none of which holds the closure:
//
//  1. clone-shaped response cache (docs/operations/performance.md P2-2) — checked BEFORE any
//     enumeration; the old path paid the full closure computation even on
//     a cache hit, this one answers a repeat clone of the same wants with
//     zero walking.
//  2. type-directed enumeration (enumerateClosure) — OIDs + types through
//     the metadata indexes, object bytes never touched.
//  3. streaming encode: objects grouped by pack (Placements; groups and
//     members sorted for determinism, unplaced/synthetic first) so the
//     read ladder touches each pack once — LRU contiguity on the cluster
//     wire, page-cache contiguity locally — then one delta-free pack
//     written entry by entry (StreamEncodePack: hash + zlib on the fly).
//
// Small repositories (pack-group bytes below streamServeMin, the fetch
// memory budget's quarter) return false and keep the closure+encode+cache
// ladder. A miss before the first byte falls back to the closure path; a
// break mid-encode is terminal like any dropped response.
func (s *Server) tryStreamingServe(ctx context.Context, out io.Writer, vr VirtualRepo, wants []model.OID, ofsDelta bool) bool {
	if raw, ok := s.Objects.CachedResponsePack(vr.Repo, vr.Sub, wants, ofsDelta); ok {
		if _, werr := out.Write(raw); werr == nil {
			countServeRung("closure-cache")
			log.Printf("upload-pack %s%s: %d wants → closure-cache (closure skipped)", vr.Repo, vr.Sub, len(wants))
			return true
		}
	}
	typed, err := s.enumerateClosure(ctx, vr, wants, enumerateOpts{})
	if err != nil || len(typed) == 0 {
		return false // the closure path reports enumeration errors with referrer context
	}
	return s.streamTypedPack(ctx, out, vr, typed, "clone", len(wants), ofsDelta)
}

// tryDeepenServe is the deepen-shaped streaming rung (docs/storage/storage.md §3): shallow
// clones, deepen and unshallow carry depth/shallow state instead of plain
// clone shape, and the ladder's closure materializes every object body —
// the last O(closure bytes) serving hazard. The typed enumeration carries
// the same depth boundaries, grafts and have exclusions as closure()
// (set-equivalence pinned by unit test), so unshallowing a multi-pack
// repository streams entry by entry under the same small window as a
// clone. The shallow section itself is protocol-level and already on the
// wire (v1 writeShallowSection / v2 shallow-info); this rung only produces
// the pack. Thin packs and filtered fetches stay on the ladder (bases
// outside the pack / bounded sets by construction).
func (s *Server) tryDeepenServe(ctx context.Context, out io.Writer, vr VirtualRepo, wants []model.OID, depth int, clientShallow, haves []model.OID, ofsDelta bool) bool {
	typed, err := s.enumerateClosure(ctx, vr, wants, enumerateOpts{depth: depth, clientShallow: clientShallow, haves: haves})
	if err != nil || len(typed) == 0 {
		return false // the ladder reports enumeration errors with referrer context
	}
	return s.streamTypedPack(ctx, out, vr, typed, "deepen", len(wants), ofsDelta)
}

// streamTypedPack stages 2-3 of the streaming rung shared by the clone and
// deepen shapes: objects grouped by pack (Placements; groups and members
// sorted for determinism, unplaced/synthetic first) so the read ladder
// touches each pack once — LRU contiguity on the cluster wire, page-cache
// contiguity locally — then one delta-free pack written entry by entry
// (StreamEncodePack: hash + zlib on the fly; the type bits come from the
// enumeration, Raw re-derives them as the authoritative check).
//
// Small repositories (pack-group bytes below streamServeMin, the fetch
// memory budget's quarter) return false and keep the closure+encode+cache
// ladder. A miss before the first byte falls back to the closure path; a
// break mid-encode is terminal like any dropped response.
//
// A block group among the closure's packs is tried first
// (docs/storage/distribution.md §4.2 step 3): the response then leads with
// the pack the group was cut from, compressed data untouched. It keeps the
// deltas the pack came in with, so a client that did not take OFS_DELTA
// gets the encode.
func (s *Server) streamTypedPack(ctx context.Context, out io.Writer, vr VirtualRepo, typed map[model.OID]model.ObjectType, shape string, nwants int, ofsDelta bool) bool {
	oids := make([]model.OID, 0, len(typed))
	for oid := range typed {
		oids = append(oids, oid)
	}
	sort.Slice(oids, func(i, j int) bool { return oids[i] < oids[j] })
	packs := s.Objects.Placements(ctx, vr.Repo, oids)
	byPack := make(map[model.OID][]model.OID)
	total, known := int64(0), true
	for _, oid := range oids {
		p := packs[oid]
		if p != "" { // the zero OID is the synthetic/unplaced group, not a pack
			if _, seen := byPack[p]; !seen {
				if size := s.Objects.CachedPackSize(ctx, vr.Repo, p); size >= 0 {
					total += size
				} else {
					known = false // old node: assume big, memory discipline wins
				}
			}
		}
		byPack[p] = append(byPack[p], oid)
	}
	if known && total < s.streamServeMin() {
		return false // small repo: the closure ladder keeps its response cache
	}
	if ofsDelta {
		want := len(typed)
		if spliced, serr := s.Objects.SpliceClosure(ctx, out, vr.Repo, typed, packs); spliced {
			fetchGroupSplice.Add(1)
			if serr != nil {
				log.Printf("upload-pack %s%s: group splice broke: %v (terminal, bytes on the wire)", vr.Repo, vr.Sub, serr)
				abortStream(out)
				return true
			}
			log.Printf("upload-pack %s%s: %d wants → %d objects, block groups spliced, %d from other packs (%s, closure skipped)",
				vr.Repo, vr.Sub, nwants, want, len(typed), shape)
			return true
		}
	}
	groups := make([]model.OID, 0, len(byPack))
	for p := range byPack {
		groups = append(groups, p)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i] < groups[j] })
	order := make([]model.OID, 0, len(typed))
	for _, p := range groups {
		order = append(order, byPack[p]...)
	}
	// The grouping scaffolding is dead weight from here on — the encode
	// below runs for the better part of a minute at flagship scale, and
	// dropping the references lets the collector reclaim the O(closure)
	// maps while objects stream (the per-request budget is the whole point).
	oids, packs, byPack = nil, nil, nil

	// Peek the first object before committing the pack header: a missing
	// object here falls back to the closure path, whose error reporting is
	// strictly better. After the header we are on the wire.
	firstType, firstBody, perr := s.Objects.Raw(ctx, vr.Repo, order[0])
	if perr != nil {
		return false
	}
	i := 0
	start := time.Now()
	encErr := storage.StreamEncodePack(out, s.Objects.Algo, len(order), func(int) (model.ObjectType, []byte, error) {
		if i == 0 {
			t, b := firstType, firstBody
			i++
			return t, b, nil
		}
		t, data, rerr := s.Objects.Raw(ctx, vr.Repo, order[i])
		i++
		return t, data, rerr
	})
	fetchStreamed.Add(1)
	if encErr != nil {
		log.Printf("upload-pack %s%s: stream encode broke after %d/%d objects: %v (terminal, bytes on the wire)",
			vr.Repo, vr.Sub, i, len(order), encErr)
		return true
	}
	npacks := 0
	for _, p := range groups {
		if p != "" {
			npacks++
		}
	}
	log.Printf("upload-pack %s%s: %d wants → %d objects streamed from %d packs, %.1f MiB packs (%s, closure skipped, %s)",
		vr.Repo, vr.Sub, nwants, len(order), npacks, float64(total)/(1<<20), shape, time.Since(start).Round(time.Millisecond))
	return true
}

// serveClosurePack writes the response pack for a computed closure:
//
//	thin (client-held bases, only when requested) → whole-pack verbatim →
//	clone-shaped response cache (docs/operations/performance.md P2-2) → online encoding.
//
// Thin outranks the verbatim serve deliberately: a stored pack is
// self-contained (receive advertises no-thin), so its objects are whole —
// an incremental fetch's changed file carries its full bytes even though
// the client holds the previous version at the same path. The client asked
// for minimal bytes and promised to --fix-thin; give it the delta.
func (s *Server) serveClosurePack(ctx context.Context, out io.Writer, vr VirtualRepo, wants []model.OID,
	blobs, trees, commits, tags map[model.OID][]byte, cacheable, ofsDelta bool, thin *thinPackPlan) string {

	if thin != nil && len(thin.bases) > 0 {
		if err := storage.EncodePackThin(out, s.Objects.Algo, blobs, trees, commits, tags, thin.bases, thin.loadBase); err != nil {
			log.Printf("upload-pack %s%s: thin encode: %v", vr.Repo, vr.Sub, err)
			abortStream(out) // partial encode bytes may be on the wire — never dress them as a complete response
			return "thin-error"
		}
		return "thin"
	}
	wanted := make(map[model.OID]model.ObjectType, len(commits)+len(trees)+len(blobs)+len(tags))
	for oid := range commits {
		wanted[oid] = model.CommitType
	}
	for oid := range trees {
		wanted[oid] = model.TreeType
	}
	for oid := range blobs {
		wanted[oid] = model.BlobType
	}
	for oid := range tags {
		wanted[oid] = model.TagType
	}
	if packOID, ok := s.Objects.ExactPackHit(vr.Repo, wanted); ok {
		if rc, _, oerr := s.Objects.OpenPackStream(ctx, vr.Repo, packOID); oerr == nil {
			bufp := copyBufPool.Get().(*[]byte)
			n, cerr := io.CopyBuffer(out, rc, *bufp)
			copyBufPool.Put(bufp)
			rc.Close()
			if cerr == nil {
				return "exact-pack-stream " + string(packOID)
			}
			if n > 0 {
				// Bytes are already on the wire: terminal, like any dropped
				// response — falling through would append a second pack. HTTP
				// kills the connection (a clean ending would dress the break
				// as a complete response); SSH ends short as before.
				log.Printf("upload-pack %s%s: exact-pack %s broke mid-copy: %v", vr.Repo, vr.Sub, packOID, cerr)
				abortStream(out)
				return "exact-pack-stream " + string(packOID) + " (broken)"
			}
			// Nothing written yet: the ladder below still can serve.
		}
	}
	// An empty closure is the v2 error shape (a failed closure ends the open
	// packfile section with a bare header + trailer): served, never cached —
	// a transient read failure must not pin an empty clone under its wants.
	if cacheable && len(commits)+len(trees)+len(blobs)+len(tags) > 0 {
		if raw, ok := s.Objects.CachedResponsePack(vr.Repo, vr.Sub, wants, ofsDelta); ok {
			if _, werr := out.Write(raw); werr == nil {
				return "closure-cache"
			}
		}
		// The closure maps are already resident; the extra cost of caching
		// is the ENCODED buffer — the same currency the LRU bounds. The old
		// gate compared RAW (decompressed) closure bytes against the cache
		// budget, which refused caching for any repo whose object bodies
		// exceeded 128MiB raw even when the encoded pack fits easily — the
		// real-sample finding: a 10MiB-pack repo whose every clone
		// recomputed the closure and re-encoded because the cache never
		// stored (docs/operations/performance.md §3b).
		var buf bytes.Buffer
		if err := serveObjectPack(&buf, blobs, trees, commits, tags, ofsDelta); err != nil {
			log.Printf("upload-pack %s%s: encode: %v", vr.Repo, vr.Sub, err)
			// A failed or partial encode must neither reach the wire as a
			// clean-ended response nor enter the response cache.
			abortStream(out)
			return "encode-error"
		}
		if int64(len(buf.Bytes())) > s.respEntryMax() {
			_, _ = out.Write(buf.Bytes())
			return "encode" // the encoded response itself over budget: not cached
		}
		s.Objects.StoreResponsePack(vr.Repo, vr.Sub, wants, ofsDelta, buf.Bytes())
		_, _ = out.Write(buf.Bytes())
		return "encode+cache"
	}
	if err := serveObjectPack(out, blobs, trees, commits, tags, ofsDelta); err != nil {
		log.Printf("upload-pack %s%s: encode: %v", vr.Repo, vr.Sub, err)
		abortStream(out) // partial pack bytes may be on the wire — never dress them as a complete response
		return "encode-error"
	}
	return "encode"
}

// writeShallowSection writes the shallow section at the start of the response (deepen requests only):
// the shallowSectionLines content as no-LF pkt lines (v1 reference-traffic
// bytes) + flush-pkt terminator (empty boundary = bare flush, per reference traffic d99).
func (s *Server) writeShallowSection(out io.Writer, repo string, wants, clientShallow []model.OID, depth int) {
	for _, line := range s.shallowSectionLines(repo, wants, clientShallow, depth) {
		_ = WritePacket(out, []byte(line))
	}
	_ = WriteFlush(out)
}

func sortedOIDs(set map[model.OID]bool) []model.OID {
	out := make([]model.OID, 0, len(set))
	for oid := range set {
		out = append(out, oid)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// shallowCut BFS from wants along all parent edges, including depth levels 0..depth-1
// (2147483647 for --unshallow, or depths beyond history, naturally converge to full).
// Returns (included set, boundary set); boundary = commits included that have an unincluded parent —
// those commits' parent chains stay out of the pack, and the client grafts via .git/shallow.
func (s *Server) shallowCut(repo string, wants []model.OID, depth int) (included, boundary map[model.OID]bool) {
	included = map[model.OID]bool{}
	boundary = map[model.OID]bool{}
	parents := map[model.OID][]model.OID{}
	type node struct {
		oid model.OID
		d   int
	}
	queue := make([]node, 0, len(wants))
	for _, w := range wants {
		queue = append(queue, node{s.peelToCommit(repo, w), 0})
	}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		if n.d >= depth || included[n.oid] {
			continue
		}
		included[n.oid] = true
		ci, err := s.Objects.CommitInfo(repo, n.oid)
		if err != nil {
			continue // non-commit object (defensive): does not affect the remaining levels
		}
		parents[n.oid] = ci.Parents
		for _, p := range ci.Parents {
			queue = append(queue, node{p, n.d + 1})
		}
	}
	for oid := range included {
		for _, p := range parents[oid] {
			if !included[p] {
				boundary[oid] = true
				break
			}
		}
	}
	return included, boundary
}

// closure collects the object closure from wants: commits expand along all parents, trees
// expand along all entries, blobs are just collected (docs/design/data-model.md §5 — root repo and subtree repo share one
// traversal path: a projection commit's tree is the subtree, parents already rewritten at projection time).
// Pruning: depth > 0 prunes parent chains at the shallowing boundary; with no deepen but a client-reported
// shallow boundary (plain fetch from a shallow clone) the client boundary is the prune point — matching the
// reference server's have-subtracted pack shape (objects below the graft layer stay out of the pack).
//
// Partial-clone filtering (docs/gateway/git-compat.md §4): blob:none drops blobs, tree:0 drops
// trees and blobs; dropped trees are not expanded (their contents cannot
// survive anyway). Explicit wants are exempt — lazy-fetch requests name the
// missing object directly and must receive it.
//
// Have subtraction (git upload-pack.c mark-uninteresting semantics, docs/storage/indexing-packing.md §3):
// the client's haves bound the set of objects it provably already has (a git
// repo holding commit X holds X's full closure); every object reachable from
// the known haves' commits is therefore excluded from the pack, and the main
// walk never visits an excluded object. Excluded objects are not expanded —
// their children are reachable only through excluded paths unless some other
// included path reaches them, in which case that path enqueues them. The
// wants themselves are never excluded (a degenerate client that wants
// something it also has must still receive it). Server cost: one extra
// traversal of the have side per fetch — the same trade git makes without
// reachability bitmaps (docs/storage/indexing-packing.md §3.3).
func (s *Server) closure(ctx context.Context, vr VirtualRepo, wants []model.OID, depth int, clientShallow, haves []model.OID, filter *FilterSpec) (
	blobs map[model.OID][]byte, trees map[model.OID][]byte, commits map[model.OID][]byte, tags map[model.OID][]byte, exclude map[model.OID]bool, err error) {
	blobs = map[model.OID][]byte{}
	trees = map[model.OID][]byte{}
	commits = map[model.OID][]byte{}
	tags = map[model.OID][]byte{}
	exclude = s.haveClosure(ctx, vr.Repo, haves, clientShallow)
	wantSet := map[model.OID]bool{}
	for _, w := range wants {
		delete(exclude, w)
		wantSet[w] = true
	}
	// Batch-locate the walk's known inputs up front (docs/operations/performance.md P0-1): wants +
	// haves in one Meta round trip instead of one per object.
	s.Objects.Prefetch(ctx, vr.Repo, append(append([]model.OID{}, wants...), haves...))
	visited := map[model.OID]bool{}
	referrer := map[model.OID]model.OID{} // debugging: oid ← who enqueued it
	var boundary map[model.OID]bool
	if depth > 0 {
		_, boundary = s.shallowCut(vr.Repo, wants, depth)
	} else if len(clientShallow) > 0 {
		boundary = map[model.OID]bool{}
		for _, oid := range clientShallow {
			boundary[oid] = true
		}
	}

	queue := append([]model.OID(nil), wants...)
	for len(queue) > 0 {
		oid := queue[0]
		queue = queue[1:]
		if visited[oid] {
			continue
		}
		visited[oid] = true

		if exclude[oid] {
			// The client provably has this object (reachable from its haves,
			// bounded by its reported shallow boundaries). A non-shallow
			// client also has its whole ancestry, so the walk prunes here;
			// a shallow client's history is grafted at the boundary — what
			// sits BELOW an excluded commit may still be wanted (deepen /
			// unshallow), so the walk traverses THROUGH it, emitting nothing
			// and respecting the depth boundary cut.
			if len(clientShallow) > 0 && !boundary[oid] {
				if ci, err := s.Objects.CommitInfo(vr.Repo, oid); err == nil {
					queue = append(queue, ci.Parents...)
				}
			}
			continue
		}

		t, raw, err := s.Objects.Raw(ctx, vr.Repo, oid)
		if err != nil {
			// Debugging: dump the referrer context (type + first 256 bytes of raw content).
			refType, refRaw, rerr := s.Objects.Raw(ctx, vr.Repo, referrer[oid])
			refDump := fmt.Sprintf("type=%s rerr=%v raw=%.256x", refType, rerr, refRaw)
			return nil, nil, nil, nil, nil, fmt.Errorf("closure: %w (object %s, referred by %s [%s])", err, oid, referrer[oid], refDump)
		}
		enq := func(child model.OID) {
			if _, seen := referrer[child]; !seen {
				referrer[child] = oid
			}
			queue = append(queue, child)
		}
		switch t {
		case model.CommitType:
			commits[oid] = raw
			// Go through the commit-graph index: commits are no longer decoded one by one (docs/design/derived-data.md).
			ci, err := s.Objects.CommitInfo(vr.Repo, oid)
			if err != nil {
				return nil, nil, nil, nil, nil, err
			}
			enq(ci.Tree)
			if !boundary[oid] {
				for _, p := range ci.Parents {
					enq(p)
				}
			}
		case model.TreeType:
			if filterDrop(filter, wantSet, oid, model.TreeType) {
				continue // tree:0 — trees are dropped unexpanded
			}
			trees[oid] = raw
			// Go through the tree-entry index: path/child expansion no longer re-parses tree bytes.
			entries, err := s.Objects.TreeEntries(vr.Repo, oid)
			if err != nil {
				return nil, nil, nil, nil, nil, fmt.Errorf("closure: tree %s: %w", oid, err)
			}
			// Tree expansion is the natural batching point (docs/operations/performance.md P0-1):
			// all children locate in one Meta round trip, so cold-walk RPC
			// count falls from O(objects) to O(trees).
			children := make([]model.OID, 0, len(entries))
			for _, e := range entries {
				if e.Mode == "160000" {
					continue // gitlink: a commit in another repo — never part of this store's packs (T53 parity)
				}
				children = append(children, e.Target)
			}
			s.Objects.Prefetch(ctx, vr.Repo, children)
			for _, e := range entries {
				if e.Mode == "160000" {
					continue
				}
				enq(e.Target)
			}
		case model.BlobType:
			if filterDrop(filter, wantSet, oid, model.BlobType) {
				continue // blob:none — omitted objects are the promisor's to lazy-fetch
			}
			blobs[oid] = raw
		case model.TagType:
			// Annotated tag: serve the tag object and walk into its target
			// (git peels tags when computing the closure).
			tags[oid] = raw
			tg, terr := model.DecodeTag(raw)
			if terr != nil {
				return nil, nil, nil, nil, nil, terr
			}
			enq(tg.Object)
		default:
			return nil, nil, nil, nil, nil, fmt.Errorf("closure: unsupported object type %q for %s", t, oid)
		}
	}
	return blobs, trees, commits, tags, exclude, nil
}

// haveClosure computes the object set provably present on a client holding
// the given haves: the commit closure of the server-known haves, expanded
// through their trees. Unknown haves are skipped.
//
// Shallow caveat: a client reporting shallow boundaries does NOT hold those
// commits' parent closures (grafted at .git/shallow), so the commit walk
// stops AT each reported boundary — the boundary commit and its tree closure
// are excluded, everything below them is not. Without this bound the
// unshallow/deepen path would exclude objects the client is precisely trying
// to receive ("remote did not send all necessary objects").
func (s *Server) haveClosure(ctx context.Context, repo string, haves, clientShallow []model.OID) map[model.OID]bool {
	exclude := map[model.OID]bool{}
	if len(haves) == 0 {
		return exclude
	}
	s.Objects.Prefetch(ctx, repo, haves) // one batched locate for the whole have list
	shallowStop := map[model.OID]bool{}
	for _, oid := range clientShallow {
		shallowStop[oid] = true
	}
	commitSeen := map[model.OID]bool{}
	queue := append([]model.OID(nil), haves...)
	for len(queue) > 0 {
		oid := queue[0]
		queue = queue[1:]
		if commitSeen[oid] {
			continue
		}
		ci, err := s.Objects.CommitInfo(repo, oid)
		if err != nil {
			continue // unknown to the server: cannot anchor an exclusion
		}
		commitSeen[oid] = true
		exclude[oid] = true
		if !shallowStop[oid] {
			queue = append(queue, ci.Parents...)
		}
	}
	for oid := range commitSeen {
		ci, _ := s.Objects.CommitInfo(repo, oid)
		if ci == nil {
			continue
		}
		var walk func(tree model.OID)
		walk = func(tree model.OID) {
			if exclude[tree] {
				return
			}
			exclude[tree] = true
			entries, err := s.Objects.TreeEntries(repo, tree)
			if err != nil {
				return
			}
			for _, e := range entries {
				if e.IsDir {
					walk(e.Target)
				} else {
					exclude[e.Target] = true
				}
			}
		}
		walk(ci.Tree)
	}
	return exclude
}

// firstKnown returns the first object in haves that the server already has (the v1 negotiation
// common-commit check; a single basic ACK suffices — multi_ack not advertised). Returns the
// zero value when every have in the batch is unknown. One batched locate, no object bytes.
func (s *Server) firstKnown(ctx context.Context, repo string, haves []model.OID) model.OID {
	known := s.Objects.Known(ctx, repo, haves)
	for _, oid := range haves {
		if known[oid] {
			return oid
		}
	}
	return ""
}

// unadvertisedWant validates wants against the advertised refs (the
// allow-reachable-sha1-in-want contract): an oid that is neither an
// advertised ref tip nor reachable from one is rejected. Reachability is the
// full closure walk from the tips — the same trade git's upload-pack makes
// without reachability bitmaps.
// unadvertisedWant validates wants against all advertised refs (auth off).
func (s *Server) unadvertisedWant(ctx context.Context, vr VirtualRepo, wants []model.OID) model.OID {
	return s.wantsBeyondTips(ctx, vr, wants, auth.Identity{})
}

// wantsBeyondTips validates wants against the identity's VISIBLE view of the
// advertised refs (docs/gateway/authorization.md): an oid that is neither a visible tip nor
// reachable from one is rejected — the allow-reachable-sha1-in-want walk,
// scoped to what the caller may actually see. With auth off the filter is a
// no-op and this is the plain reachability contract; with auth on it makes
// objects reachable only through another user's personal branch
// unfetchable even by raw OID.
func (s *Server) wantsBeyondTips(ctx context.Context, vr VirtualRepo, wants []model.OID, id auth.Identity) model.OID {
	refs, err := s.ResolveRefs(ctx, vr)
	if err != nil {
		return "" // cannot advertise → cannot judge; the closure will fail anyway
	}
	refs = s.visibleRefs(id, vr.Repo, refs)
	advertised := map[model.OID]bool{}
	var tips []model.OID
	for _, ref := range refs {
		advertised[ref.OID] = true
		tips = append(tips, ref.OID)
		if peeled := s.peelToCommit(vr.Repo, ref.OID); !peeled.IsZero() && peeled != ref.OID {
			tips = append(tips, peeled) // annotated tag: its target is reachable
		}
	}
	var unknown []model.OID
	for _, w := range wants {
		if !advertised[w] {
			unknown = append(unknown, w)
		}
	}
	if len(unknown) == 0 {
		return ""
	}
	reachable := s.haveClosure(ctx, vr.Repo, tips, nil)
	for _, w := range unknown {
		if !reachable[w] {
			return w
		}
	}
	return ""
}

// peelToCommit follows annotated-tag chains (want <tag-oid> must behave like
// wanting the tagged commit for depth computation; the closure walk serves
// the tag objects themselves). Bounded against malformed tag loops.
func (s *Server) peelToCommit(repo string, oid model.OID) model.OID {
	for i := 0; i < 16; i++ {
		t, raw, err := s.Objects.Raw(context.Background(), repo, oid)
		if err != nil || t != model.TagType {
			return oid
		}
		tg, terr := model.DecodeTag(raw)
		if terr != nil {
			return oid
		}
		oid = tg.Object
	}
	return oid
}
