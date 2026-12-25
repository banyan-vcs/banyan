package streaming

// T242 (docs/operations/testing.md): the clone-shaped serve leads with a
// block group's pack (docs/storage/distribution.md §4.2 step 3). A push over
// the chunk threshold lands as chunks; a clone whose closure covers the
// group is served the pack the push came in as — each chunk's own entries,
// the copies left out — with what the closure wants from other packs
// following whole. The ops-plane counter says the splice served, a client
// that indexes strictly takes the pack (no object in it twice), and the
// bytes read back as pushed. A closure that wants little of the group — a
// shallow clone — is left to the streaming encode.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/debug"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/storage"
)

func TestStreamingCloneSplicesAGroup(t *testing.T) {
	support.NeedGit(t)
	// A push of a few hundred KiB is cut at 64 KiB into 16 KiB blocks, and
	// the streaming rungs take over from 32 KiB of packs (a quarter of the
	// 128 KiB budget): the splice runs in a repository small enough to test.
	srv := support.NewServerTuned(t, func(gw *gitwire.Server, objects *storage.ObjectService) {
		objects.ChunkThreshold, objects.ChunkBudget = 64<<10, 16<<10
		gw.FetchMemBudget = 128 << 10
	})
	ops := httptest.NewServer(debug.Handler())
	t.Cleanup(ops.Close)
	counter := func(name string) int64 {
		resp, err := http.Get(ops.URL + "/debug/vars")
		require.NoError(t, err)
		defer resp.Body.Close()
		var vars map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&vars))
		v, ok := vars[name].(float64)
		require.True(t, ok, "counter %s missing: %v", name, vars)
		return int64(v)
	}
	splices, streamed := counter("banyan_fetch_group_splice"), counter("banyan_fetch_streamed")

	src := support.SeedRepo(t, srv, "t242")
	support.Write(t, filepath.Join(src, ".gitattributes"), "* -text\n")
	url := srv.RepoURL("t242")
	// Three commits of files that share their first kilobyte and differ in
	// half a kilobyte of their own: similar enough for git to delta, with
	// enough of their own to survive it, so the pack's deltas cross chunk
	// boundaries. One push, one block group. Nothing is text to git: no
	// line-ending conversion on either side of the comparison below.
	rnd := rand.New(rand.NewSource(242))
	shared := bytes.Repeat([]byte("shared text, most of a kilobyte of it. "), 30)
	for round := 0; round < 3; round++ {
		for i := 0; i < 100; i++ {
			own := make([]byte, 512)
			rnd.Read(own)
			path := filepath.Join(src, "data", fmt.Sprintf("r%d-%03d.bin", round, i))
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, append(shared, own...), 0o644))
		}
		support.Git(t, src, "add", "-A")
		support.Git(t, src, "commit", "-qm", fmt.Sprintf("round %d", round))
	}
	support.Git(t, src, "push", "-q", url, "main")

	// checked clones with the given git arguments and holds the clone to the
	// source: the pushed head is there, every file under data/ is byte for
	// byte what was pushed, and the object store is consistent.
	checked := func(desc string, gitArgs ...string) string {
		t.Helper()
		dst := t.TempDir()
		support.Git(t, dst, append(gitArgs, "clone", url, "r")...)
		fresh := filepath.Join(dst, "r")
		support.FsckClean(t, fresh)
		require.True(t, support.HasCommit(t, fresh, support.HeadOf(t, src)), "%s: the clone carries the pushed head", desc)
		names, err := os.ReadDir(filepath.Join(src, "data"))
		require.NoError(t, err)
		for _, e := range names {
			want, err := os.ReadFile(filepath.Join(src, "data", e.Name()))
			require.NoError(t, err)
			got, err := os.ReadFile(filepath.Join(fresh, "data", e.Name()))
			require.NoError(t, err)
			require.Equal(t, want, got, "%s: data/%s reads back as it was pushed", desc, e.Name())
		}
		return fresh
	}

	// (a) The closure covers the group and the seed's pack: the group's pack
	// leads, the seed's objects follow. A client that indexes strictly —
	// transfer.fsckObjects — takes it: no object is in the response twice.
	checked("strict clone", "-c", "transfer.fsckObjects=true")
	require.Equal(t, splices+1, counter("banyan_fetch_group_splice"), "the clone was served by the splice")

	// (b) A later small push lands beside the group. The closure still
	// leads with the group; the new commit's objects are the extras.
	support.Write(t, filepath.Join(src, "later.txt"), "a small change, pushed on its own\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "later")
	support.Git(t, src, "push", "-q", url, "main")
	fresh := checked("clone after a small push")
	got, err := os.ReadFile(filepath.Join(fresh, "later.txt"))
	require.NoError(t, err)
	require.Equal(t, []byte("a small change, pushed on its own\n"), got)
	require.Equal(t, splices+2, counter("banyan_fetch_group_splice"), "the group spliced with the rest of the closure after it")

	// (c) The v1 wire (protocol.version=0) serves the same way.
	checked("v0-wire clone", "-c", "protocol.version=0")
	require.Equal(t, splices+3, counter("banyan_fetch_group_splice"), "the v0-wire clone spliced the group too")

	// (d) A shallow clone that wants little of the group. The tip keeps ten
	// of the three hundred files and drops the rest, so a depth-1 clone
	// wants ten of the group's blobs: the pack is not worth sending for
	// them, and the streaming encode sends the closure and nothing else.
	keep := map[string]bool{}
	for i := 0; i < 10; i++ {
		keep[fmt.Sprintf("r2-%03d.bin", i)] = true
	}
	entries, err := os.ReadDir(filepath.Join(src, "data"))
	require.NoError(t, err)
	for _, e := range entries {
		if !keep[e.Name()] {
			require.NoError(t, os.Remove(filepath.Join(src, "data", e.Name())))
		}
	}
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "drop most of the files")
	support.Git(t, src, "push", "-q", url, "main")
	shallow := t.TempDir()
	support.Git(t, shallow, "clone", "-q", "--depth", "1", url, "r")
	names, err := os.ReadDir(filepath.Join(shallow, "r", "data"))
	require.NoError(t, err)
	require.Len(t, names, 10, "the shallow clone carries the tip's ten files")
	require.Equal(t, 1, support.CountCommits(t, filepath.Join(shallow, "r")))
	require.Equal(t, splices+3, counter("banyan_fetch_group_splice"), "a shallow clone that wants little of the group does not splice it")
	require.Equal(t, streamed+1, counter("banyan_fetch_streamed"), "a shallow clone takes the streaming encode")
}
