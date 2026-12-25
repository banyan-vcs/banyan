// chunk_test.go — T240: a push over the chunk threshold lands as its
// chunks (docs/storage/distribution.md §4.2, steps 1 and 2). The gateway
// cuts the spooled pack at entry boundaries; each chunk is placed like a
// pack of its own, every holder writing its idx; the registry names the
// chunks as one group. A declined push takes every chunk back.
package ha

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

func TestHAPushOverTheThresholdLandsAsChunks(t *testing.T) {
	support.NeedGit(t)
	c := startHACluster(t, 3)
	// A few hundred KiB in one push, cut at 64 KiB into blocks of 16 KiB.
	c.objectsTune = func(o *storage.ObjectService) { o.ChunkThreshold, o.ChunkBudget = 64<<10, 16<<10 }
	c.restartGateway("")
	s := c.asServer()
	ctx := context.Background()
	const repo = "t240"
	url := c.gwURL() + "/r/t240.git"
	seed := support.SeedRepo(t, s, repo)

	// onDisk is every node's file count under the repo: the bytes a push
	// could have left.
	onDisk := func() map[string]int {
		out := map[string]int{}
		for id, root := range c.Roots {
			n := 0
			_ = filepath.WalkDir(filepath.Join(root, repo), func(_ string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					n++
				}
				return nil
			})
			out[id] = n
		}
		return out
	}
	// groups is what the registry holds as block groups: each group's
	// chunks by their place in it.
	groups := func() map[model.OID]map[int]meta.PackInfo {
		t.Helper()
		packs, err := c.Meta.ListPacks(ctx, repo)
		require.NoError(t, err)
		out := map[model.OID]map[int]meta.PackInfo{}
		for _, p := range packs {
			if p.GroupOID == "" {
				continue
			}
			if out[p.GroupOID] == nil {
				out[p.GroupOID] = map[int]meta.PackInfo{}
			}
			_, dup := out[p.GroupOID][p.GroupSeq]
			require.False(t, dup, "two chunks claim place %d of %s", p.GroupSeq, p.GroupOID)
			out[p.GroupOID][p.GroupSeq] = p
		}
		for g, chunks := range out {
			for i := 0; i < len(chunks); i++ {
				_, ok := chunks[i]
				require.True(t, ok, "place %d of group %s is missing", i, g)
			}
		}
		return out
	}
	// bigCommit writes n files that share their first kilobyte and differ
	// in half a kilobyte of their own — similar enough for git to delta,
	// with enough of their own to survive it. Nothing is text to git: no
	// line-ending conversion on either side of the comparison below.
	rnd := rand.New(rand.NewSource(240))
	bigCommit := func(name string, n int) {
		t.Helper()
		shared := bytes.Repeat([]byte("shared text, most of a kilobyte of it. "), 30)
		own := make([]byte, 512)
		for i := 0; i < n; i++ {
			rnd.Read(own)
			path := filepath.Join(seed, "data", fmt.Sprintf("%s-%03d.bin", name, i))
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, append(shared, own...), 0o644))
		}
		support.Git(t, seed, "add", "-A")
		support.Git(t, seed, "commit", "-qm", "t240: "+name)
	}
	// clonesAndReads checks the clone-shaped read over the chunks: the
	// clone is whole, and the last file of a commit is byte for byte what
	// was pushed — it sits in the last chunk, on deltas whose bases are in
	// the first.
	clonesAndReads := func(file string) {
		t.Helper()
		fresh := support.CloneRepo(t, s, url)
		support.FsckClean(t, fresh)
		require.True(t, support.HasCommit(t, fresh, support.HeadOf(t, seed)), "the clone carries the pushed head")
		want, err := os.ReadFile(filepath.Join(seed, file))
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(fresh, file))
		require.NoError(t, err)
		assert.Equal(t, want, got, "%s reads back as it was pushed", file)
	}
	call := func(method, path, body string) int {
		t.Helper()
		req, err := http.NewRequest(method, c.gwURL()+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.GW.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		return resp.StatusCode
	}
	support.Write(t, filepath.Join(seed, ".gitattributes"), "* -text\n")

	// (a) The push lands as one group of chunks. Nothing else changed:
	// the seed's pack is where it was, and every chunk has its idx and an
	// object to serve on each of its holders.
	bigCommit("wide", 300)
	support.Git(t, seed, "push", "-q", url, "main")
	held := groups()
	require.Len(t, held, 1, "the push is one block group")
	for _, chunks := range held {
		assert.GreaterOrEqual(t, len(chunks), 8, "a pack this size is several blocks")
		for _, p := range chunks {
			assert.Len(t, p.Nodes, 3, "chunk %s is placed like any pack", p.PackOID)
		}
	}
	everyHolderServesObjects(t, c, repo)
	clonesAndReads("data/wide-299.bin")

	// (b) A rule on the branch: the next push is staged — chunks and all —
	// and refused ref by ref. Every chunk goes back.
	require.Equal(t, http.StatusOK, call(http.MethodPut, "/api/v1/repos/t240/branch-rules/main", `{}`))
	before, packsBefore := onDisk(), c.everyPackHolders(t, repo)
	bigCommit("refused", 200)
	out, err := support.GitTry(seed, "push", url, "main")
	require.Error(t, err, "main is ruled: %s", out)
	require.Contains(t, out, "protected branch")
	assert.Equal(t, before, onDisk(), "a declined push leaves no bytes on any node")
	assert.Equal(t, packsBefore, c.everyPackHolders(t, repo), "and registers no chunk")
	if staged, err := c.Meta.StagedPacks(ctx, repo); err != nil || len(staged) != 0 {
		t.Fatalf("a declined push left chunks staged: %v, %v", staged, err)
	}
	refused := model.OID(support.BlobOf(t, seed, "data/refused-199.bin"))
	if locs, err := c.Meta.LocateObjects(ctx, repo, []model.OID{refused}); err != nil || len(locs) != 0 {
		t.Fatalf("a declined push's object is located: %v, %v", locs, err)
	}

	// (c) The rule gone, the same push lands — as a second group.
	require.Equal(t, http.StatusOK, call(http.MethodDelete, "/api/v1/repos/t240/branch-rules/main", ""))
	support.Git(t, seed, "push", "-q", url, "main")
	held = groups()
	assert.Len(t, held, 2, "one group a push")
	everyHolderServesObjects(t, c, repo)
	clonesAndReads("data/refused-199.bin")
}
