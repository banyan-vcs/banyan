// idx_holder_test.go — T237: every holder of a pack writes the idx for the
// copy it holds (docs/storage/distribution.md §4.2 step 2). The gateway
// sends no idx with a pushed pack; it reads one back to register what the
// pack holds. A copy without its idx reads whole and costs a failed
// single-object read first, every time.
package ha

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

func TestHAEveryHolderWritesItsOwnIdx(t *testing.T) {
	support.NeedGit(t)
	c := startHAClusterWith(t, 3, "", "")
	s := c.asServer()
	seed := support.SeedRepo(t, s, "t45")

	holders := c.everyPackHolders(t, "t45")
	require.NotEmpty(t, holders, "the seed push landed packs")
	for oid, nodes := range holders {
		packOID := model.OID(oid)
		require.NotEmpty(t, nodes)
		for _, h := range nodes {
			idx, err := os.ReadFile(strings.TrimSuffix(nodePackPath(c, h, "t45", packOID), ".pack") + ".idx")
			require.NoError(t, err, "holder %s of %s has no idx", h, packOID)
			require.True(t, storage.IdxNamesPack(idx, model.SHA1, packOID), "holder %s of %s keeps an idx of another pack", h, packOID)
		}
	}

	// The idx the gateway read back named exactly what the packs hold: a
	// clone of the repository is complete and clean.
	head := support.HeadOf(t, seed)
	fresh := support.CloneRepo(t, s, c.gwURL()+"/r/t45.git")
	support.FsckClean(t, fresh)
	require.True(t, support.HasCommit(t, fresh, head))
}
