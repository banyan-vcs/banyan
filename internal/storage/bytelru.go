package storage

import "container/list"

// byteLRU is a non-locking, byte-budgeted LRU cache. Callers own any
// synchronization. When keepOne is true, eviction retains the single most
// recent entry even if it alone exceeds maxBytes (decoded-pack, response-pack,
// and idx caches); when false, entries may evict down to empty (DiskPackCache).
type byteLRU[K comparable, V any] struct {
	keepOne bool
	lru     *list.List // *byteLRUEntry[K, V], front = most recently used
	index   map[K]*list.Element
	bytes   int64
}

type byteLRUEntry[K comparable, V any] struct {
	key  K
	val  V
	size int64
}

func newByteLRU[K comparable, V any](keepOne bool) *byteLRU[K, V] {
	return &byteLRU[K, V]{
		keepOne: keepOne,
		lru:     list.New(),
		index:   map[K]*list.Element{},
	}
}

func (c *byteLRU[K, V]) Get(key K) (V, bool) {
	el, ok := c.index[key]
	if !ok {
		var zero V
		return zero, false
	}
	c.lru.MoveToFront(el)
	return el.Value.(*byteLRUEntry[K, V]).val, true
}

func (c *byteLRU[K, V]) Peek(key K) (V, int64, bool) {
	el, ok := c.index[key]
	if !ok {
		var zero V
		return zero, 0, false
	}
	e := el.Value.(*byteLRUEntry[K, V])
	return e.val, e.size, true
}

func (c *byteLRU[K, V]) Touch(key K) {
	if el, ok := c.index[key]; ok {
		c.lru.MoveToFront(el)
	}
}

// Put inserts or replaces an entry, then evicts down to maxBytes.
func (c *byteLRU[K, V]) Put(key K, val V, size, maxBytes int64, onEvict func(K, V)) {
	c.Add(key, val, size)
	c.Evict(maxBytes, onEvict)
}

// Add inserts or replaces an entry and evicts nothing — for bulk loads
// that apply the budget once, at the end.
func (c *byteLRU[K, V]) Add(key K, val V, size int64) {
	if el, dup := c.index[key]; dup {
		e := el.Value.(*byteLRUEntry[K, V])
		c.bytes += size - e.size
		e.val = val
		e.size = size
		c.lru.MoveToFront(el)
		return
	}
	c.index[key] = c.lru.PushFront(&byteLRUEntry[K, V]{key: key, val: val, size: size})
	c.bytes += size
}

func (c *byteLRU[K, V]) Delete(key K) (V, bool) {
	el, ok := c.index[key]
	if !ok {
		var zero V
		return zero, false
	}
	e := el.Value.(*byteLRUEntry[K, V])
	c.lru.Remove(el)
	delete(c.index, key)
	c.bytes -= e.size
	return e.val, true
}

func (c *byteLRU[K, V]) DeleteFunc(match func(K) bool) {
	for k := range c.index {
		if match(k) {
			c.Delete(k)
		}
	}
}

func (c *byteLRU[K, V]) Evict(maxBytes int64, onEvict func(K, V)) {
	minLen := 0
	if c.keepOne {
		minLen = 1
	}
	for c.bytes > maxBytes && c.lru.Len() > minLen {
		oldest := c.lru.Back()
		if oldest == nil {
			return
		}
		e := oldest.Value.(*byteLRUEntry[K, V])
		c.lru.Remove(oldest)
		delete(c.index, e.key)
		c.bytes -= e.size
		if onEvict != nil {
			onEvict(e.key, e.val)
		}
	}
}

func (c *byteLRU[K, V]) Len() int     { return c.lru.Len() }
func (c *byteLRU[K, V]) Bytes() int64 { return c.bytes }
