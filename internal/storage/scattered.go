package storage

import (
	"context"
	"fmt"
	"io"
	"log"
	"math/rand"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/banyan-vcs/banyan/internal/clusterauth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/metrics"
	"github.com/banyan-vcs/banyan/internal/model"
)

// The replica-integrity plane's observability (review fix E): every holder
// that fails trailer verification and falls through to the next replica —
// a nonzero trend means disks are rotting somewhere.
var mHolderFallback = metrics.GetCounter("banyan_pack_holder_fallbacks_total",
	"pack reads that failed verification on one holder and fell through to the next replica")

func noteHolderFallback() { mHolderFallback.With().Inc() }

// --- ScatteredStore: the gateway's shard backend (docs/storage/ha.md §3/§5) ---

// ScatteredStore places each pack on R random healthy nodes, confirms W
// writes, and reads from any holder. Registration is the fact: PutPack
// returns exactly the confirmed holder set for the caller to register.
type ScatteredStore struct {
	Refs      *meta.RefsClient
	DefaultR  int    // cluster default replica target
	WriteAcks string // "quorum" (default) | "all" | "one"
	// Token is carried to every node the store places packs on or reads
	// them from (internal/clusterauth); the nodes ask for it.
	Token clusterauth.Token
	// DiskCache persists whole packs on gateway disk (docs/operations/performance.md P2-1): a
	// restart serves its first clones from disk instead of re-transferring
	// from storage nodes. Optional — nil disables.
	DiskCache *DiskPackCache

	healthyTTL time.Duration
	healthyMu  sync.Mutex
	healthy    []meta.NodeInfo
	healthyAt  time.Time
	clientsMu  sync.Mutex
	clients    map[string]*NodeClient
	// reads counts the whole-pack reads: each starts at the next of the
	// block's holders (docs/storage/distribution.md §2).
	reads atomic.Uint64
}

func NewScatteredStore(refs *meta.RefsClient, defaultR int, writeAcks string) *ScatteredStore {
	if defaultR <= 0 {
		defaultR = 3
	}
	if writeAcks == "" {
		writeAcks = "quorum"
	}
	return &ScatteredStore{
		Refs:       refs,
		DefaultR:   defaultR,
		WriteAcks:  writeAcks,
		healthyTTL: 2 * time.Second,
		clients:    map[string]*NodeClient{},
	}
}

func (s *ScatteredStore) client(addr string) *NodeClient {
	s.clientsMu.Lock()
	defer s.clientsMu.Unlock()
	if c, ok := s.clients[addr]; ok {
		return c
	}
	c := NewNodeClient("http://" + addr)
	c.Token = s.Token
	s.clients[addr] = c
	return c
}

// healthyNodes caches the refs health view briefly: a stale view at worst
// costs a failed PUT (that node just doesn't confirm).
func (s *ScatteredStore) healthyNodes(ctx context.Context) []meta.NodeInfo {
	s.healthyMu.Lock()
	if time.Since(s.healthyAt) < s.healthyTTL && s.healthy != nil {
		out := s.healthy
		s.healthyMu.Unlock()
		return out
	}
	s.healthyMu.Unlock()
	nodes, err := s.Refs.HealthyNodes(ctx)
	if err != nil || len(nodes) == 0 {
		s.healthyMu.Lock()
		out := s.healthy // fall back to the last known view on RPC failure
		s.healthyMu.Unlock()
		return out
	}
	s.healthyMu.Lock()
	s.healthy, s.healthyAt = nodes, time.Now()
	out := nodes
	s.healthyMu.Unlock()
	return out
}

// pickRandom draws n distinct entries at random (placement, docs/storage/ha.md §3).
func pickRandom[T any](items []T, n int) []T {
	if n >= len(items) {
		return append([]T(nil), items...)
	}
	pool := append([]T(nil), items...)
	rand.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
	return pool[:n]
}

func acksFor(replicas int, mode string) int {
	switch mode {
	case "one":
		return 1
	case "all":
		return replicas
	default: // quorum
		return replicas/2 + 1
	}
}

func (s *ScatteredStore) PutPack(ctx context.Context, repo string, packOID model.OID, packBytes, idxBytes []byte) ([]string, error) {
	return putPackStreamFromBytes(ctx, s, repo, packOID, packBytes, idxBytes)
}

// PrefersWholePack is true on the cluster wire: each GetObject is an RPC
// round trip, so an amplified closure walk takes ONE whole-pack fetch +
// decode + memoize over thousands of per-object round trips.
func (s *ScatteredStore) PrefersWholePack() bool { return true }

// PutPackStream fans the pack out to R healthy nodes in parallel, each
// writer drawing its own reader of the same bytes (the spooled push file) —
// the pack never sits whole in gateway memory.
func (s *ScatteredStore) PutPackStream(ctx context.Context, repo string, packOID model.OID, size int64, open func() (io.ReadCloser, error), idxBytes []byte) ([]string, error) {
	return s.place(ctx, repo, packOID, func(addr string) error {
		return s.client(addr).PutPackStream(ctx, repo, packOID, size, open, idxBytes)
	})
}

// PutPackIndexed fans the pack out the same way with no idx, each holder
// writing its own (docs/storage/distribution.md §4.2 step 2). One of them
// is asked for it afterwards; which one does not matter, a pack has one idx.
// A holder from before idx building answers not-found: the caller writes the
// idx itself, as the gateway always did.
func (s *ScatteredStore) PutPackIndexed(ctx context.Context, repo string, packOID model.OID, size int64, open func() (io.ReadCloser, error)) ([]string, []byte, error) {
	holders, err := s.place(ctx, repo, packOID, func(addr string) error {
		return s.client(addr).PutPackBuild(ctx, repo, packOID, size, func() (io.Reader, error) { return open() })
	})
	if err != nil {
		return nil, nil, err
	}
	idx, ierr := s.PackIdx(ctx, repo, packOID, holders)
	if ierr != nil {
		log.Printf("scattered: pack %s: no holder wrote an idx (%v); the gateway writes it", packOID, ierr)
	}
	return holders, idx, nil
}

// PackIdx reads a pack's idx from the first holder that has one; a pack
// whose every holder lacks it answers ErrObjectNotFound. An idx that names
// another pack is not one: the copy is left alone and the next holder read.
func (s *ScatteredStore) PackIdx(ctx context.Context, repo string, packOID model.OID, holders []string) ([]byte, error) {
	byID := s.healthyAddrs(ctx)
	for _, id := range rotate(holders, s.reads.Add(1)) {
		addr, ok := byID[id]
		if !ok {
			continue
		}
		idx, err := s.client(addr).GetIdx(ctx, repo, packOID)
		if err != nil {
			continue // not built here (or an older node): the next holder
		}
		if !IdxNamesPack(idx, algoOfPackOID(packOID), packOID) {
			log.Printf("scattered: holder %s idx of %s names another pack", id, packOID)
			continue
		}
		return idx, nil
	}
	return nil, fmt.Errorf("%w: idx of %s on %v", model.ErrObjectNotFound, packOID, holders)
}

// PutPackIdx lands an idx on each holder. A holder from before the idx
// endpoint answers 404 and keeps its copy as it is; any other refusal is
// logged the same way — the pack is on the node and reads whole without the
// idx, and the sweep repairs the copy later (docs/storage/ha.md §8.7).
func (s *ScatteredStore) PutPackIdx(ctx context.Context, repo string, packOID model.OID, holders []string, idx []byte) error {
	byID := s.healthyAddrs(ctx)
	for _, id := range holders {
		addr, ok := byID[id]
		if !ok {
			continue
		}
		if err := s.client(addr).PutIdx(ctx, repo, packOID, idx); err != nil {
			log.Printf("scattered: holder %s idx of %s: %v", id, packOID, err)
		}
	}
	return nil
}

// healthyAddrs maps the health view's node IDs to addresses.
func (s *ScatteredStore) healthyAddrs(ctx context.Context) map[string]string {
	byID := map[string]string{}
	for _, n := range s.healthyNodes(ctx) {
		byID[n.ID] = n.Addr
	}
	return byID
}

// rotate answers a block's holders in the order to try them for one read,
// starting at the k-th and wrapping around. Reads that all start at the
// first holder put the whole of a hot block's load on one node while the
// replicas beside it sat idle (docs/storage/distribution.md §2). Every
// holder is still tried before a read fails.
func rotate(holders []string, k uint64) []string {
	if len(holders) < 2 {
		return holders
	}
	start := int(k % uint64(len(holders)))
	return append(append(make([]string, 0, len(holders)), holders[start:]...), holders[:start]...)
}

// whereToStart rotates a single-object read by the object's own name: the
// same object keeps coming from the same holder, which then has it in its
// page cache, and the objects of one pack spread over the holders.
func whereToStart(oid model.OID) uint64 {
	v, err := strconv.ParseUint(string(oid[:min(16, len(oid))]), 16, 64)
	if err != nil {
		return 0
	}
	return v
}

// place draws R healthy nodes and puts the pack on them in parallel through
// put, then answers the holders that confirmed, in target order. Fewer
// confirmations than the write mode asks for is an error and names the count.
func (s *ScatteredStore) place(ctx context.Context, repo string, packOID model.OID, put func(addr string) error) ([]string, error) {
	healthy := s.healthyNodes(ctx)
	if len(healthy) == 0 {
		return nil, fmt.Errorf("scattered: no healthy storage nodes")
	}
	replicas := s.DefaultR
	if r, err := s.Refs.GetPlacement(ctx, repo); err == nil && r > 0 {
		replicas = r
	}
	if replicas > len(healthy) {
		replicas = len(healthy) // degrade: fewer nodes than target
	}
	targets := pickRandom(healthy, replicas)

	type result struct {
		node meta.NodeInfo
		ok   bool
	}
	results := make([]result, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(i int, t meta.NodeInfo) {
			defer wg.Done()
			results[i] = result{node: t, ok: put(t.Addr) == nil}
		}(i, t)
	}
	wg.Wait()

	var confirmed []string
	for _, r := range results {
		if r.ok {
			confirmed = append(confirmed, r.node.ID)
		}
	}
	if need := acksFor(replicas, s.WriteAcks); len(confirmed) < need {
		return nil, fmt.Errorf("scattered: pack %s confirmed on %d/%d nodes (need %d)",
			packOID, len(confirmed), replicas, need)
	}
	return confirmed, nil
}

// OpenPack streams one pack for verbatim serve (exact-pack hit, docs/storage/storage.md
// §5): gateway disk cache first; else the body lands through a VERIFYING
// pass — SpoolVerifiedCopy into the cache temp file (or a plain temp file
// on a cache-less gateway), trailer checked at EOF, and only a verified
// body replays to the consumer. A corrupted holder falls through to the
// next replica instead of streaming bad bytes at the client: bytes already
// sent cannot be unsent, so verification happens before the first one goes
// out. The disk hop is the same one the write-through tee always paid; the
// consumer still reads a stream, never a buffer.
func (s *ScatteredStore) OpenPack(ctx context.Context, repo string, packOID model.OID, holders []string) (io.ReadCloser, int64, error) {
	if s.DiskCache != nil {
		if f, size, ok := s.DiskCache.Open(repo, packOID); ok {
			return f, size, nil
		}
	}
	byID := s.healthyAddrs(ctx)
	for _, id := range rotate(holders, s.reads.Add(1)) {
		addr, ok := byID[id]
		if !ok {
			continue
		}
		rc, _, err := s.client(addr).OpenPack(ctx, repo, packOID)
		if err != nil {
			continue
		}
		if s.DiskCache != nil {
			if put, perr := s.DiskCache.BeginPut(repo, packOID); perr == nil {
				_, sum, trailerOK, cerr := SpoolVerifiedCopy(put, rc, algoOfPackOID(packOID))
				rc.Close()
				if cerr == nil {
					cerr = checkPackTrailer(packOID, sum, trailerOK)
				}
				if cerr != nil {
					put.Abort()
					noteHolderFallback()
					log.Printf("scattered: holder %s pack %s: %v (trying next holder)", id, packOID, cerr)
					continue
				}
				if err := put.Complete(); err != nil {
					put.Abort()
					noteHolderFallback()
					log.Printf("scattered: cache complete %s: %v (trying next holder)", packOID, err)
					continue
				}
				if f, size, ok := s.DiskCache.Open(repo, packOID); ok {
					return f, size, nil
				}
				continue
			}
		}
		// Cache-less gateway: verify through a temp file and replay it.
		if f, size, verr := verifiedTempPack(rc, packOID); verr == nil {
			return f, size, nil
		} else {
			rc.Close()
			noteHolderFallback()
			log.Printf("scattered: holder %s pack %s: %v (trying next holder)", id, packOID, verr)
		}
	}
	return nil, 0, errNoHolder(packOID, holders)
}

// verifiedTempPack lands a holder's body in a spool file with the trailer
// verified, and answers a replay handle that removes the file on Close (the
// cache-less verbatim path).
func verifiedTempPack(rc io.Reader, packOID model.OID) (io.ReadCloser, int64, error) {
	tmp, err := CreateSpool("banyan-openpack-*")
	if err != nil {
		return nil, 0, err
	}
	name := tmp.Name()
	n, sum, trailerOK, cerr := SpoolVerifiedCopy(tmp, rc, algoOfPackOID(packOID))
	if cerr == nil {
		cerr = checkPackTrailer(packOID, sum, trailerOK)
	}
	if cerr != nil {
		tmp.Close()
		os.Remove(name)
		return nil, 0, cerr
	}
	if _, serr := tmp.Seek(0, io.SeekStart); serr != nil {
		tmp.Close()
		os.Remove(name)
		return nil, 0, serr
	}
	return &tempPackFile{f: tmp, name: name}, n, nil
}

type tempPackFile struct {
	f    *os.File
	name string
}

func (t *tempPackFile) Read(p []byte) (int, error) { return t.f.Read(p) }
func (t *tempPackFile) Close() error {
	err := t.f.Close()
	os.Remove(t.name)
	return err
}

// PackSize reports a pack's byte size cheaply: cache index first, then a
// HEAD to the first reachable holder. -1 = unknown (old nodes) — callers
// treat unknown as "no guard" and keep legacy behavior.
func (s *ScatteredStore) PackSize(ctx context.Context, repo string, packOID model.OID, holders []string) (int64, error) {
	if s.DiskCache != nil {
		if size, ok := s.DiskCache.SizeHit(repo, packOID); ok {
			return size, nil
		}
	}
	byID := s.healthyAddrs(ctx)
	for _, id := range rotate(holders, s.reads.Add(1)) {
		addr, ok := byID[id]
		if !ok {
			continue
		}
		if size, err := s.client(addr).HeadPack(ctx, repo, packOID); err == nil {
			return size, nil
		}
	}
	return -1, nil
}

func (s *ScatteredStore) GetPack(ctx context.Context, repo string, packOID model.OID, holders []string) ([]byte, error) {
	// Disk cache first (docs/operations/performance.md P2-1): content-addressed by pack OID, so a
	// hit is the pack and no node round trip is needed.
	if s.DiskCache != nil {
		if raw, ok := s.DiskCache.Get(repo, packOID); ok {
			return raw, nil
		}
	}
	// Resolve holder IDs to addresses through the health view (dead holders
	// may still be listed; their GET failing just falls through to the next).
	byID := s.healthyAddrs(ctx)
	var lastErr error
	for _, id := range rotate(holders, s.reads.Add(1)) {
		addr, ok := byID[id]
		if !ok {
			continue
		}
		raw, err := s.client(addr).GetPack(ctx, repo, packOID)
		if err == nil {
			// Trailer-verify before serving or caching: a corrupted replica
			// (bit rot, a bad disk) falls through to the next holder instead
			// of surfacing as a mid-decode failure — or worse, landing in
			// the disk cache as the "good" copy.
			if verr := verifyPackBytes(packOID, raw); verr != nil {
				noteHolderFallback()
				log.Printf("scattered: holder %s %v (trying next holder)", id, verr)
				lastErr = verr
				continue
			}
			if s.DiskCache != nil {
				_ = s.DiskCache.Put(repo, packOID, raw) // best-effort
			}
			return raw, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errNoHolder(packOID, holders)
}

// CheapPack: a disk-cache hit IS the pack (content-addressed, docs/operations/performance.md
// P2-1) — but only when small: a cached big pack is NOT cheap to load
// (whole-pack decode + memoize would park it in gateway memory), so
// GetCapped routes big packs back to the single-object path.
func (s *ScatteredStore) CheapPack(_ context.Context, repo string, packOID model.OID, _ []string) ([]byte, bool) {
	if s.DiskCache == nil {
		return nil, false
	}
	return s.DiskCache.GetCapped(repo, packOID, packMemoMaxBytes)
}

// GetObject single-object extraction with holder fallback (docs/operations/performance.md P1-1):
// the holder resolves the object via its local idx — the wire carries one
// object instead of the whole pack. Any failure surfaces as an error; the
// caller falls back to GetPack.
func (s *ScatteredStore) GetObject(ctx context.Context, repo string, packOID, oid model.OID, holders []string, algo model.HashAlgo) (model.ObjectType, []byte, error) {
	byID := s.healthyAddrs(ctx)
	var lastErr error
	for _, id := range rotate(holders, whereToStart(oid)) {
		addr, ok := byID[id]
		if !ok {
			continue
		}
		t, data, err := s.client(addr).GetObject(ctx, repo, packOID, oid, algo)
		if err == nil {
			return t, data, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return "", nil, lastErr
	}
	return "", nil, errNoHolder(packOID, holders)
}

func (s *ScatteredStore) DeletePack(ctx context.Context, repo string, packOID model.OID, holders []string) {
	byID := map[string]string{}
	for _, n := range s.healthyNodes(ctx) {
		byID[n.ID] = n.Addr
	}
	var wg sync.WaitGroup
	for _, id := range holders {
		addr, ok := byID[id]
		if !ok {
			continue
		}
		wg.Add(1)
		go func(addr string) {
			defer wg.Done()
			_ = s.client(addr).DeletePack(ctx, repo, packOID)
		}(addr)
	}
	wg.Wait()
}

// RenameRepo fans a directory move out to every node in the current health
// view (named addressing, docs/storage/storage.md §6). Idempotent per node: a holder without
// the source answers OK, so a re-run after a partial failure only reaches
// laggards. Any refusal aborts before the registry flip at the caller.
func (s *ScatteredStore) RenameRepo(ctx context.Context, from, to string) error {
	var firstErr error
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, n := range s.healthyNodes(ctx) {
		wg.Add(1)
		go func(addr string) {
			defer wg.Done()
			if err := s.client(addr).RenameRepo(ctx, from, to); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("node %s: %w", addr, err)
				}
				mu.Unlock()
			}
		}(n.Addr)
	}
	wg.Wait()
	return firstErr
}

// DeleteRepo fans a storage-key drop out to every node in the current health
// view. Same contract as RenameRepo: idempotent per node, any refusal aborts
// before the registry drop at the caller.
func (s *ScatteredStore) DeleteRepo(ctx context.Context, repo string) error {
	var firstErr error
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, n := range s.healthyNodes(ctx) {
		wg.Add(1)
		go func(addr string) {
			defer wg.Done()
			if err := s.client(addr).DeleteRepo(ctx, repo); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("node %s: %w", addr, err)
				}
				mu.Unlock()
			}
		}(n.Addr)
	}
	wg.Wait()
	return firstErr
}
