// replica_parity_test.go — T231: a copy of a pack is the whole pack
// (docs/storage/distribution.md §2). A replica that holds the bytes and not
// the idx cannot do what the original does: a single-object read that lands
// on it fails there. Two paths are pinned with the real git CLI as the
// client. The pack a gateway writes: its idx rides the PUT's header while
// it fits and a body past that — a pack of more than about 28,000 objects
// used to have its whole write refused. The copy the reconciler makes when
// the replica target goes down and back up: it used to be bytes alone.
package ha

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// everyHolderServesObjects walks every pack of repo and every registered
// holder: the pack's idx is on disk under that node, and the node answers a
// single-object read from the two of them.
func everyHolderServesObjects(t *testing.T, c *haCluster, repo string) {
	t.Helper()
	packs := c.everyPackHolders(t, repo)
	require.NotEmpty(t, packs)
	for packOID, holders := range packs {
		for _, id := range holders {
			idx, err := os.ReadFile(strings.TrimSuffix(nodePackPath(c, id, repo, model.OID(packOID)), ".pack") + ".idx")
			require.NoError(t, err, "pack %s on %s has no idx", packOID, id)
			pi, err := storage.DecodeIdx(idx, model.SHA1)
			require.NoError(t, err, "pack %s on %s: idx does not decode", packOID, id)
			require.NotEmpty(t, pi.OIDOrder)
			n := storage.NewNodeClient("http://" + c.addrOf(id))
			_, _, err = n.GetObject(context.Background(), repo, model.OID(packOID), pi.OIDOrder[len(pi.OIDOrder)/2], model.SHA1)
			require.NoError(t, err, "node %s holds pack %s and cannot read one object from it", id, packOID)
		}
	}
}

// wideCommit feeds git fast-import a stream of n blobs under one commit:
// the pack git pushes for it holds n objects and more.
func wideCommit(t *testing.T, dir string, n int) {
	t.Helper()
	var stream bytes.Buffer
	for i := 0; i < n; i++ {
		fmt.Fprintf(&stream, "blob\nmark :%d\ndata 12\nblob %06d\n", i+1, i)
	}
	fmt.Fprintf(&stream, "commit refs/heads/main\nmark :%d\nauthor it <it@banyan.dev> 1760000000 +0000\n"+
		"committer it <it@banyan.dev> 1760000000 +0000\ndata 5\nwide\n", n+1)
	for i := 0; i < n; i++ {
		fmt.Fprintf(&stream, "M 100644 :%d f%06d\n", i+1, i)
	}
	cmd := exec.Command("git", "-C", dir, "-c", "core.autocrlf=false", "fast-import", "--quiet")
	cmd.Stdin = &stream
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "fast-import: %s", out)
}

// --- T231: the replica target goes down and back up; the holders that
// come back are copies, and each reads as the original does ---

func TestHARestoredCopiesReadByObject(t *testing.T) {
	support.NeedGit(t)
	c := startHACluster(t, 4)
	seed := support.SeedRepo(t, c.asServer(), "t231")
	support.Write(t, filepath.Join(seed, "lib", "a.txt"), "a-v2\n")
	support.Git(t, seed, "add", "-A")
	support.Git(t, seed, "commit", "-qm", "t231: second")
	support.Git(t, seed, "push", "-q", c.gwURL()+"/r/t231.git", "main")
	everyHolderServesObjects(t, c, "t231") // what the gateway wrote is whole on every holder

	// Down to two, back to three: the third holder of every pack is a copy.
	c.putPlacement(t, "t231", 2)
	res := c.RefsSrv.Recon.RunOnce(context.Background())
	assert.Greater(t, res.Trimmed, 0)
	c.putPlacement(t, "t231", 3)
	res = c.RefsSrv.Recon.RunOnce(context.Background())
	assert.Greater(t, res.Copied, 0)
	everyHolderServesObjects(t, c, "t231")

	g := support.CloneRepo(t, c.asServer(), c.gwURL()+"/r/t231.git")
	assert.Equal(t, "a-v2\n", support.ReadFile(t, filepath.Join(g, "lib", "a.txt")))
	assert.Equal(t, 2, support.CountCommits(t, g))
}

// --- T231: a pack too big for the header crosses the wire, and its copies
// carry an idx of the same size ---

func TestHABigPackCrossesTheWire(t *testing.T) {
	support.NeedGit(t)
	c := startHACluster(t, 4)
	const files = 40_000
	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	wideCommit(t, src, files)
	support.Git(t, src, "push", "-q", c.gwURL()+"/r/t231b.git", "main")
	everyHolderServesObjects(t, c, "t231b")

	// The same copy path, with an idx over the header's cap.
	c.putPlacement(t, "t231b", 2)
	res := c.RefsSrv.Recon.RunOnce(context.Background())
	assert.Greater(t, res.Trimmed, 0)
	c.putPlacement(t, "t231b", 3)
	res = c.RefsSrv.Recon.RunOnce(context.Background())
	assert.Greater(t, res.Copied, 0)
	everyHolderServesObjects(t, c, "t231b")

	bare := filepath.Join(t.TempDir(), "bare.git")
	support.Git(t, "", "clone", "-q", "--bare", c.gwURL()+"/r/t231b.git", bare)
	assert.Equal(t, files, strings.Count(support.Git(t, bare, "ls-tree", "HEAD"), "\n"))
	assert.Equal(t, "wide", strings.TrimSpace(support.Git(t, bare, "log", "-1", "--format=%s")))
}
