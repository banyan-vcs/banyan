package storage

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestByteLRUOrderingAndEviction(t *testing.T) {
	c := newByteLRU[string, int](false)
	var evicted []string
	onEvict := func(k string, _ int) { evicted = append(evicted, k) }

	c.Put("a", 1, 50, 100, onEvict)
	c.Put("b", 2, 50, 100, onEvict)
	assert.Equal(t, 2, c.Len())
	assert.Equal(t, int64(100), c.Bytes())

	// Touch "a" via Get so "b" becomes least recently used.
	v, ok := c.Get("a")
	require.True(t, ok)
	assert.Equal(t, 1, v)

	c.Put("c", 3, 50, 100, onEvict)
	assert.Equal(t, []string{"b"}, evicted)
	assert.Equal(t, 2, c.Len())
	assert.Equal(t, int64(100), c.Bytes())

	// Overwrite updates size accounting and evicts if needed.
	c.Put("a", 10, 90, 100, onEvict)
	assert.Equal(t, []string{"b", "c"}, evicted)
	v, sz, ok := c.Peek("a")
	require.True(t, ok)
	assert.Equal(t, 10, v)
	assert.Equal(t, int64(90), sz)
	assert.Equal(t, int64(90), c.Bytes())

	// Delete decrements bytes cleanly.
	dv, ok := c.Delete("a")
	require.True(t, ok)
	assert.Equal(t, 10, dv)
	assert.Equal(t, 0, c.Len())
	assert.Equal(t, int64(0), c.Bytes())

	// keepOne=true retains an oversized single entry; keepOne=false evicts it.
	c.Put("huge", 99, 200, 100, onEvict)
	assert.Equal(t, 0, c.Len())
	assert.Equal(t, int64(0), c.Bytes())

	keep := newByteLRU[string, int](true)
	keep.Put("huge", 99, 200, 100, nil)
	assert.Equal(t, 1, keep.Len())
	assert.Equal(t, int64(200), keep.Bytes())
}
