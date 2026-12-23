// A branch whose view cannot be woven fails the ref discovery.
package protocol

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// blindTimelines makes the view engine's timeline reading fail for one
// repository once switched on; the switch is atomic because the server's
// warm-up goroutines read the same field.
type blindTimelines struct {
	meta.MetaStore
	repo string
	on   atomic.Bool
}

func (b *blindTimelines) ListTimelineTips(ctx context.Context, repo string) ([]model.TimelineTip, error) {
	if repo == b.repo && b.on.Load() {
		return nil, errors.New("timeline list unavailable")
	}
	return b.MetaStore.ListTimelineTips(ctx, repo)
}

// A branch whose view cannot be woven fails the ref discovery. Skipping it
// presented a populated repository as empty: ls-remote listed nothing and a
// clone came back with no commits. git's upload-pack dies on a ref it cannot
// read; here the client reads "remote error" instead of an empty list.
func TestUnweavableBranchFailsTheAdvertisement(t *testing.T) {
	support.NeedGit(t)
	var blind *blindTimelines
	s := support.NewServerTuned(t, func(gw *gitwire.Server, _ *storage.ObjectService) {
		blind = &blindTimelines{MetaStore: gw.Meta, repo: "blind"}
		gw.Views.Meta = blind
	})

	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "readme-v1\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", s.RepoURL("blind"), "main")
	assert.Contains(t, support.Git(t, "", "ls-remote", s.RepoURL("blind")), "refs/heads/main")

	blind.on.Store(true)
	out, err := support.GitTry("", "ls-remote", s.RepoURL("blind"))
	require.Error(t, err, "ls-remote must fail rather than list nothing:\n%s", out)
	assert.Contains(t, out, "remote error", out)
}
