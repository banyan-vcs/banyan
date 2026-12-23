package storage

import (
	"container/list"
	"sync"
	"time"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// locCacheMax bounds one repo's location cache (LRU eviction).
const locCacheMax = 65536

// holdersTTL bounds how long a pack's holder set is answered from memory,
// and holdersMax how many such answers are kept. Holders move without the
// gateway hearing of it — the reconciler copies and trims, a node dies and
// its packs land elsewhere — so the answer is short-lived: it serves the
// read storm that follows one locate, and a read that finds every holder
// it names gone fails once; the next one asks again.
const (
	holdersTTL = 2 * time.Second
	holdersMax = 4096
)

// packReadAmplify is the single-object-read threshold that flips a pack to
// the whole-pack path on the cluster wire.
const packReadAmplify = 8

// locCache owns the per-repo oid → pack placement LRU (docs/operations/performance.md
// P0-1, B1), the per-pack single-object read amplification watch (P2-1) and
// the short-lived answers of a pack's holder set.
type locCache struct {
	mu   sync.Mutex
	loc  map[string]map[model.OID]meta.ObjectLocation
	lru  map[string]*list.List
	elem map[string]map[model.OID]*list.Element

	held map[packKey]holderEntry

	ampMu   sync.Mutex
	readAmp map[packKey]int
}

type holderEntry struct {
	nodes []string
	at    time.Time
}

func newLocCache() *locCache {
	return &locCache{
		loc:     map[string]map[model.OID]meta.ObjectLocation{},
		lru:     map[string]*list.List{},
		elem:    map[string]map[model.OID]*list.Element{},
		held:    map[packKey]holderEntry{},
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
	for k := range c.held {
		if k.repo == repo {
			delete(c.held, k)
		}
	}
	c.mu.Unlock()
	c.ampMu.Lock()
	for k := range c.readAmp {
		if k.repo == repo {
			delete(c.readAmp, k)
		}
	}
	c.ampMu.Unlock()
}

// holders answers a pack's holder set from memory while the answer is
// young. The slice is the cache's own: callers read it and let it go.
func (c *locCache) holders(repo string, packOID model.OID) ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := packKey{repo: repo, pack: packOID}
	e, ok := c.held[k]
	if !ok {
		return nil, false
	}
	if time.Since(e.at) >= holdersTTL {
		delete(c.held, k)
		return nil, false
	}
	return e.nodes, true
}

// putHolders remembers a pack's holder set for the next reads of the same
// pack. A pack with no holder to name is not worth remembering.
func (c *locCache) putHolders(repo string, packOID model.OID, nodes []string) {
	if len(nodes) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.held) >= holdersMax {
		for k, e := range c.held {
			if time.Since(e.at) >= holdersTTL {
				delete(c.held, k)
			}
		}
		if len(c.held) >= holdersMax {
			c.held = map[packKey]holderEntry{}
		}
	}
	c.held[packKey{repo: repo, pack: packOID}] = holderEntry{nodes: append([]string(nil), nodes...), at: time.Now()}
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
