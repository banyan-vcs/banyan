package storage

import (
	"sort"
	"sync"

	"github.com/banyan-vcs/banyan/internal/model"
)

// packMemoMaxBytes caps which packs may ride the whole-pack decode-and-
// memoize ladder: above it a single object read must stay on per-object
// extraction — parking a multi-hundred-MB pack in gateway memory is exactly
// what the streaming chain exists to avoid.
const packMemoMaxBytes = 32 << 20

// decodedMemoMaxBytes bounds the TOTAL decoded-pack memory — without it, a
// repo of many just-under-the-cap packs memoizes its way past any budget.
const decodedMemoMaxBytes = 256 << 20

// packKey identifies one pack within a repo (content-addressed and immutable).
type packKey struct {
	repo string
	pack model.OID
}

// packCache owns the decoded-pack byte LRU, the metadata-only packOrder map
// (ExactPackHit / PackSupersetHit input), and the immutable pack byte-size
// cache.
type packCache struct {
	mu      sync.Mutex
	decoded *byteLRU[packKey, *DecodedPack]
	order   map[string]map[model.OID][]model.OID
	sizes   map[packKey]int64
}

func newPackCache() *packCache {
	return &packCache{
		decoded: newByteLRU[packKey, *DecodedPack](true),
		order:   map[string]map[model.OID][]model.OID{},
		sizes:   map[packKey]int64{},
	}
}

func decodedPackBytes(dp *DecodedPack) int64 {
	var n int64
	for _, b := range dp.Blobs {
		n += int64(len(b))
	}
	for _, b := range dp.Trees {
		n += int64(len(b))
	}
	for _, b := range dp.Commits {
		n += int64(len(b))
	}
	for _, b := range dp.Tags {
		n += int64(len(b))
	}
	return n
}

func (c *packCache) getDecoded(repo string, packOID model.OID) *DecodedPack {
	c.mu.Lock()
	defer c.mu.Unlock()
	dp, ok := c.decoded.Get(packKey{repo: repo, pack: packOID})
	if !ok {
		return nil
	}
	return dp
}

func (c *packCache) putDecoded(repo string, packOID model.OID, dp *DecodedPack, maxBytes int64) {
	sz := decodedPackBytes(dp)
	k := packKey{repo: repo, pack: packOID}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.decoded.Put(k, dp, sz, maxBytes, nil)
	// packOrder feeds ExactPackHit and is metadata-only (OID list): it stays
	// regardless of eviction — the pack itself doesn't move.
	if c.order[repo] == nil {
		c.order[repo] = map[model.OID][]model.OID{}
	}
	c.order[repo][packOID] = dp.Order
}

func (c *packCache) forgetDecoded(repo string, packOID model.OID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.decoded.Delete(packKey{repo: repo, pack: packOID})
}

func (c *packCache) recordOrder(repo string, packOID model.OID, order []model.OID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.order[repo] == nil {
		c.order[repo] = map[model.OID][]model.OID{}
	}
	c.order[repo][packOID] = order
}

func (c *packCache) forgetOrder(repo string, packOID model.OID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.order[repo], packOID)
}

func (c *packCache) exactHit(repo string, oids map[model.OID]model.ObjectType) (model.OID, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for packOID, order := range c.order[repo] {
		if len(order) != len(oids) {
			continue
		}
		match := true
		for _, oid := range order {
			if _, ok := oids[oid]; !ok {
				match = false
				break
			}
		}
		if match {
			return packOID, true
		}
	}
	return "", false
}

func (c *packCache) supersetHit(repo string, oids map[model.OID]model.ObjectType) (model.OID, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	type cand struct {
		pack model.OID
		set  map[model.OID]bool
		n    int
	}
	var cands []cand
	for packOID, order := range c.order[repo] {
		if len(order) < len(oids) {
			continue
		}
		set := make(map[model.OID]bool, len(order))
		for _, oid := range order {
			set[oid] = true
		}
		cands = append(cands, cand{packOID, set, len(order)})
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].n < cands[j].n })
	for _, cand := range cands {
		ok := true
		for oid := range oids {
			if !cand.set[oid] {
				ok = false
				break
			}
		}
		if ok {
			return cand.pack, true
		}
	}
	return "", false
}

func (c *packCache) sizeOf(repo string, packOID model.OID) (int64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.sizes[packKey{repo: repo, pack: packOID}]
	return v, ok
}

func (c *packCache) rememberSize(repo string, packOID model.OID, size int64) {
	if size <= 0 {
		return
	}
	c.mu.Lock()
	c.sizes[packKey{repo: repo, pack: packOID}] = size
	c.mu.Unlock()
}

func (c *packCache) forgetSize(repo string, packOID model.OID) {
	c.mu.Lock()
	delete(c.sizes, packKey{repo: repo, pack: packOID})
	c.mu.Unlock()
}
