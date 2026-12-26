// advertisement_reads_test.go — T232: what an advertisement costs in
// metadata calls does not grow with the repository
// (docs/storage/distribution.md §5). The root advertisement used to read the
// root timeline, list every timeline and read each subtree timeline — once
// per branch — and a clone resolved the advertisement three times. It now
// takes one reading of the repository's timelines, with every head in it.
package protocol

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// timelineCalls counts the gateway's timeline calls: the reading with the
// states, the listings without them, and the reads of one timeline.
type timelineCalls struct {
	meta.MetaStore
	readings, listings, reads atomic.Int32
}

func (c *timelineCalls) ListTimelineTips(ctx context.Context, repo string) ([]model.TimelineTip, error) {
	c.readings.Add(1)
	return c.MetaStore.ListTimelineTips(ctx, repo)
}

func (c *timelineCalls) ListAllTimelines(ctx context.Context, repo string) ([]model.Timeline, error) {
	c.listings.Add(1)
	return c.MetaStore.ListAllTimelines(ctx, repo)
}

func (c *timelineCalls) ListTimelines(ctx context.Context, repo string, anchor model.AnchorPath) ([]model.Timeline, error) {
	c.listings.Add(1)
	return c.MetaStore.ListTimelines(ctx, repo, anchor)
}

func (c *timelineCalls) Timeline(ctx context.Context, tl model.Timeline) (model.TimelineState, error) {
	c.reads.Add(1)
	return c.MetaStore.Timeline(ctx, tl)
}

func (c *timelineCalls) reset() {
	c.readings.Store(0)
	c.listings.Store(0)
	c.reads.Store(0)
}

func TestAnAdvertisementReadsTheRepositoryOnce(t *testing.T) {
	support.NeedGit(t)
	var calls *timelineCalls
	s := support.NewServerTuned(t, func(gw *gitwire.Server, _ *storage.ObjectService) {
		calls = &timelineCalls{MetaStore: gw.Meta}
		gw.Meta = calls
		gw.Views.Meta = calls
	})

	// Forty-one branches, and a directory with a timeline of its own — the
	// root view has a fold to make for every one of them.
	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "readme-v1\n")
	support.Write(t, filepath.Join(src, "lib", "nested", "SHARED.txt"), "base\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	for i := 0; i < 40; i++ {
		support.Git(t, src, "branch", fmt.Sprintf("b%02d", i))
	}
	support.Git(t, src, "push", "-q", s.RepoURL("many"), "--all")
	sub := support.CloneRepo(t, s, s.TreeURL("many", "lib/nested"))
	support.AppendLine(t, filepath.Join(sub, "SHARED.txt"), "first\n")
	support.Git(t, sub, "commit", "-qam", "many: first")
	support.Git(t, sub, "push", "-q", "origin", "main")

	// ls-remote: one reading names every branch.
	calls.reset()
	out := support.Git(t, "", "ls-remote", s.RepoURL("many"))
	assert.Equal(t, 41, strings.Count(out, "refs/heads/"), out)
	assert.Equal(t, int32(1), calls.readings.Load(), "one reading of the timelines for the whole advertisement")
	assert.Zero(t, calls.listings.Load(), "no listing without the states")
	assert.Zero(t, calls.reads.Load(), "no read per timeline")

	// A clone resolves the advertisement twice inside upload-pack — the
	// wants against the tips, then the full-clone signature. Both take the
	// request's one reading; the discovery that precedes it takes another.
	calls.reset()
	fresh := support.CloneRepo(t, s, s.RepoURL("many"))
	support.FsckClean(t, fresh)
	assert.Equal(t, "base\nfirst\n", support.ReadFile(t, filepath.Join(fresh, "lib", "nested", "SHARED.txt")))
	assert.Equal(t, int32(2), calls.readings.Load(), "one reading for the discovery, one for the upload-pack")
	assert.Zero(t, calls.listings.Load())
	assert.Zero(t, calls.reads.Load())
}
