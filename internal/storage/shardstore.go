package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sync"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/metrics"
	"github.com/banyan-vcs/banyan/internal/model"
)

// Ingest telemetry: what landed, and how much of it — the push plane's
// throughput baseline at /metrics.
var (
	mIngestPacks = metrics.GetCounter("banyan_ingest_packs_total", "packs ingested from pushes/imports")
	mIngestBytes = metrics.GetCounter("banyan_ingest_bytes_total", "pack bytes ingested from pushes/imports")
)

// ObjectService orchestrates the read path (docs/storage/storage.md §3):
// locate (global index) → local cache → cross-node fetch → decode objects.
// It also implements model.ObjectLookup for direct model-layer assembly/projection use.
type ObjectService struct {
	Meta  meta.MetaStore
	Local *LocalShardStore // all-in-one shard store (nil in gateway mode; tests may use it directly)
	Algo  model.HashAlgo

	// Backend owns where pack bytes live (docs/storage/ha.md §3): local disk in
	// all-in-one, the scattered fleet in cluster mode.
	Backend ShardBackend

	// Addressing, when set to hashed mode, maps repo names to opaque
	// storage keys at this one seam (docs/storage/storage.md §6): everything below the
	// ObjectService — backend wire calls and on-disk layouts — speaks keys,
	// never names. Nil = named addressing (the repo name IS the key).
	Addressing *meta.Addressing

	// MemoMaxBytes bounds the total decoded-pack memory (LRU eviction past
	// it); 0 = decodedMemoMaxBytes. Per-pack entry is already gated by
	// packMemoMaxBytes — this is the fleet-wide cap.
	MemoMaxBytes int64

	// Post-materialization consolidation (docs/operations/performance.md §3b
	// 合笼): a persisted synth batch sits beside the push pack, clone closures
	// span both, and whole-pack direct serve dies. Each flush schedules an
	// async Consolidate on a coalescing scheduler. Opt-in — pack-count
	// assertions in tests must stay deterministic.
	AutoConsolidate bool
	// ConsolidateMaxBytes raises the per-group input byte cap for
	// Consolidate (0 = the 256MiB default). Diagnostics knob: at git.git
	// scale the default splits [synth pack, push pack] into two groups, no
	// single pack covers the clone closure, and the superset serve ladder
	// dies (docs/operations/performance.md §3b 发现⑤). Not a tuning
	// recommendation — the cap bounds the merge's working set.
	ConsolidateMaxBytes int64
	// IndexTreesMaxBytes bounds the per-repo decoded-tree cache (0 = the
	// 512MiB default). The unbounded original retained every tree ever
	// decoded for the process lifetime — git.git's walks held ~4.6GB of
	// entry tables (发现⑤'s heap profile). Deployments with RAM to spare
	// can raise it; correctness never depends on the cache.
	IndexTreesMaxBytes int64
	// FetchMemBudget is the per-request serving-memory bound for ONE
	// download request as seen by this read ladder (docs/operations/
	// performance.md §8.2; gitwire.Server carries the twin that routes the
	// serve ladder). Here it tightens the whole-pack fetch+decode+memoize
	// rung: a walk under a squeezed budget only ever parks packs whose
	// bytes fit a quarter of it in the decoded LRU — the shared
	// MemoMaxBytes ceiling still applies on top. 0 = the 200 MiB default;
	// negative keeps the fixed packMemoMaxBytes cap.
	FetchMemBudget int64

	// ChunkThreshold is the pack size above which a received pack is cut
	// into self-contained blocks at ingest (docs/storage/distribution.md
	// §4.2), and ChunkBudget the size a block is laid out to — the copies
	// that keep it self-contained can run a little past it. Zero keeps the
	// defaults (defaultChunkThreshold, defaultChunkBudget); a negative
	// threshold stores every pack whole.
	ChunkThreshold int64
	ChunkBudget    int64

	packs   *packCache
	synths  *synthStore
	indexes *derivedIndex
	locs    *locCache
	consol  *consolidator
	resp    *respCache
}

func NewObjectService(ms meta.MetaStore, local *LocalShardStore, nodes []Node, algo model.HashAlgo) *ObjectService {
	nodeID := "local-1"
	if len(nodes) > 0 {
		nodeID = nodes[0].ID
	}
	return newObjectService(ms, local, &LocalBackend{Local: local, NodeID: nodeID}, algo)
}

// NewObjectServiceWithBackend wires a cluster-mode service (gateway): the
// backend is the scattered store, Local stays nil.
func NewObjectServiceWithBackend(ms meta.MetaStore, backend ShardBackend, algo model.HashAlgo) *ObjectService {
	return newObjectService(ms, nil, backend, algo)
}

func newObjectService(ms meta.MetaStore, local *LocalShardStore, backend ShardBackend, algo model.HashAlgo) *ObjectService {
	return &ObjectService{
		Meta:    ms,
		Local:   local,
		Backend: backend,
		Algo:    algo,
		packs:   newPackCache(),
		synths:  newSynthStore(),
		indexes: newDerivedIndex(),
		locs:    newLocCache(),
		consol:  newConsolidator(),
		resp:    newRespCache(),
	}
}

// locate resolves one object's placement, LRU-first (docs/operations/performance.md P0-1).
func (s *ObjectService) locate(ctx context.Context, repo string, oid model.OID) (meta.ObjectLocation, error) {
	if loc, ok := s.locs.hit(repo, oid); ok {
		return loc, nil
	}
	locs, err := s.Meta.LocateObjects(ctx, repo, []model.OID{oid})
	if err != nil {
		return meta.ObjectLocation{}, err
	}
	loc, ok := locs[oid]
	if !ok {
		return meta.ObjectLocation{}, fmt.Errorf("%w: %s in repo %s", model.ErrObjectNotFound, oid, repo)
	}
	s.locs.put(repo, oid, loc)
	return loc, nil
}

// Prefetch batch-locates every not-yet-cached oid in ONE Meta round trip
// (docs/operations/performance.md P0-1): tree-expansion points feed their children here, cutting
// the cluster's refs RPC count from O(objects) to O(trees).
func (s *ObjectService) Prefetch(ctx context.Context, repo string, oids []model.OID) {
	var missing []model.OID
	for _, oid := range oids {
		if _, ok := s.locs.hit(repo, oid); !ok {
			missing = append(missing, oid)
		}
	}
	if len(missing) == 0 {
		return
	}
	locs, err := s.Meta.LocateObjects(ctx, repo, missing)
	if err != nil {
		return // best-effort: individual locates will surface real errors
	}
	for _, oid := range missing {
		if loc, ok := locs[oid]; ok {
			s.locs.put(repo, oid, loc)
		}
	}
}

// Known reports which of the oids the repo holds — one batched locate plus
// the in-memory synth table (the same-process view Raw would see). Used by
// the fetch negotiation paths (have-ACK checks): no object bytes fetched.
func (s *ObjectService) Known(ctx context.Context, repo string, oids []model.OID) map[model.OID]bool {
	out := make(map[model.OID]bool, len(oids))
	s.synths.markKnown(repo, oids, out)
	var missing []model.OID
	for _, oid := range oids {
		if out[oid] {
			continue
		}
		if _, ok := s.locs.hit(repo, oid); ok {
			out[oid] = true
			continue
		}
		missing = append(missing, oid)
	}
	if len(missing) == 0 {
		return out
	}
	locs, err := s.Meta.LocateObjects(ctx, repo, missing)
	if err != nil {
		return out
	}
	for _, oid := range missing {
		if loc, ok := locs[oid]; ok {
			out[oid] = true
			s.locs.put(repo, oid, loc)
		}
	}
	return out
}

// Raw is the unified read: synthetic objects first, then pack location via
// the global index. Returns the object type and raw encoded bytes.
func (s *ObjectService) Raw(ctx context.Context, repo string, oid model.OID) (model.ObjectType, []byte, error) {
	if so, ok := s.synths.get(repo, oid); ok {
		return so.Type, so.Data, nil
	}

	loc, err := s.locate(ctx, repo, oid)
	if err != nil {
		return "", nil, err
	}
	t, data, err := s.objectFromPack(ctx, repo, oid, loc)
	if err == nil {
		return t, data, nil
	}
	// Stale placement (a repack — possibly on another gateway — moved the
	// object, or the pack's decoded cache held a moved-away oid): drop the
	// repo's location cache and retry exactly once with fresh placements.
	s.locs.invalidate(repo)
	loc, err = s.locate(ctx, repo, oid)
	if err != nil {
		return "", nil, err
	}
	return s.objectFromPack(ctx, repo, oid, loc)
}

func objectFromDecoded(dp *DecodedPack, oid model.OID) (model.ObjectType, []byte, error) {
	if b, ok := dp.Blobs[oid]; ok {
		return model.BlobType, b, nil
	}
	if t, ok := dp.Trees[oid]; ok {
		return model.TreeType, t, nil
	}
	if c, ok := dp.Commits[oid]; ok {
		return model.CommitType, c, nil
	}
	if tg, ok := dp.Tags[oid]; ok {
		return model.TagType, tg, nil
	}
	return "", nil, fmt.Errorf("%w: %s", model.ErrObjectNotFound, oid)
}

// objectFromPack reads one object out of its located pack: decoded-cache
// fast path, then the cheap whole-pack path (a gateway disk-cache hit — one
// decode memoizes the pack, docs/operations/performance.md P2-1), then single-object extraction
// (docs/operations/performance.md P1-1), then the whole-pack network fetch + decode as the final
// fallback (idx-less packs, old nodes, extraction errors).
func (s *ObjectService) objectFromPack(ctx context.Context, repo string, oid model.OID, loc meta.ObjectLocation) (model.ObjectType, []byte, error) {
	if dp := s.packs.getDecoded(repo, loc.PackOID); dp != nil {
		return objectFromDecoded(dp, oid)
	}
	key, kerr := s.storeKey(ctx, repo)
	if kerr != nil {
		return "", nil, kerr
	}
	holders := s.packHolders(ctx, repo, loc.PackOID, loc.NodeID)
	if raw, ok := s.Backend.CheapPack(ctx, key, loc.PackOID, holders); ok {
		if decoded, derr := DecodePack(raw); derr == nil {
			s.packs.putDecoded(repo, loc.PackOID, decoded, s.memoMax())
			return objectFromDecoded(decoded, oid)
		}
	}
	if s.packTooBigToMemo(ctx, repo, loc.PackOID) {
		// A big pack rides ONLY the single-object extraction path: the
		// whole-pack fetch + decode + memoize below would park the entire
		// pack in gateway memory — exactly what the streaming chain avoids.
		t, data, gerr := s.Backend.GetObject(ctx, key, loc.PackOID, oid, holders, s.Algo)
		if gerr != nil {
			return "", nil, fmt.Errorf("%w: %s (big pack %s, extraction failed: %v)",
				model.ErrObjectNotFound, oid, loc.PackOID, gerr)
		}
		return t, data, nil
	}
	// Single-object extraction first. Escalation to the whole-pack fetch +
	// memoize below is cluster-only (PrefersWholePack): there each read is
	// an RPC round trip and one fetch beats a closure walk of them. The
	// local backend never escalates — extraction is a file read, and the
	// escalation would park the pack in memory for nothing (the T50
	// observation: a clone-shaped probe decoding a 20 MiB pack whole to
	// learn three tree shapes).
	if !s.Backend.PrefersWholePack() || !s.locs.ampRead(repo, loc.PackOID) {
		if t, data, err := s.Backend.GetObject(ctx, key, loc.PackOID, oid, holders, s.Algo); err == nil {
			return t, data, nil
		}
	}
	// Amplified on the cluster wire (a closure walk: one whole-pack fetch
	// memoizes everything and lands in the gateway disk cache), or local
	// extraction failed (idx-less pack, old node): whole-pack fallback.
	raw, err := s.Backend.GetPack(ctx, key, loc.PackOID, holders)
	if err != nil {
		return "", nil, err
	}
	dp, err := DecodePack(raw)
	if err != nil {
		return "", nil, fmt.Errorf("%w: pack %s: %v", model.ErrObjectNotFound, loc.PackOID, err)
	}
	s.packs.putDecoded(repo, loc.PackOID, dp, s.memoMax())
	return objectFromDecoded(dp, oid)
}

// packSizeCached reports a pack's byte size, probing the backend once and
// caching it forever (content addressing makes sizes immutable). -1 =
// unknown (old nodes) — callers treat unknown per their own policy.
func (s *ObjectService) packSizeCached(ctx context.Context, repo string, packOID model.OID) int64 {
	if packOID == "" {
		return -1 // the zero OID marks "not a pack" (the synthetic group), never a probe
	}
	if v, ok := s.packs.sizeOf(repo, packOID); ok {
		return v
	}
	key, err := s.storeKey(ctx, repo)
	if err != nil {
		return -1
	}
	size, err := s.Backend.PackSize(ctx, key, packOID, s.packHolders(ctx, repo, packOID, ""))
	if err != nil || size < 0 {
		return -1
	}
	s.packs.rememberSize(repo, packOID, size)
	return size
}

// packTooBigToMemo reports whether the pack exceeds the whole-pack memoize
// cap (objectFromPack guard). Unknown (-1: old nodes) answers false so
// legacy deployments keep the old ladder.
func (s *ObjectService) packTooBigToMemo(ctx context.Context, repo string, packOID model.OID) bool {
	size := s.packSizeCached(ctx, repo, packOID)
	return size > s.packMemoCap()
}

// packMemoCap is the whole-pack memoize ceiling under the per-request
// fetch memory budget: min(32 MiB, budget/4) — the same quarter-share the
// gitwire ladder uses for its small-repo cutoff, so a squeezed budget
// keeps every rung of one request inside the same window. A negative or
// unset budget keeps the fixed 32 MiB (0 resolves to the 200 MiB default).
func (s *ObjectService) packMemoCap() int64 {
	if b := s.FetchMemBudget; b > 0 {
		return min(packMemoMaxBytes, b/4)
	}
	return packMemoMaxBytes
}

func (s *ObjectService) memoMax() int64 {
	if s.MemoMaxBytes > 0 {
		return s.MemoMaxBytes
	}
	return decodedMemoMaxBytes
}

// chunkThreshold is the pack size chunking starts above: the setting when
// it is set, the default otherwise. A negative setting stores every pack
// whole.
func (s *ObjectService) chunkThreshold() int64 {
	if s.ChunkThreshold != 0 {
		return s.ChunkThreshold
	}
	return defaultChunkThreshold
}

func (s *ObjectService) chunkBudget() int64 {
	if s.ChunkBudget > 0 {
		return s.ChunkBudget
	}
	return defaultChunkBudget
}

// IngestPack handles one pushed pack (docs/storage/storage.md §4 write path, docs/storage/ha.md §5):
// decode → backend placement/persist (returns the CONFIRMED holder set C) →
// metadata registration (registration is the fact) → build in-memory indexes.
func (s *ObjectService) IngestPack(ctx context.Context, repo string, packBytes []byte) (model.OID, error) {
	dp, err := DecodePack(packBytes)
	if err != nil {
		return "", err
	}
	// Shape gate: registration is the moment a malformed pack would poison
	// storage (go-git's Parser stops at the header count and never sees the
	// trailing bytes, so a decode success alone proves nothing about the
	// stream's tail). VerifyPackShape is the tail's auditor.
	if serr := VerifyPackShape(packBytes); serr != nil {
		return "", fmt.Errorf("ingest pack: %w", serr)
	}
	// idx v2: written when the observer collected full offset/crc data.
	var idxBytes []byte
	if len(dp.Offsets) == len(dp.Order) {
		if b, err := EncodeIdx(s.Algo, dp.PackOID, dp.Offsets, dp.CRCs); err == nil {
			idxBytes = b
		} else {
			log.Printf("ingest %s: idx encode failed (skip): %v", repo, err)
		}
	}
	key, kerr := s.storeKey(ctx, repo)
	if kerr != nil {
		return "", kerr
	}
	confirmed, err := s.Backend.PutPack(ctx, key, dp.PackOID, packBytes, idxBytes)
	if err != nil {
		return "", err
	}
	if err := s.Meta.PutPack(ctx, repo, dp.PackOID, dp.Order, confirmed); err != nil {
		return "", err
	}
	s.buildIndex(repo, dp)
	if n, unique, fails := s.CommitIndexStats(repo); n > 0 {
		log.Printf("index %s: lightweight commits %d → %d unique bmsg (%.1f%% dedup), render-fails %d",
			repo, n, unique, 100*float64(n-unique)/float64(n), fails)
	}

	s.packs.rememberSize(repo, dp.PackOID, int64(len(packBytes)))
	s.packs.putDecoded(repo, dp.PackOID, dp, s.memoMax())
	mIngestPacks.With().Inc()
	mIngestBytes.With().Add(int64(len(packBytes)))
	return dp.PackOID, nil
}

// IngestPackFile ingests a spooled pack file — the large-push streaming
// path (docs/storage/storage.md §4): the bytes go from the spool to their
// holders without this process parsing them, each holder writes the idx for
// the copy it lands, and one idx read back names the objects to register
// (placeSpool). Nothing is pre-warmed — the decoded-pack cache stays cold
// and commit/tree indexes back-fill lazily on first touch (CommitInfo/
// TreeEntries) — so a multi-hundred-GB import costs the same resident
// window as a small push.
//
// The pack becomes the repository's at once. A push that still has policy
// gates to pass stages instead (StagePackFile), so that a decline can take
// the bytes back; this is for the callers with no gate behind them — an
// import, a bundle — and for repack, whose merged pack must take over the
// rows of the shards it replaces.
//
// It answers the received pack's checksum. A pack large enough to be cut
// is registered as its chunks, named after it as their group.
func (s *ObjectService) IngestPackFile(ctx context.Context, repo, path string, size int64) (model.OID, error) {
	p, err := s.placeSpool(ctx, repo, path, size)
	if err != nil {
		return "", err
	}
	if p.empty {
		return p.packOID, nil
	}
	for i, part := range p.parts {
		if err := s.Meta.PutPack(ctx, repo, part.packOID, part.objects, part.holders); err != nil {
			return "", err
		}
		// packOrder feeds ExactPackHit; the decoded-pack cache stays cold by
		// design (see the doc note above).
		s.packs.recordOrder(repo, part.packOID, part.objects)
		if p.cut {
			s.recordGroup(ctx, repo, part.packOID, p.packOID, i, part.copies)
		}
	}
	mIngestPacks.With().Inc()
	mIngestBytes.With().Add(size)
	return p.packOID, nil
}

// recordGroup puts a landed chunk in its block group, with what it copied
// in. A group that is not recorded costs the verbatim serve of the pack it
// came from and nothing else: the chunks stay packs of their own.
func (s *ObjectService) recordGroup(ctx context.Context, repo string, packOID, group model.OID, seq int, copies []byte) {
	if err := s.Meta.SetPackGroup(ctx, repo, packOID, group, seq, copies); err != nil {
		log.Printf("ingest %s: chunk %s of %s not recorded: %v", repo, packOID, group, err)
	}
}

// placedPart is one pack after placement: what its registration needs. It
// is the received pack, or one of the chunks of a pack too large to store
// whole.
type placedPart struct {
	packOID model.OID
	objects []model.OID // sorted, the order the idx keeps them in
	holders []string    // the confirmed holders
	// copies is a chunk's copy record (encodeCopies); nil for a whole pack.
	copies []byte
}

// placedPack is a spooled pack after placement.
type placedPack struct {
	packOID model.OID // the received pack's checksum; a cut pack's chunks are named after it
	key     string    // the storage key the parts were placed under
	parts   []placedPart
	// cut: the pack was cut, and parts are its chunks in their order.
	cut bool
	// empty: a zero-object pack. It is legal wire traffic — the client
	// pushes refs whose objects the server already holds and git sends the
	// empty pack anyway — with nothing to place or register.
	empty bool
}

// placeSpool lands a spooled pack on its holders and answers what its
// registration needs (docs/storage/distribution.md §4.2). The pack's
// identity is its trailer, read off the end of the file. Its holders write
// the idx from the bytes each of them lands — the hashes, offsets and crcs
// are taken there, R times in parallel — and this process reads one idx back
// and makes no pass over the bytes itself. A holder from before idx
// building leaves the work here as it was: one pass over the pack writes
// the idx, and it is sent to the holders that take it.
//
// A pack over the chunk threshold is cut first (placeChunks): one pass
// over it finds the entry boundaries and it becomes several packs, each
// placed as a pack of its own. A pack that does not cut — one that fits a
// chunk, carries a base too heavy to copy, or is not a well-formed pack
// at all — is stored whole as before.
func (s *ObjectService) placeSpool(ctx context.Context, repo, path string, size int64) (placedPack, error) {
	oid, empty, err := spoolOID(path, size, s.Algo)
	if err != nil {
		return placedPack{}, err
	}
	out := placedPack{packOID: oid, empty: empty}
	if empty {
		return out, nil
	}
	key, kerr := s.storeKey(ctx, repo)
	if kerr != nil {
		return placedPack{}, kerr
	}
	out.key = key
	if threshold := s.chunkThreshold(); threshold > 0 && size > threshold {
		c, cut, cerr := cutSpool(path, size, s.Algo, oid, s.chunkBudget())
		if cerr == nil {
			defer c.f.Close()
			return s.placeChunks(ctx, repo, key, c, cut)
		}
		if !errors.Is(cerr, errNotChunkable) {
			// A malformed pack fails here the same way it fails on the
			// holders: nothing is placed either way.
			log.Printf("ingest %s: pack %s is stored whole: %v", repo, oid, cerr)
		}
	}
	open := func() (io.ReadCloser, error) { return os.Open(path) }
	holders, idx, err := s.Backend.PutPackIndexed(ctx, key, oid, size, open)
	if err != nil {
		return placedPack{}, err
	}
	s.packs.rememberSize(repo, oid, size)
	objects, err := s.placedObjects(ctx, repo, key, placedRef{oid, holders}, idx, func() (packIndex, error) {
		return indexPackFile(path, size, s.Algo)
	})
	if err != nil {
		return placedPack{}, err
	}
	out.parts = []placedPart{{packOID: oid, objects: objects, holders: holders}}
	return out, nil
}

// placedRef names a pack that was just placed, as the idx fallback needs
// it: its checksum and the holders that confirmed it.
type placedRef struct {
	packOID model.OID
	holders []string
}

// placedObjects reads the idx of a pack that was just placed and answers
// the pack's objects. The idx is the one a holder built, when the holders
// are from a release that builds one; otherwise build writes it here and
// it is sent to the holders. The fallback is the gate too: the holders
// landed the pack before anyone parsed it, so a pack no idx can be written
// for is taken off them.
func (s *ObjectService) placedObjects(ctx context.Context, repo, key string, ref placedRef, idx []byte, build func() (packIndex, error)) ([]model.OID, error) {
	if idx == nil {
		built, berr := build()
		if berr != nil || built.packOID != ref.packOID || built.idxBytes == nil {
			s.packs.forgetSize(repo, ref.packOID)
			s.Backend.DeletePack(ctx, key, ref.packOID, ref.holders)
			if berr == nil {
				berr = fmt.Errorf("pack %s: no idx could be written", ref.packOID)
			}
			return nil, berr
		}
		s.Backend.PutPackIdx(ctx, key, ref.packOID, ref.holders, built.idxBytes)
		idx = built.idxBytes
	}
	objects, oerr := idxOIDs(idx, s.Algo, ref.packOID)
	if oerr != nil {
		s.packs.forgetSize(repo, ref.packOID)
		s.Backend.DeletePack(ctx, key, ref.packOID, ref.holders)
		return nil, oerr
	}
	return objects, nil
}

// cutSpool makes the boundary pass over a spooled pack and lays out its
// chunks: the cutter, kept open for the readers its chunks draw, and the
// cut. A pack that does not cut answers an error wrapping errNotChunkable.
func cutSpool(path string, size int64, algo model.HashAlgo, oid model.OID, budget int64) (*chunker, *chunkCut, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	c, err := newChunker(f, size, algo, oid)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	cut, err := c.cut(budget, budget)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return c, cut, nil
}

// placeChunks lands a cut pack's chunks, a few at a time. Each chunk is a
// placement of its own — its holders build its idx in parallel — so the
// scan of one large pack is spread over the fleet as many small ones
// (docs/storage/distribution.md §4.2 step 2). Nothing is registered here;
// a chunk that fails takes the whole pack back with it.
func (s *ObjectService) placeChunks(ctx context.Context, repo, key string, c *chunker, cut *chunkCut) (placedPack, error) {
	parts := make([]placedPart, len(cut.chunks))
	errs := make([]error, len(cut.chunks))
	gate := make(chan struct{}, chunkWorkers)
	var wg sync.WaitGroup
	for i, ch := range cut.chunks {
		wg.Add(1)
		go func(i int, ch *chunk) {
			defer wg.Done()
			gate <- struct{}{}
			defer func() { <-gate }()
			parts[i], errs[i] = s.placeChunk(ctx, repo, key, c, ch)
			if errs[i] == nil {
				parts[i].copies = encodeCopies(ch, len(cut.chunks))
			}
		}(i, ch)
	}
	wg.Wait()
	for i, err := range errs {
		if err == nil {
			continue
		}
		for j, part := range parts {
			if errs[j] == nil {
				s.packs.forgetSize(repo, part.packOID)
				s.Backend.DeletePack(ctx, key, part.packOID, part.holders)
			}
		}
		return placedPack{}, fmt.Errorf("pack %s: chunk %d of %d: %w", cut.group, i, len(cut.chunks), err)
	}
	return placedPack{packOID: cut.group, key: key, parts: parts, cut: true}, nil
}

// placeChunk seals one chunk and places it like a whole pack (placeSpool):
// its holders land it and build the idx from what they land, and the idx
// read back names its objects.
func (s *ObjectService) placeChunk(ctx context.Context, repo, key string, c *chunker, ch *chunk) (placedPart, error) {
	if err := c.seal(ch); err != nil {
		return placedPart{}, err
	}
	open := func() (io.ReadCloser, error) { return c.open(ch) }
	holders, idx, err := s.Backend.PutPackIndexed(ctx, key, ch.oid, ch.size, open)
	if err != nil {
		return placedPart{}, err
	}
	s.packs.rememberSize(repo, ch.oid, ch.size)
	objects, err := s.placedObjects(ctx, repo, key, placedRef{ch.oid, holders}, idx, func() (packIndex, error) {
		return indexSpooledChunk(c, ch)
	})
	if err != nil {
		return placedPart{}, err
	}
	return placedPart{packOID: ch.oid, objects: objects, holders: holders}, nil
}

// indexSpooledChunk writes a chunk out once and indexes the copy: the
// indexer reads a file, and a chunk exists only as ranges of the spool.
func indexSpooledChunk(c *chunker, ch *chunk) (packIndex, error) {
	f, err := CreateSpool("banyan-chunk-*.pack")
	if err != nil {
		return packIndex{}, err
	}
	name := f.Name()
	defer os.Remove(name)
	r, err := c.open(ch)
	if err != nil {
		f.Close()
		return packIndex{}, err
	}
	n, cerr := io.Copy(f, r)
	r.Close()
	if cerr != nil {
		f.Close()
		return packIndex{}, cerr
	}
	if err := f.Close(); err != nil {
		return packIndex{}, err
	}
	return indexPackFile(name, n, c.algo)
}

// ExactPackHit implements the hot-path whole-pack direct serve (docs/storage/storage.md §5):
// when the requested object set exactly equals a stored pack's object set it
// returns that pack OID; the caller can stream the pack bytes verbatim, skipping online re-encoding (re-hash + re-compress).
// The map's value (each object's type) is incidental — only membership is
// probed; the clone-shaped passes hand their typed enumeration straight through.
func (s *ObjectService) ExactPackHit(repo string, oids map[model.OID]model.ObjectType) (model.OID, bool) {
	return s.packs.exactHit(repo, oids)
}

// PackSupersetHit reports a stored pack that CONTAINS every requested
// object (docs/storage/storage.md §5): a superset pack streams verbatim
// too — git clients tolerate extra objects (index-pack keeps them), so the
// trade is a few extra bytes against the whole closure walk plus online
// re-encode. The post-materialization consolidation (AutoConsolidate)
// makes this the steady state: one pack holds the pushed objects plus the
// woven/projection synthetics, and a clone wants a subset of it. Exact
// equality stays the first preference; candidates scan smallest-first so
// the fewest-extras pack wins.
func (s *ObjectService) PackSupersetHit(repo string, oids map[model.OID]model.ObjectType) (model.OID, bool) {
	return s.packs.supersetHit(repo, oids)
}

// SinglePackCover reports the repo's sole pack when every want is located
// in it (docs/operations/performance.md §3b 发现⑤ fix): a single-pack
// repository holds its whole persisted universe, and advertised tips are
// fetchable by contract (the gitaly fsck guarantee), so a clone-shaped
// wants' closure is contained in that pack — the response streams verbatim
// with ZERO enumeration. That matters at git.git scale, where the closure
// walk is a million index misses over an un-indexed streamed pack. A want
// living only in the synthetic table (unflushed) or in another pack answers
// false and the ladder proceeds.
func (s *ObjectService) SinglePackCover(ctx context.Context, repo string, wants []model.OID) (model.OID, bool) {
	packs, err := s.Meta.ListPacks(ctx, repo)
	if err != nil || len(packs) != 1 {
		return "", false
	}
	pack := packs[0].PackOID
	locs, lerr := s.Meta.LocateObjects(ctx, repo, wants)
	if lerr != nil {
		return "", false
	}
	for _, w := range wants {
		loc, ok := locs[w]
		if !ok || loc.PackOID != pack {
			return "", false
		}
	}
	return pack, true
}

// Placements reports each object's pack OID — synthetic objects report the
// zero OID. One batched locate feeds the cache (Prefetch), then everything
// is answered from the warmed cache; unknown placement reports zero (the
// caller still reads such objects through Raw). The streaming serve uses
// this to group its output by pack: contiguity keeps the decoded-pack LRU
// from thrashing when a closure spans many packs.
func (s *ObjectService) Placements(ctx context.Context, repo string, oids []model.OID) map[model.OID]model.OID {
	s.Prefetch(ctx, repo, oids)
	out := make(map[model.OID]model.OID, len(oids))
	s.synths.markPlacements(repo, oids, out)
	for _, oid := range oids {
		if _, isSynth := out[oid]; isSynth {
			continue
		}
		if loc, ok := s.locs.hit(repo, oid); ok {
			out[oid] = loc.PackOID
			continue
		}
		out[oid] = ""
	}
	return out
}

// CachedPackSize reports a pack's byte size, probing the backend once and
// caching forever (content addressing makes sizes immutable); -1 = unknown.
// The streaming serve uses the pack-group total as its small-repo cutoff.
func (s *ObjectService) CachedPackSize(ctx context.Context, repo string, packOID model.OID) int64 {
	return s.packSizeCached(ctx, repo, packOID)
}

// --- model.ObjectLookup implementation (the model layer reads objects through this) ---

// packHolders resolves a pack's full holder set from the pack registry,
// falling back to the single location hint when the pack is not registered
// (should not happen — registration precedes visibility).
//
// The registry is a refs round trip, and the per-object read path asks once
// per object: a pack over the whole-pack memo cap paid it for every object
// it served (docs/storage/distribution.md §5). The answer is kept briefly
// beside the locations — long enough for the reads that follow one locate,
// short enough for holders that moved.
func (s *ObjectService) packHolders(ctx context.Context, repo string, packOID model.OID, hint string) []string {
	if holders, ok := s.locs.holders(repo, packOID); ok {
		return holders
	}
	info, err := s.Meta.GetPack(ctx, repo, packOID)
	if err == nil {
		s.locs.putHolders(repo, packOID, info.Nodes)
		return info.Nodes
	}
	if hint != "" {
		return []string{hint}
	}
	return nil
}

// PackBytes fetches raw pack bytes (whole-pack direct serve, repack input),
// routed through the backend with holder fallback.
func (s *ObjectService) PackBytes(ctx context.Context, repo string, packOID model.OID) ([]byte, error) {
	key, err := s.storeKey(ctx, repo)
	if err != nil {
		return nil, err
	}
	return s.Backend.GetPack(ctx, key, packOID, s.packHolders(ctx, repo, packOID, ""))
}

// OpenPackStream opens a stored pack for verbatim streaming (exact-pack
// serve, docs/storage/storage.md §5): node disk → network → response, one small window —
// the bytes never transit gateway memory whole.
func (s *ObjectService) OpenPackStream(ctx context.Context, repo string, packOID model.OID) (io.ReadCloser, int64, error) {
	key, err := s.storeKey(ctx, repo)
	if err != nil {
		return nil, 0, err
	}
	return s.Backend.OpenPack(ctx, key, packOID, s.packHolders(ctx, repo, packOID, ""))
}

// RepoBytes reports the repo's total pack bytes — the scale statistic
// behind the full-clone budget (docs/operations/performance.md §6) and the hook payload's
// repo_bytes field (docs/gateway/git-compat.md §7). Sizes are content-immutable and
// probe-cached (ingest primes them), so after the first ask this is map
// lookups over the pack registry. A staged pack is not one of the
// repository's and is not counted: it is not what a clone would transfer,
// and it may still be taken back. The push that staged it adds the pack's
// bytes to its own hook payload (StagedPack.PendingBytes).
func (s *ObjectService) RepoBytes(ctx context.Context, repo string) (int64, error) {
	packs, err := s.Meta.ListPacks(ctx, repo)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, p := range packs {
		if sz := s.packSizeCached(ctx, repo, p.PackOID); sz > 0 {
			total += sz
		}
	}
	return total, nil
}

// RenameRepo renames a repository end to end (docs/storage/storage.md §6, write barrier
// §6a). Two phases around the storage move:
//
//  1. BeginRename installs the fence at the metadata authority: every
//     mutating operation on either name fails with ErrRepoRenaming until
//     the flip. A push racing the rename therefore FAILS CLEANLY — its
//     client retries under the settled name — instead of landing a
//     confirmed-but-invisible write under the name about to die.
//
//  2. the move itself, then the registry flip, which lifts the fence in
//     the same transaction.
//
//     hashed addressing: the registry flip alone — the storage key derives
//     from the immutable storage id and never moves. The fence still applies:
//     a registration under the old name must not commit after the flip.
//     named addressing:  every storage location moves (idempotent — re-running
//     after a partial failure only hits laggards), the registry flips LAST,
//     so the data is never behind the name it is looked up by.
//
// Crash between phases leaves the fence standing: the repo rejects writes
// until the rename is re-run (idempotent) or aborted — liveness for the
// operator, never a silent split. Named-mode boundary (honest): the move
// fans out to the backend's current node view; a node absent from that view
// keeps the old-named directory and must be renamed after it returns
// (re-run the same call — nodes already moved answer OK; leftover
// directories are the fleet sweep's to reclaim).
func (s *ObjectService) RenameRepo(ctx context.Context, from, to string) error {
	if err := s.Meta.BeginRename(ctx, from, to); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = s.Meta.AbortRename(context.WithoutCancel(ctx), from, to)
		}
	}()
	if s.Addressing != nil && s.Addressing.Mode == "hashed" {
		if err := s.Meta.RenameRepo(ctx, from, to); err != nil {
			return err
		}
		committed = true
		return nil
	}
	if err := s.Backend.RenameRepo(ctx, from, to); err != nil {
		return err
	}
	if err := s.Meta.RenameRepo(ctx, from, to); err != nil {
		return err
	}
	committed = true
	return nil
}

// DeleteRepo reclaims the repo's storage bytes and drops every registry row
// (repository deletion, gitaly RemoveRepository). Hashed addressing keeps the
// immutable storage key — only the registry rows go; a later repo of the same
// name starts clean (its old key is unreachable garbage until the fleet sweep
// reclaims it, docs/storage/ha.md §8.7).
func (s *ObjectService) DeleteRepo(ctx context.Context, repo string) error {
	if s.Addressing == nil || s.Addressing.Mode != "hashed" {
		if err := s.Backend.DeleteRepo(ctx, repo); err != nil {
			return err
		}
	}
	return s.Meta.DeleteRepo(ctx, repo)
}

// storeKey resolves the repo's storage key (addressing modes, docs/storage/storage.md §6);
// the identity mapping unless hashed addressing is wired.
func (s *ObjectService) storeKey(ctx context.Context, repo string) (string, error) {
	if s.Addressing == nil {
		return repo, nil
	}
	return s.Addressing.Key(ctx, repo)
}

// repoLookup binds a per-repo ObjectLookup view for the model layer.
type repoLookup struct {
	svc  *ObjectService
	repo string
}

func (s *ObjectService) Lookup(repo string) model.ObjectLookup {
	return &repoLookup{svc: s, repo: repo}
}

// TreeStoreFor returns a writable repo view (for assembly, docs/design/data-model.md §4):
// reads go through cache/packs; PutTree persists assembly-produced new trees into the synthetic-object layer.
func (s *ObjectService) TreeStoreFor(repo string) model.TreeStore {
	return &synthTreeStore{lookup: s.Lookup(repo), svc: s, repo: repo}
}

type synthTreeStore struct {
	lookup model.ObjectLookup
	svc    *ObjectService
	repo   string
}

func (a *synthTreeStore) Blob(oid model.OID) ([]byte, error)      { return a.lookup.Blob(oid) }
func (a *synthTreeStore) Tree(oid model.OID) (*model.Tree, error) { return a.lookup.Tree(oid) }
func (a *synthTreeStore) Commit(oid model.OID) (*model.AnchoredCommit, error) {
	return a.lookup.Commit(oid)
}

func (a *synthTreeStore) PutTree(t *model.Tree) model.OID {
	encoded, err := t.Encode()
	if err != nil {
		return ""
	}
	oid := t.OID(a.svc.Algo)
	a.svc.PutSynthetic(a.repo, oid, model.TreeType, encoded)
	return oid
}

func (r *repoLookup) Blob(oid model.OID) ([]byte, error) {
	t, data, err := r.svc.Raw(context.Background(), r.repo, oid)
	if err != nil {
		return nil, err
	}
	if t != model.BlobType {
		return nil, fmt.Errorf("%w: %s is %s, want blob", model.ErrObjectNotFound, oid, t)
	}
	return data, nil
}

// Tree goes through the tree-entry index (docs/storage/storage.md §1.3): parse once, memoize
// forever; repeated path walks in projection/closure traversal all hit the cache.
// The returned slice is index-owned; callers must not modify it.
func (r *repoLookup) Tree(oid model.OID) (*model.Tree, error) {
	entries, err := r.svc.TreeEntries(r.repo, oid)
	if err != nil {
		return nil, err
	}
	return &model.Tree{Entries: entries}, nil
}

func (r *repoLookup) Commit(oid model.OID) (*model.AnchoredCommit, error) {
	t, data, err := r.svc.Raw(context.Background(), r.repo, oid)
	if err != nil {
		return nil, err
	}
	if t != model.CommitType {
		return nil, fmt.Errorf("%w: %s is %s, want commit", model.ErrObjectNotFound, oid, t)
	}
	return model.DecodeCommit(data)
}
