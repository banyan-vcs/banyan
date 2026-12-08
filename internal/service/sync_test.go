package service

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// setupDivergedSubtree creates a repo with a root timeline and a /lib subtree
// timeline that have genuinely diverged on disjoint files under /lib so
// SyncSubtree must replay the local commit onto the root's projection.
func setupDivergedSubtree(t *testing.T, s *Service, repo string) (subTL model.Timeline, subHead model.OID) {
	t.Helper()
	ctx := context.Background()
	root1, rootTree1 := commitRoot(t, s, repo, map[string]string{
		"README":    "v1\n",
		"lib/a.txt": "a1\n",
		"lib/b.txt": "b1\n",
	})

	// Materialize /lib at root1 and land one local commit touching a.txt.
	subView, err := s.FetchTrees(ctx, FetchRequest{Repo: repo, Sub: "/lib"})
	require.NoError(t, err)
	putFiles(t, s, repo, map[string]string{"a.txt": "a2\n"})
	subRes, err := s.CreateCommit(ctx, CommitRequest{
		Repo:    repo,
		Sub:     "/lib",
		Base:    subView.Head,
		Message: "sub edit a",
		Changes: changesFor(map[string]string{"a.txt": "a2\n"}),
	})
	require.NoError(t, err)

	// Advance the raw root timeline directly from root1 touching lib/b.txt
	// (simulating a concurrent root push before the subtree synced).
	putFiles(t, s, repo, map[string]string{"lib/b.txt": "b2\n"})
	rootTree2, newTrees, err := s.applyChanges(ctx, repo, rootTree1, changesFor(map[string]string{"lib/b.txt": "b2\n"}))
	require.NoError(t, err)
	c2 := &model.AnchoredCommit{
		Anchor:    model.RootAnchor,
		TreeOID:   rootTree2,
		Parents:   []model.OID{root1},
		Author:    model.Identity{Name: "alice", Email: "alice@local", When: time.Unix(2000, 0)},
		Committer: model.Identity{Name: "alice", Email: "alice@local", When: time.Unix(2000, 0)},
		Message:   "root edit b\n",
	}
	root2 := c2.OID(s.Algo)
	var buf bytes.Buffer
	require.NoError(t, storage.EncodePack(&buf, nil, newTrees, map[model.OID][]byte{root2: c2.Encode()}, nil))
	_, err = s.Objects.IngestPack(ctx, repo, buf.Bytes())
	require.NoError(t, err)
	rootTL := model.Timeline{Repo: repo, Anchor: model.RootAnchor, Name: "main"}
	require.NoError(t, s.Meta.CASHead(ctx, rootTL, root1, root2))

	return model.Timeline{Repo: repo, Anchor: "/lib", Name: "main"}, subRes.Head
}

type syncDurabilityMeta struct {
	meta.MetaStore
	watch        model.Timeline
	failPutPack  bool
	casCalled    bool
	headPersists bool
}

func (m *syncDurabilityMeta) PutPack(ctx context.Context, repo string, packOID model.OID, objects []model.OID, nodes []string) error {
	if m.failPutPack {
		return errors.New("injected storage persistence failure")
	}
	return m.MetaStore.PutPack(ctx, repo, packOID, objects, nodes)
}

func (m *syncDurabilityMeta) CASHead(ctx context.Context, tl model.Timeline, expected, next model.OID) error {
	if tl == m.watch {
		m.casCalled = true
		locs, err := m.MetaStore.LocateObjects(ctx, tl.Repo, []model.OID{next})
		if err == nil {
			_, m.headPersists = locs[next]
		}
	}
	return m.MetaStore.CASHead(ctx, tl, expected, next)
}

// TestSyncSubtreeFlushesBeforeCAS verifies syncOnce flushes synthesized replay
// objects to durable storage BEFORE taking the timeline head CAS, and aborts
// before CAS if persistence fails.
func TestSyncSubtreeFlushesBeforeCAS(t *testing.T) {
	t.Run("head persisted before CAS", func(t *testing.T) {
		s := newService(t)
		subTL, _ := setupDivergedSubtree(t, s, "r-ok")

		hook := &syncDurabilityMeta{MetaStore: s.Meta, watch: subTL}
		s.Meta = hook
		s.Objects.Meta = hook

		res, err := s.SyncSubtree(context.Background(), SyncRequest{Repo: "r-ok", Sub: "/lib"})
		require.NoError(t, err)
		require.Equal(t, "rebased", res.Status)
		require.True(t, hook.casCalled, "expected CASHead on subtree timeline")
		require.True(t, hook.headPersists, "rebased head must be registered in Meta before CASHead")
	})

	t.Run("persistence failure aborts before CAS", func(t *testing.T) {
		s := newService(t)
		subTL, subHead := setupDivergedSubtree(t, s, "r-fail")

		hook := &syncDurabilityMeta{MetaStore: s.Meta, watch: subTL, failPutPack: true}
		s.Meta = hook
		s.Objects.Meta = hook

		_, err := s.SyncSubtree(context.Background(), SyncRequest{Repo: "r-fail", Sub: "/lib"})
		require.Error(t, err, "flush failure must abort SyncSubtree")
		require.False(t, hook.casCalled, "CASHead must not run when FlushSynthBatch fails")
		st, terr := hook.MetaStore.Timeline(context.Background(), subTL)
		require.NoError(t, terr)
		require.Equal(t, subHead, st.Head, "subtree head must remain unchanged on persistence failure")
	})
}
