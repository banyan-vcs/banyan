package storage

import (
	"sort"
	"strings"
	"sync"

	"github.com/banyan-vcs/banyan/internal/model"
)

// ResponsePackCacheMax bounds the clone-shaped response cache (total bytes,
// LRU). Responses whose closure exceeds it skip the cache AND the
// whole-response buffer (gitwire streams them straight to the wire).
const ResponsePackCacheMax = 128 << 20

type closureKey struct {
	repo  string
	sub   string
	wants string // sorted, joined — the pack's complete input
	ofs   bool   // OFS_DELTA vs REF_DELTA encoding
}

// respCache caches verbatim clone-shaped response packs (docs/operations/performance.md
// P2-2, B9): a subtree or woven-root clone's closure never equals a stored
// pack (projection and weave OIDs are synthetic), so ExactPackHit cannot fire.
// With no haves, no shallowing, and no filter the response pack is a pure
// function of the wants; object graphs are immutable so entries never
// invalidate (LRU by bytes only).
type respCache struct {
	mu     sync.Mutex
	lru    *byteLRU[closureKey, []byte]
	hits   int
	stores int
}

func newRespCache() *respCache {
	return &respCache{lru: newByteLRU[closureKey, []byte](true)}
}

// closureKeyOf builds the response-cache key: the wants fully determine the
// pack for the clone shape (sorted so key order is canonical).
func closureKeyOf(repo string, sub model.AnchorPath, wants []model.OID, ofsDelta bool) closureKey {
	sorted := append([]model.OID(nil), wants...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	parts := make([]string, len(sorted))
	for i, oid := range sorted {
		parts[i] = string(oid)
	}
	return closureKey{
		repo:  repo,
		sub:   string(sub),
		ofs:   ofsDelta,
		wants: strings.Join(parts, ","),
	}
}

func (c *respCache) get(key closureKey) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	raw, ok := c.lru.Get(key)
	if !ok {
		return nil, false
	}
	c.hits++
	return raw, true
}

func (c *respCache) store(key closureKey, raw []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, _, dup := c.lru.Peek(key); dup {
		c.lru.Touch(key)
		return
	}
	c.lru.Put(key, raw, int64(len(raw)), ResponsePackCacheMax, nil)
	c.stores++
}

func (c *respCache) stats() (hits, stores, entries int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.stores, c.lru.Len()
}

// CachedResponsePack returns the cached pack for a clone-shaped closure.
func (s *ObjectService) CachedResponsePack(repo string, sub model.AnchorPath, wants []model.OID, ofsDelta bool) ([]byte, bool) {
	return s.resp.get(closureKeyOf(repo, sub, wants, ofsDelta))
}

// StoreResponsePack caches a clone-shaped response pack (LRU by bytes).
func (s *ObjectService) StoreResponsePack(repo string, sub model.AnchorPath, wants []model.OID, ofsDelta bool, raw []byte) {
	s.resp.store(closureKeyOf(repo, sub, wants, ofsDelta), raw)
}

// ResponseCacheStats reports (hits, stores, entries) — observability + tests.
func (s *ObjectService) ResponseCacheStats() (hits, stores, entries int) {
	return s.resp.stats()
}
