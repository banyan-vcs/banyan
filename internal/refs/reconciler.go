package refs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/banyan-vcs/banyan/internal/clusterauth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// Reconciler converges actual pack holders toward each repo's replica target
// (docs/storage/ha.md §8.3). Ordering discipline is the whole correctness argument:
// COPY first, REGISTER the new holder set, DELETE last — any interruption
// leaves at worst an over-replicated pack, never a registered holder without
// data, never a delete below the target.
type Reconciler struct {
	Meta        meta.MetaStore
	Health      *HealthTable
	DefaultR    int
	Concurrency int
	// Addressing resolves repo names to storage keys for node calls
	// (docs/storage/storage.md §6): hashed mode copies/trims under the opaque key while the
	// registry stays name-keyed. Nil = named (identity).
	Addressing *meta.Addressing
	// Token is carried to every storage node the passes call
	// (internal/clusterauth); the nodes ask for it.
	Token clusterauth.Token
	// Local is a warehouse this process holds itself — the all-in-one
	// role (NewLocalSweeper). The sweep asks it and no node over the wire;
	// the passes that copy between nodes have nothing to do there.
	Local NodeAPI

	clientsMu sync.Mutex
	clients   map[string]*storage.NodeClient
}

// NodeAPI is what the fleet sweep asks of a storage node: the warehouse
// surface the storage role serves over HTTP. storage.NodeClient answers it
// from the wire; a process that holds the warehouse answers in-process.
type NodeAPI interface {
	ListKeys(ctx context.Context) ([]string, error)
	ListRepoPacks(ctx context.Context, repo string) ([]storage.NodePackEntry, error)
	DeleteRepo(ctx context.Context, repo string) error
	DeletePack(ctx context.Context, repo string, packOID model.OID) error
	BuildIdx(ctx context.Context, repo string, packOID model.OID) ([]byte, error)
	CleanTmp(ctx context.Context, repo string, minAge time.Duration) (int, int64, error)
}

var _ NodeAPI = (*storage.NodeClient)(nil)

// ReconResult reports one convergence pass (observability + tests).
type ReconResult struct {
	UnderReplicated int `json:"under_replicated"` // packs needing a copy
	Copied          int `json:"copied"`           // packs brought back to target
	Trimmed         int `json:"trimmed"`          // over-replicated packs reduced
	Failed          int `json:"failed"`           // packs that could not converge this pass
}

func NewReconciler(meta meta.MetaStore, health *HealthTable, defaultR, concurrency int) *Reconciler {
	if defaultR <= 0 {
		defaultR = 3
	}
	if concurrency <= 0 {
		concurrency = 4
	}
	return &Reconciler{Meta: meta, Health: health, DefaultR: defaultR, Concurrency: concurrency, clients: map[string]*storage.NodeClient{}}
}

func (r *Reconciler) client(addr string) *storage.NodeClient {
	r.clientsMu.Lock()
	defer r.clientsMu.Unlock()
	if c, ok := r.clients[addr]; ok {
		return c
	}
	c := storage.NewNodeClient("http://" + addr)
	c.Token = r.Token
	r.clients[addr] = c
	return c
}

// node answers what the sweep asks of the node at addr: the warehouse held
// in-process when there is one, the wire otherwise.
func (r *Reconciler) node(addr string) NodeAPI {
	if r.Local != nil {
		return r.Local
	}
	return r.client(addr)
}

// RunOnce scans every repo's packs against the health view and converges.
// Bounded by Concurrency parallel pack copies.
func (r *Reconciler) RunOnce(ctx context.Context) ReconResult {
	res := ReconResult{}
	dead := r.Health.deadSet()
	healthy := r.Health.healthy()

	repos, err := r.Meta.ListRepos(ctx)
	if err != nil {
		log.Printf("reconciler: list repos: %v", err)
		return res
	}

	var wg sync.WaitGroup
	sem := make(chan struct{}, r.Concurrency)
	var mu sync.Mutex // guards res
	for _, repoInfo := range repos {
		repo := repoInfo.ID
		target := r.DefaultR
		if p, err := r.Meta.GetPlacement(ctx, repo); err == nil && p > 0 {
			target = p
		}
		packs, err := r.Meta.ListPacks(ctx, repo)
		if err != nil {
			log.Printf("reconciler %s: list packs: %v", repo, err)
			continue
		}
		for _, p := range packs {
			if r.convergePack(ctx, repo, p, target, dead, healthy, &res, &mu, &wg, sem) {
				// async path counted inside convergePack
			}
		}
	}
	wg.Wait()
	return res
}

// convergePack applies one pack's under/over-replication fix. Returns whether
// work was dispatched (all bookkeeping is under mu).
func (r *Reconciler) convergePack(ctx context.Context, repo string, p meta.PackInfo, target int,
	dead map[string]bool, healthy []meta.NodeInfo, res *ReconResult, mu *sync.Mutex, wg *sync.WaitGroup, sem chan struct{}) bool {

	holders := p.Nodes
	var alive []string
	for _, id := range holders {
		if !dead[id] {
			alive = append(alive, id)
		}
	}

	// Over-replication (e.g., a node rejoined after its packs were
	// re-replicated elsewhere, or R was lowered): trim to target — register
	// first, delete last.
	if len(holders) > target && len(alive) == len(holders) {
		keep := append([]string(nil), holders[:target]...)
		drop := holders[target:]
		if err := r.Meta.SetPackNodes(ctx, repo, p.PackOID, keep); err != nil {
			log.Printf("reconciler %s: trim register %s: %v", repo, p.PackOID, err)
			return false
		}
		for _, id := range drop {
			if addr, ok := r.Health.addrOf(id); ok {
				_ = r.client(addr).DeletePack(ctx, r.nodeKey(ctx, repo), p.PackOID)
			}
		}
		mu.Lock()
		res.Trimmed++
		mu.Unlock()
		return false
	}

	// Under-replication: copy from a live holder to fresh healthy nodes,
	// then swap the registered holder set.
	if len(alive) < target {
		mu.Lock()
		res.UnderReplicated++
		mu.Unlock()
		holding := map[string]bool{}
		for _, id := range holders {
			holding[id] = true
		}
		var targets []meta.NodeInfo
		for _, n := range healthy {
			if !holding[n.ID] {
				targets = append(targets, n)
			}
		}
		need := target - len(alive)
		if need > len(targets) {
			need = len(targets)
		}
		if need == 0 {
			return false // not enough healthy nodes to reach target this pass
		}
		targets = targets[:need]

		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if err := r.copyPack(ctx, repo, p.PackOID, alive, targets); err != nil {
				log.Printf("reconciler %s: copy %s: %v", repo, p.PackOID, err)
				mu.Lock()
				res.Failed++
				mu.Unlock()
				return
			}
			mu.Lock()
			res.Copied++
			mu.Unlock()
		}()
		return true
	}
	return false
}

// nodeKey resolves the storage key for node-facing calls (docs/storage/storage.md §6);
// identity under named addressing, the opaque @hashed path otherwise.
// Resolution failure degrades to the name — the call fails on the node
// instead of blocking the whole convergence pass.
func (r *Reconciler) nodeKey(ctx context.Context, repo string) string {
	key, err := r.Addressing.Key(ctx, repo)
	if err != nil {
		log.Printf("reconciler %s: addressing: %v", repo, err)
		return repo
	}
	return key
}

// SweepOptions tunes one fleet-sweep pass (docs/storage/ha.md §8.7).
type SweepOptions struct {
	// MinAge protects in-flight writes: a byte-land → register span is one
	// sequential call chain measured in milliseconds, and a staged pack
	// spans its push's gates (hooks included) before it lands. Files younger
	// than MinAge are never touched, by the automatic pass or a manual one;
	// the default (an hour) buys orders of magnitude of margin.
	MinAge time.Duration
	// DryRun reports what a pass would reclaim without deleting.
	DryRun bool
}

// SweepResult reports one fleet-sweep pass (observability + tests).
type SweepResult struct {
	KeysDropped  int `json:"keys_dropped"`  // whole storage keys removed (deleted/renamed-away repos)
	PacksDropped int `json:"packs_dropped"` // unregistered or unheld packs removed
	// StagedDropped counts staged packs whose registration was taken back
	// (their files are counted in PacksDropped like any unregistered pack's).
	StagedDropped int `json:"staged_dropped"`
	// IdxBuilt counts idx files written for live copies that had none.
	IdxBuilt int `json:"idx_built"`
	// Failed counts per-node sweep errors (a node listing badly does not
	// stop the rest of the fleet).
	Failed int `json:"failed"`
}

// sweepIdxBuildsPerKey caps how many idx files one node is asked to write
// for one storage key in a pass. Writing an idx is a pass over a pack —
// seconds for a small one, minutes for a large one — and a fleet that
// carries many idx-less copies from before T231 should not have every node
// indexing for hours the moment it upgrades: each pass takes a share.
const sweepIdxBuildsPerKey = 64

func (o *SweepOptions) fill() {
	if o.MinAge <= 0 {
		o.MinAge = time.Hour
	}
}

// SweepOnce reclaims orphan bytes across the fleet (docs/storage/ha.md §8.7) — the GC
// arm the reconciler never had: bytes a registry row no longer vouches for.
// Staged packs first, then two phases per node, registry-driven:
//
//	staged:      a staged pack (docs/storage/distribution.md §5) with no file
//	             younger than the grace on any holder belongs to a push that
//	             is not coming back for it — its rows go first, and the pack
//	             phase collects its files as unregistered. The other order
//	             would leave a committed pack whose bytes are gone. A staged
//	             pack with a young file is left alone by both phases.
//	whole-key:   a storage key no live repo resolves to (a deleted repo —
//	             hashed keeps its immutable key; named keeps its directory —
//	             or a rename laggard) is removed whole. Safe unordered: a
//	             repo row always exists before any byte lands under its key.
//	pack-level:  within a live key, a pack the registry does not know, or
//	             knows but holds ELSEWHERE (a trim whose node delete failed)
//	             is removed. Safety rests on register-follows-land being one
//	             sequential span, backed by the MinAge grace. A live copy
//	             without its idx is given one: the node writes it from the
//	             bytes it holds.
//
// tmp leftovers (.put-* from crashed landings) are cleaned per key under the
// same grace. DryRun reports the same numbers without deleting.
func (r *Reconciler) SweepOnce(ctx context.Context, opt SweepOptions) SweepResult {
	opt.fill()
	res := SweepResult{}
	healthy := r.Health.healthy()
	if len(healthy) == 0 {
		return res
	}

	// Live keys: every repo row (pools included — a pool is a repo) maps to
	// exactly one storage key; hashed keys derive from the immutable
	// StorageID and never collide with a dead name.
	repos, err := r.Meta.ListRepos(ctx)
	if err != nil {
		log.Printf("sweep: list repos: %v", err)
		res.Failed++
		return res
	}
	live := map[string]string{} // storage key → repo name
	for _, info := range repos {
		key, kerr := r.Addressing.Key(ctx, info.ID)
		if kerr != nil {
			// A repository whose key cannot be resolved would read as no
			// live repository's: its whole key a candidate for the phase
			// below. Which key is its own is exactly what the registry did
			// not say. A pass that cannot see the whole registry deletes
			// nothing; the next one judges with the answer in hand.
			log.Printf("sweep %s: addressing: %v", info.ID, kerr)
			res.Failed++
			return res
		}
		live[key] = info.ID
	}

	cutoff := time.Now().Add(-opt.MinAge)
	stagedByRepo := r.sweepStaged(ctx, repos, healthy, cutoff, opt, &res)
	for _, n := range healthy {
		keys, err := r.node(n.Addr).ListKeys(ctx)
		if err != nil {
			log.Printf("sweep %s: list keys: %v", n.ID, err)
			res.Failed++
			continue
		}
		for _, key := range keys {
			repo, isLive := live[key]
			packs, err := r.node(n.Addr).ListRepoPacks(ctx, key)
			if err != nil {
				log.Printf("sweep %s %s: list packs: %v", n.ID, key, err)
				res.Failed++
				continue
			}
			if !isLive {
				// Whole-key orphan — only once nothing inside is young.
				if newestOf(packs).After(cutoff) {
					continue
				}
				if !opt.DryRun {
					if err := r.node(n.Addr).DeleteRepo(ctx, key); err != nil {
						log.Printf("sweep %s %s: drop key: %v", n.ID, key, err)
						res.Failed++
						continue
					}
				}
				res.KeysDropped++
				continue
			}
			registry := map[model.OID]map[string]bool{}
			regPacks, err := r.Meta.ListPacks(ctx, repo)
			if err != nil {
				log.Printf("sweep %s: registry packs: %v", repo, err)
				res.Failed++
				continue
			}
			for _, p := range regPacks {
				holders := map[string]bool{}
				for _, id := range p.Nodes {
					holders[id] = true
				}
				registry[p.PackOID] = holders
			}
			staged := stagedByRepo[repo]
			built := 0 // idx files this node is asked to write under this key
			for _, e := range packs {
				if staged[e.OID] {
					continue // staged and not stale: its push may still land it
				}
				if !time.Unix(e.ModUnix, 0).Before(cutoff) {
					continue // younger than the grace: possibly in flight
				}
				holders, known := registry[e.OID]
				if known && holders[n.ID] {
					// Live here. A copy without its idx is repaired in place:
					// the node writes one from the bytes it holds. A young
					// pack was skipped above — a node still indexing its
					// landing must not be asked to index it twice.
					if e.HasIdx || built >= sweepIdxBuildsPerKey {
						continue
					}
					if !opt.DryRun {
						if _, berr := r.node(n.Addr).BuildIdx(ctx, key, e.OID); berr != nil {
							log.Printf("sweep %s %s %s: build idx: %v", n.ID, key, e.OID, berr)
							res.Failed++
							continue
						}
					}
					built++
					res.IdxBuilt++
					continue
				}
				if !opt.DryRun {
					if err := r.node(n.Addr).DeletePack(ctx, key, e.OID); err != nil {
						log.Printf("sweep %s %s %s: drop pack: %v", n.ID, key, e.OID, err)
						res.Failed++
						continue
					}
				}
				res.PacksDropped++
			}
			if !opt.DryRun {
				_, _, _ = r.node(n.Addr).CleanTmp(ctx, key, opt.MinAge)
			}
		}
	}
	return res
}

// newestOf returns the newest mtime among entries (zero time when empty).
func newestOf(packs []storage.NodePackEntry) time.Time {
	var t time.Time
	for _, e := range packs {
		if mt := time.Unix(e.ModUnix, 0); mt.After(t) {
			t = mt
		}
	}
	return t
}

// sweepStaged takes back the registration of the staged packs no push is
// coming back for: every holder's file gone or past the grace
// (docs/storage/distribution.md §5). A push that dies between staging and
// landing leaves rows that locate objects no ref names, and nothing else
// removes them. Returns the staged packs that stay, by repo, for the pack
// phase to leave alone.
func (r *Reconciler) sweepStaged(ctx context.Context, repos []meta.RepoInfo, healthy []meta.NodeInfo,
	cutoff time.Time, opt SweepOptions, res *SweepResult) map[string]map[model.OID]bool {
	nodes := map[string]meta.NodeInfo{}
	for _, n := range healthy {
		nodes[n.ID] = n
	}
	stay := map[string]map[model.OID]bool{}
	for _, info := range repos {
		staged, err := r.Meta.StagedPacks(ctx, info.ID)
		if err != nil {
			log.Printf("sweep %s: staged packs: %v", info.ID, err)
			res.Failed++
			continue
		}
		if len(staged) == 0 {
			continue
		}
		key, kerr := r.Addressing.Key(ctx, info.ID)
		keep := map[model.OID]bool{}
		for _, oid := range staged {
			if kerr != nil {
				keep[oid] = true // the key is not resolved: nothing to judge by
				continue
			}
			stale, serr := r.stagedIsStale(ctx, info.ID, key, oid, nodes, cutoff)
			if serr != nil {
				log.Printf("sweep %s %s: staged pack: %v", info.ID, oid, serr)
				res.Failed++
			}
			if !stale {
				// A holder still has a young file: its push may land it.
				keep[oid] = true
				continue
			}
			if !opt.DryRun {
				if err := r.Meta.DropStagedPack(ctx, info.ID, oid); err != nil {
					if !errors.Is(err, meta.ErrPackNotStaged) {
						log.Printf("sweep %s %s: drop staged pack: %v", info.ID, oid, err)
						res.Failed++
					}
					// Committed meanwhile — a ref may name it — or not
					// taken back: either way the pack phase leaves its
					// files alone.
					keep[oid] = true
					continue
				}
			}
			res.StagedDropped++
		}
		if len(keep) > 0 {
			stay[info.ID] = keep
		}
	}
	return stay
}

// stagedIsStale reports whether no healthy holder of the staged pack has its
// file younger than the cutoff. A holder the fleet cannot ask holds nothing
// as far as it can tell; a holder that answers badly fails the check — the
// pack stays, and the next pass judges it with the listing in hand.
func (r *Reconciler) stagedIsStale(ctx context.Context, repo, key string, oid model.OID,
	nodes map[string]meta.NodeInfo, cutoff time.Time) (bool, error) {
	info, err := r.Meta.GetPack(ctx, repo, oid)
	if errors.Is(err, meta.ErrPackNotFound) {
		return false, nil // taken back since the listing: nothing to judge
	}
	if err != nil {
		return false, err
	}
	for _, id := range info.Nodes {
		n, ok := nodes[id]
		if !ok {
			continue
		}
		packs, err := r.node(n.Addr).ListRepoPacks(ctx, key)
		if err != nil {
			return false, fmt.Errorf("%s: %w", n.ID, err)
		}
		for _, e := range packs {
			if e.OID == oid && time.Unix(e.ModUnix, 0).After(cutoff) {
				return false, nil
			}
		}
	}
	return true, nil
}

// copyPack repairs one pack's replicas without ever holding it: the source
// is verified by a streaming trailer-hash pass, then each target streams
// its own copy straight from the source (the node's landing verifies the
// trailer + OID again on receipt). The source's idx travels along: a copy
// of the bytes alone cannot do what the original does — single-object
// reads need the idx, and a read that lands on a copy without it fails
// there first. A source without an idx is asked to write one first; one
// that cannot leaves it to the targets. Register the new holder set last.
func (r *Reconciler) copyPack(ctx context.Context, repo string, packOID model.OID, aliveSrc []string, targets []meta.NodeInfo) error {
	key := r.nodeKey(ctx, repo)
	var srcAddr string
	for _, id := range aliveSrc {
		if addr, ok := r.Health.addrOf(id); ok {
			srcAddr = addr
			break
		}
	}
	if srcAddr == "" {
		return fmt.Errorf("no readable source among %v", aliveSrc)
	}
	if err := r.client(srcAddr).VerifyPack(ctx, key, packOID); err != nil {
		return fmt.Errorf("verify source: %w", err)
	}
	idx, err := r.client(srcAddr).GetIdx(ctx, key, packOID)
	if err != nil {
		if !errors.Is(err, model.ErrObjectNotFound) {
			return fmt.Errorf("read idx: %w", err)
		}
		// The source has no idx of its own: a copy made before idx travelled,
		// or a node that went down between its two renames. It is asked to
		// write one from the bytes it holds — the source is repaired in
		// place, and every copy made from it afterwards carries the idx.
		idx, err = r.client(srcAddr).BuildIdx(ctx, key, packOID)
		if err != nil {
			if !errors.Is(err, model.ErrObjectNotFound) {
				return fmt.Errorf("build idx at source: %w", err)
			}
			// A node from before the endpoint: the targets write their own.
			log.Printf("reconciler %s: source %s writes no idx; the copies write their own", packOID, srcAddr)
		}
	}
	size, serr := r.client(srcAddr).HeadPack(ctx, key, packOID) // -1: no size check
	if serr != nil {
		size = -1
	}
	open := func() (io.ReadCloser, error) {
		rc, _, err := r.client(srcAddr).OpenPack(ctx, key, packOID)
		return rc, err
	}
	var confirmed []string
	for _, t := range targets {
		if len(idx) == 0 {
			// No idx to send: the target builds its own from the copy it
			// lands. A target from before idx building lands the bytes and
			// answers nothing more: a copy as copies used to be.
			if perr := r.client(t.Addr).PutPackBuild(ctx, key, packOID, size, func() (io.Reader, error) { return open() }); perr != nil {
				log.Printf("reconciler: put %s to %s: %v", packOID, t.ID, perr)
				continue
			}
			confirmed = append(confirmed, t.ID)
			continue
		}
		if err := r.client(t.Addr).PutPackStream(ctx, key, packOID, size, open, nil); err != nil {
			log.Printf("reconciler: put %s to %s: %v", packOID, t.ID, err)
			continue
		}
		if !r.putIdx(ctx, t, key, packOID, idx) {
			continue
		}
		confirmed = append(confirmed, t.ID)
	}
	if len(confirmed) == 0 {
		return fmt.Errorf("no target accepted the copy")
	}
	newHolders := append(append([]string(nil), aliveSrc...), confirmed...)
	return r.Meta.SetPackNodes(ctx, repo, packOID, newHolders)
}

// putIdx lands the copied idx on one target, after its pack. A node that
// predates the idx endpoint (404) keeps the copy as copies used to be:
// bytes without the idx. Any other refusal drops the copy — left
// unregistered for the sweep, so the holder set says only what can be read.
func (r *Reconciler) putIdx(ctx context.Context, t meta.NodeInfo, key string, packOID model.OID, idx []byte) bool {
	err := r.client(t.Addr).PutIdx(ctx, key, packOID, idx)
	if err == nil {
		return true
	}
	var se *storage.StatusError
	if errors.As(err, &se) && se.Code == http.StatusNotFound {
		log.Printf("reconciler: node %s takes no idx beside a pack; its copy of %s cannot serve single-object reads", t.ID, packOID)
		return true
	}
	log.Printf("reconciler: put idx %s to %s: %v", packOID, t.ID, err)
	r.client(t.Addr).DeletePack(ctx, key, packOID)
	return false
}
