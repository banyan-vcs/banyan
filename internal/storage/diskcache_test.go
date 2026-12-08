package storage

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// TestDiskPackCacheLifecycle pins docs/operations/performance.md P2-1: put/get round-trip, LRU
// eviction past the byte cap, and the restart rescan that rebuilds the
// index from the directory contents.
func TestDiskPackCacheLifecycle(t *testing.T) {
	dir := t.TempDir()
	c, err := NewDiskPackCache(dir, 1200) // cap keeps exactly the two 600B packs
	require.NoError(t, err)

	p1 := model.OID("1111111111111111111111111111111111111111")
	p2 := model.OID("2222222222222222222222222222222222222222")
	p3 := model.OID("3333333333333333333333333333333333333333")

	require.NoError(t, c.Put("r", p1, []byte("pack-one")))
	raw, ok := c.Get("r", p1)
	require.True(t, ok, "已写入应可读回")
	assert.Equal(t, []byte("pack-one"), raw)

	// Overwrite under the same key does not double-count.
	require.NoError(t, c.Put("r", p1, []byte("pack-one")))
	entries, bytes := c.Stats()
	assert.Equal(t, 1, entries)
	assert.Equal(t, int64(len("pack-one")), bytes)

	// Two larger packs push p1 (least recently used) past the cap.
	big := make([]byte, 600)
	require.NoError(t, c.Put("r", p2, big))
	require.NoError(t, c.Put("r", p3, big))
	_, ok = c.Get("r", p1)
	assert.False(t, ok, "超限后 LRU 应淘汰最久未用条目")
	_, ok = c.Get("r", p2)
	assert.True(t, ok, "较新条目应保留")

	// Restart: a fresh cache instance rescans the same directory.
	c2, err := NewDiskPackCache(dir, 1<<20)
	require.NoError(t, err)
	raw, ok = c2.Get("r", p2)
	require.True(t, ok, "重启后重扫应恢复缓存条目")
	assert.Equal(t, big, raw)
	raw, ok = c2.Get("r", p3)
	require.True(t, ok)
	assert.Equal(t, big, raw)

	// Path-shaped names are refused (never written, never read).
	bad := model.OID("../escape")
	require.NoError(t, c2.Put("a/b", p1, []byte("x")))
	_, ok = c2.Get("a/b", p1)
	assert.False(t, ok, "路径形仓库名应被拒绝缓存")
	require.NoError(t, c2.Put("r", bad, []byte("x")))
	_, ok = c2.Get("r", bad)
	assert.False(t, ok, "路径形 packOID 应被拒绝缓存")
}

// TestDiskPackCacheHashedAddressing verifies hashed storage keys
// (@hashed/<xx>/<yy>/<digest>) work across Put, Get, Open, BeginPut,
// eviction, and restart rescan, while traversal under @hashed is refused.
func TestDiskPackCacheHashedAddressing(t *testing.T) {
	dir := t.TempDir()
	c, err := NewDiskPackCache(dir, 1200)
	require.NoError(t, err)

	key := meta.HashedRepoPath("0123456789abcdef0123456789abcdef")
	p1 := model.OID("1111111111111111111111111111111111111111")
	p2 := model.OID("2222222222222222222222222222222222222222")
	p3 := model.OID("3333333333333333333333333333333333333333")

	payload1 := make([]byte, 500)
	for i := range payload1 {
		payload1[i] = byte(i)
	}
	require.NoError(t, c.Put(key, p1, payload1))
	got, ok := c.Get(key, p1)
	require.True(t, ok, "hashed key Put/Get must hit")
	assert.Equal(t, payload1, got)

	// Streaming BeginPut + Complete under hashed addressing.
	put, err := c.BeginPut(key, p2)
	require.NoError(t, err, "hashed key BeginPut must succeed")
	payload2 := make([]byte, 500)
	_, err = put.Write(payload2)
	require.NoError(t, err)
	require.NoError(t, put.Complete())

	sz, ok := c.SizeHit(key, p2)
	require.True(t, ok)
	assert.Equal(t, int64(500), sz)

	f, osz, ok := c.Open(key, p2)
	require.True(t, ok)
	assert.Equal(t, int64(500), osz)
	require.NoError(t, f.Close())

	// Eviction removes p1 on disk and keeps p2 + p3.
	payload3 := make([]byte, 500)
	require.NoError(t, c.Put(key, p3, payload3))
	_, ok = c.Get(key, p1)
	assert.False(t, ok, "p1 should be evicted past byte cap")
	_, statErr := os.Stat(filepath.Join(dir, filepath.FromSlash(key), string(p1)+".pack"))
	assert.True(t, os.IsNotExist(statErr), "evicted hashed pack file must be removed from disk")

	// Restart rescan recovers hashed entries.
	c2, err := NewDiskPackCache(dir, 1<<20)
	require.NoError(t, err)
	got, ok = c2.Get(key, p2)
	require.True(t, ok, "restart rescan must recover hashed entries")
	assert.Equal(t, payload2, got)
	got, ok = c2.Get(key, p3)
	require.True(t, ok)
	assert.Equal(t, payload3, got)

	// Traversal disguised under @hashed is still refused.
	for _, badKey := range []string{"@hashed/../escape", "@hashed//a/b", "@hashed/a/"} {
		require.NoError(t, c2.Put(badKey, p1, []byte("x")))
		_, ok = c2.Get(badKey, p1)
		assert.False(t, ok, "malformed hashed key %q must be refused", badKey)
	}
}

// TestDiskPackCacheUniqueTempFiles verifies overlapping BeginPut writers for
// the same pack use independent temp files so one aborting does not destroy
// or corrupt the other's stream.
func TestDiskPackCacheUniqueTempFiles(t *testing.T) {
	c, err := NewDiskPackCache(t.TempDir(), 1<<20)
	require.NoError(t, err)
	oid := model.OID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	p1, err := c.BeginPut("r", oid)
	require.NoError(t, err)
	p2, err := c.BeginPut("r", oid)
	require.NoError(t, err)

	_, err = p1.Write([]byte("aborted-writer-with-extra-trailing-bytes"))
	require.NoError(t, err)
	_, err = p2.Write([]byte("winning-bytes"))
	require.NoError(t, err)

	// First writer aborts; second writer must still complete with intact bytes.
	p1.Abort()
	require.NoError(t, p2.Complete(), "aborting one stream must not break an overlapping writer")

	got, ok := c.Get("r", oid)
	require.True(t, ok)
	assert.Equal(t, []byte("winning-bytes"), got)
}

// TestDiskPackCacheVanishedByteAccounting verifies byte accounting decrements
// when a cached file disappears from disk under Get or Open.
func TestDiskPackCacheVanishedByteAccounting(t *testing.T) {
	dir := t.TempDir()
	c, err := NewDiskPackCache(dir, 1<<20)
	require.NoError(t, err)

	p1 := model.OID("1111111111111111111111111111111111111111")
	p2 := model.OID("2222222222222222222222222222222222222222")
	require.NoError(t, c.Put("r", p1, make([]byte, 400)))
	require.NoError(t, c.Put("r", p2, make([]byte, 600)))

	// Externally delete both files to simulate operator cleanup.
	require.NoError(t, os.Remove(filepath.Join(dir, "r", string(p1)+".pack")))
	require.NoError(t, os.Remove(filepath.Join(dir, "r", string(p2)+".pack")))

	_, ok := c.Get("r", p1)
	assert.False(t, ok)
	entries, bytes := c.Stats()
	assert.Equal(t, 1, entries)
	assert.Equal(t, int64(600), bytes, "Get on vanished file must decrement accounted bytes")

	_, _, ok = c.Open("r", p2)
	assert.False(t, ok)
	entries, bytes = c.Stats()
	assert.Equal(t, 0, entries, "Open on vanished file must drop stale index entry")
	assert.Equal(t, int64(0), bytes, "Open on vanished file must decrement accounted bytes")
}

// The streaming tee (OpenPack's write-through) must not keep a corrupted
// body as a cache entry: a same-length byte flip is invisible to a length
// check — only the trailer checksum catches it, and at EOF the entry is
// dropped. A good body promotes normally (review fix E).
