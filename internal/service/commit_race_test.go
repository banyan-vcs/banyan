package service

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// pushMeta lands another write where a commit is between reading the head
// and publishing: the view reads the timelines after the service has read
// the stored head, and before the commit exists. The flag flips before the
// write runs — the write reads the timelines itself.
type pushMeta struct {
	meta.MetaStore
	push  func()
	fired atomic.Bool
}

func (p *pushMeta) ListTimelineTips(ctx context.Context, repo string) ([]model.TimelineTip, error) {
	out, err := p.MetaStore.ListTimelineTips(ctx, repo)
	if p.fired.CompareAndSwap(false, true) {
		p.push()
	}
	return out, err
}

// TestCreateCommitRacesAPush: the publish compares against the head read
// before the tree was built. It took a second reading after building, so a
// commit that raced a push to the same branch landed on top of it — parented
// by the head it saw, with the push off the branch. The commit is the one
// that loses now, and it answers as a moved base.
func TestCreateCommitRacesAPush(t *testing.T) {
	ctx := context.Background()
	change := func(path, content string) []Change {
		return []Change{{Path: path, Blob: model.ObjectOID(model.BlobType, []byte(content), model.SHA1)}}
	}

	t.Run("root", func(t *testing.T) {
		s := newService(t)
		h1, _ := commitRoot(t, s, "r", map[string]string{"a": "1"})

		var pushed model.OID
		s.Views.Meta = &pushMeta{MetaStore: s.Views.Meta, push: func() {
			putFiles(t, s, "r", map[string]string{"a": "2"})
			res, err := s.CreateCommit(ctx, CommitRequest{Repo: "r", Base: h1, Message: "pushed", Changes: change("a", "2")})
			require.NoError(t, err)
			pushed = res.Head
		}}

		putFiles(t, s, "r", map[string]string{"a": "3"})
		_, err := s.CreateCommit(ctx, CommitRequest{Repo: "r", Base: h1, Message: "raced", Changes: change("a", "3")})
		var moved *ErrBaseMoved
		require.ErrorAs(t, err, &moved)
		require.Equal(t, pushed, moved.Current)
		st, err := s.Meta.Timeline(ctx, model.Timeline{Repo: "r", Anchor: model.RootAnchor, Name: "main"})
		require.NoError(t, err)
		require.Equal(t, pushed, st.Head, "the push is the head; the commit that lost did not land over it")
		tip, err := s.Views.RootTip(ctx, "r", "main")
		require.NoError(t, err)
		require.Equal(t, pushed, tip)
	})

	t.Run("subtree", func(t *testing.T) {
		s := newService(t)
		commitRoot(t, s, "w", map[string]string{"README": "root", "lib/a.txt": "a-v1"})
		const sub = model.AnchorPath("/lib")
		commit := func(base model.OID, content, message string) (*CommitResult, error) {
			putFiles(t, s, "w", map[string]string{"lib/a.txt": content})
			return s.CreateCommit(ctx, CommitRequest{
				Repo: "w", Sub: string(sub), Base: base, Message: message,
				Changes: changesFor(map[string]string{"a.txt": content}),
			})
		}

		// The subtree has a local timeline of its own.
		view, _, _, err := s.viewHead(ctx, "w", sub, "main")
		require.NoError(t, err)
		_, err = commit(view, "a-v2", "first local")
		require.NoError(t, err)
		view, _, _, err = s.viewHead(ctx, "w", sub, "main")
		require.NoError(t, err)

		var pushed model.OID
		s.Views.Meta = &pushMeta{MetaStore: s.Views.Meta, push: func() {
			res, err := commit(view, "a-v3", "pushed")
			require.NoError(t, err)
			pushed = res.Head
		}}

		_, err = commit(view, "a-v4", "raced")
		var moved *ErrBaseMoved
		require.ErrorAs(t, err, &moved)
		now, _, _, err := s.viewHead(ctx, "w", sub, "main")
		require.NoError(t, err)
		require.Equal(t, now, moved.Current)
		st, err := s.Meta.Timeline(ctx, model.Timeline{Repo: "w", Anchor: sub, Name: "main"})
		require.NoError(t, err)
		require.Equal(t, pushed, st.Head, "the push is the subtree's head; the commit that lost did not land over it")
	})
}
