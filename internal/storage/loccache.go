package storage

import (
	"container/list"
	"sync"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// locCacheMax bounds one repo's location cache (LRU eviction).
const locCacheMax = 65536

// packReadAmplify is the single-object-read threshold that flips a pack to
// the whole-pack path on the cluster wire.
const packReadAmplify = 8

// locCache owns the per-repo oid → pack placement LRU (docs/operations/performance.md
// P0-1, B1) and the per-pack single-object read amplification watch (P2-1).
type locCache struct {
	mu   sync.Mutex
	loc  map[string]map[model.OID]meta.ObjectLocation
	lru  map[string]*list.List
	elem map[string]map[model.OID]*list.Element

	ampMu   sync.Mutex
	readAmp map[packKey]int
}

func newLocCache() *locCache {
	return &locCache{
		loc:     map[string]map[model.OID]meta.ObjectLocation{},
		lru:     map[string]*list.List{},
		elem:    map[string]map[model.OID]*list.Element{},
		readAmp: map[packKey]int{},
	}
}

func (c *locCache) hit(repo string, oid model.OID) (meta.ObjectLocation, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if m := c.loc[repo]; m != nil {
		if loc, ok := m[oid]; ok {
			if el := c.elem[repo][oid]; el != nil {
				c.lru[repo].MoveToFront(el)
			}
			return loc, true
		}
	}
	return meta.ObjectLocation{}, false
}

func (c *locCache) put(repo string, oid model.OID, loc meta.ObjectLocation) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loc[repo] == nil {
		c.loc[repo] = map[model.OID]meta.ObjectLocation{}
		c.elem[repo] = map[model.OID]*list.Element{}
		c.lru[repo] = list.New()
	}
	if _, exists := c.loc[repo][oid]; !exists {
		c.elem[repo][oid] = c.lru[repo].PushFront(oid)
		if c.lru[repo].Len() > locCacheMax {
			if oldest := c.lru[repo].Back(); oldest != nil {
				evict := oldest.Value.(model.OID)
				c.lru[repo].Remove(oldest)
				delete(c.loc[repo], evict)
				delete(c.elem[repo], evict)
			}
		}
	}
	c.loc[repo][oid] = loc
}

func (c *locCache) invalidate(repo string) {
	c.mu.Lock()
	delete(c.loc, repo)
	delete(c.elem, repo)
	delete(c.lru, repo)
	c.mu.Unlock()
	c.ampMu.Lock()
	for k := range c.readAmp {
		if k.repo == repo {
			delete(c.readAmp, k)
		}
	}
	c.ampMu.Unlock()
}

// ampRead records one single-object read of a pack and reports whether the
// whole-pack path should take over.
func (c *locCache) ampRead(repo string, packOID model.OID) bool {
	k := packKey{repo: repo, pack: packOID}
	c.ampMu.Lock()
	defer c.ampMu.Unlock()
	c.readAmp[k]++
	return c.readAmp[k] >= packReadAmplify
}

func (c *locCache) forgetPackAmp(repo string, packOID model.OID) {
	c.ampMu.Lock()
	delete(c.readAmp, packKey{repo: repo, pack: packOID})
	c.ampMu.Unlock()
}
