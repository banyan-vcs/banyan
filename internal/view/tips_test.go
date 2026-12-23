package view

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// countingMeta counts the calls a view makes to the timeline store: the
// listings (with or without the states) and the reads of one timeline.
type countingMeta struct {
	meta.MetaStore
	listings atomic.Int32
	reads    atomic.Int32
}

func (m *countingMeta) ListAllTimelines(ctx context.Context, repo string) ([]model.Timeline, error) {
	m.listings.Add(1)
	return m.MetaStore.ListAllTimelines(ctx, repo)
}

func (m *countingMeta) ListTimelineTips(ctx context.Context, repo string) ([]model.TimelineTip, error) {
	m.listings.Add(1)
	return m.MetaStore.ListTimelineTips(ctx, repo)
}

func (m *countingMeta) Timeline(ctx context.Context, tl model.Timeline) (model.TimelineState, error) {
	m.reads.Add(1)
	return m.MetaStore.Timeline(ctx, tl)
}

// mark is one reading of the counters; since answers what was counted after it.
type mark struct{ listings, reads int32 }

func (m *countingMeta) now() mark {
	return mark{m.listings.Load(), m.reads.Load()}
}

func (m *countingMeta) since(at mark) (listings, reads int32) {
	return m.listings.Load() - at.listings, m.reads.Load() - at.reads
}

// manyBranches gives repository r n root branches and, under each, three
// directory timelines with a local commit: enough timelines that a read per
// one of them would show in the counters.
func manyBranches(t *testing.T, ms meta.MetaStore, svc *storage.ObjectService, n int) []string {
	t.Helper()
	ctx := context.Background()
	who := func(when int64) model.Identity {
		return model.Identity{Name: "v", Email: "v@x", When: time.Unix(when, 0).UTC()}
	}
	blob := []byte("a file\n")
	blobOID := model.ObjectOID(model.BlobType, blob, model.SHA1)
	leaf := &model.Tree{Entries: []model.TreeEntry{{Name: "f", Mode: "100644", Target: blobOID}}}
	leafRaw, err := leaf.Encode()
	require.NoError(t, err)
	leafOID := model.ObjectOID(model.TreeType, leafRaw, model.SHA1)
	dirs := []string{"a", "b", "c"}
	root := &model.Tree{Entries: []model.TreeEntry{{Name: "README", Mode: "100644", Target: blobOID}}}
	for _, d := range dirs {
		root.Entries = append(root.Entries, model.TreeEntry{Name: d, Mode: "40000", Target: leafOID, IsDir: true})
	}
	rootRaw, err := root.Encode()
	require.NoError(t, err)
	rootOID := model.ObjectOID(model.TreeType, rootRaw, model.SHA1)

	svc.BeginSynthBatch("r")
	defer svc.EndSynthBatch("r")
	svc.PutSynthetic("r", blobOID, model.BlobType, blob)
	svc.PutSynthetic("r", leafOID, model.TreeType, leafRaw)
	svc.PutSynthetic("r", rootOID, model.TreeType, rootRaw)
	var branches []string
	for i := 0; i < n; i++ {
		branch := fmt.Sprintf("b%03d", i)
		branches = append(branches, branch)
		base := int64(1760000000 + i*600)
		rc := &model.AnchoredCommit{TreeOID: rootOID, Author: who(base), Committer: who(base), Message: "root " + branch + "\n"}
		rootC := rc.OID(model.SHA1)
		svc.PutSynthetic("r", rootC, model.CommitType, rc.Encode())
		require.NoError(t, ms.EnsureTimeline(ctx, model.Timeline{Repo: "r", Anchor: model.RootAnchor, Name: branch}, rootC, ""))
		for j, d := range dirs {
			at := base + int64(j)*60
			lc := &model.AnchoredCommit{TreeOID: leafOID, Author: who(at), Committer: who(at), Message: "local " + d + "\n"}
			localC := lc.OID(model.SHA1)
			svc.PutSynthetic("r", localC, model.CommitType, lc.Encode())
			require.NoError(t, ms.EnsureTimeline(ctx,
				model.Timeline{Repo: "r", Anchor: model.AnchorPath("/" + d), Name: branch}, localC, rootC))
		}
	}
	return branches
}

// A view reads every head, base and marker from one listing of the
// repository's timelines. It used to list the timelines and then read each
// one — for every branch of an advertisement: a repository of thousands of
// branches paid thousands of refs round trips per advertisement, three
// times over in one clone (docs/storage/distribution.md §5).
func TestAViewReadsTheTimelinesOnce(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(t.Context(), "r", model.SHA1))
	counted := &countingMeta{MetaStore: ms}
	svc := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "n1", Local: true}}, model.SHA1)
	s := New(counted, svc, model.SHA1)
	branches := manyBranches(t, ms, svc, 12)
	ctx := t.Context()

	tips, err := s.ReadTips(ctx, "r")
	require.NoError(t, err)
	woven, err := s.RootTips(ctx, "r", branches, tips)
	require.NoError(t, err)
	for _, b := range branches {
		require.False(t, woven[b].IsZero(), "branch %s weaves to a tip", b)
	}

	// Warm, every branch at once: the reading is the whole cost.
	at := counted.now()
	tips, err = s.ReadTips(ctx, "r")
	require.NoError(t, err)
	again, err := s.RootTips(ctx, "r", branches, tips)
	require.NoError(t, err)
	assert.Equal(t, woven, again)
	listings, reads := counted.since(at)
	assert.Equal(t, int32(1), listings, "twelve branches, three timelines under each: one listing")
	assert.Zero(t, reads, "no read per timeline")

	// One branch, a directory view, the projection snapshot: the same.
	for name, call := range map[string]func(){
		"RootTip":     func() { tip, _ := s.RootTip(ctx, "r", "b003"); assert.Equal(t, woven["b003"], tip) },
		"SubtreeHead": func() { head, _, _ := s.SubtreeHead(ctx, "r", "/a", "b003"); assert.False(t, head.IsZero()) },
		"SnapshotHeads": func() {
			s.SnapshotHeads(ctx, "r", "b003", tips.Head("r", model.RootAnchor, "b003"), []string{"a", "b", "c"})
		},
	} {
		at = counted.now()
		call()
		listings, reads = counted.since(at)
		assert.Equal(t, int32(1), listings, "%s: one listing", name)
		assert.Zero(t, reads, "%s: no read per timeline", name)
	}

	// The reading is the view's input, and it is honest: an unknown
	// timeline has no head, and a timeline the repository does have does.
	assert.True(t, tips.Head("r", model.RootAnchor, "no-such-branch").IsZero())
	assert.Equal(t, woven["b003"], tips.Head("r", model.AnchorPath("/.woven/"), "b003"))
}
