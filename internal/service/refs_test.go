package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// refsOf answers ref name → advertised head, the table an API client reads.
func refsOf(t *testing.T, s *Service, repo string) map[string]model.OID {
	t.Helper()
	refs, err := s.ListRefs(context.Background(), repo, "")
	require.NoError(t, err)
	out := map[string]model.OID{}
	for _, r := range refs {
		out[r.Name] = r.Head
	}
	return out
}

// TestUpdateRefCheckedHonoursTheAdvertisedHead: the API ref write compares
// Old with the head the client read. Zero Old on an existing ref and a stale
// Old on a move or a delete answer ErrRefMoved (CONFLICT_REF_CAS with the
// current head); the system write UpdateRef keeps overwriting unconditionally.
func TestUpdateRefCheckedHonoursTheAdvertisedHead(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	h1, _ := commitRoot(t, s, "r", map[string]string{"README": "one"})
	putFiles(t, s, "r", map[string]string{"README": "two"})
	res, err := s.CreateCommit(ctx, CommitRequest{
		Repo: "r", Base: h1, Message: "second",
		Changes: changesFor(map[string]string{"README": "two"}),
	})
	require.NoError(t, err)
	h2 := res.Head
	advertised := refsOf(t, s, "r")
	require.Equal(t, h2, advertised["refs/heads/main"], "main advertises its tip")

	// Create: zero Old on a ref that does not exist yet.
	require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/heads/dev", New: h1}))
	require.Equal(t, h1, refsOf(t, s, "r")["refs/heads/dev"])

	// Create again: the ref exists, so zero Old is a conflict that names the
	// current head.
	err = s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/heads/dev", New: h2})
	require.ErrorIs(t, err, meta.ErrNonFastForward, "still a non-fast-forward for the callers that branch on it")
	var moved *ErrRefMoved
	require.ErrorAs(t, err, &moved)
	require.Equal(t, h1, moved.Current)
	code, data := Translate(err)
	require.Equal(t, "CONFLICT_REF_CAS", code)
	require.Equal(t, map[string]string{"head": string(h1)}, data)

	// Move with the advertised head.
	require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/heads/dev", Old: h1, New: h2}))
	require.Equal(t, h2, refsOf(t, s, "r")["refs/heads/dev"])

	// Move with a stale head.
	err = s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/heads/dev", Old: h1, New: h1})
	var stale *ErrRefMoved
	require.ErrorAs(t, err, &stale)
	require.Equal(t, h2, stale.Current)
	require.Equal(t, h2, refsOf(t, s, "r")["refs/heads/dev"], "the ref did not move")

	// Delete needs the advertised head too; a second delete conflicts.
	require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/heads/dev", Old: h2}))
	_, has := refsOf(t, s, "r")["refs/heads/dev"]
	require.False(t, has)
	err = s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/heads/dev", Old: h2})
	require.ErrorAs(t, err, &stale)

	// A branch that never existed deletes quietly: zero Old, nothing there.
	require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/heads/ghost", Old: "", New: ""}))

	// Auxiliary refs advertise their stored head: the same contract.
	require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/tags/v1", New: h1}))
	err = s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/tags/v1", New: h2})
	require.ErrorAs(t, err, &stale)
	require.Equal(t, h1, stale.Current)
	require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/tags/v1", Old: h1, New: h2}))
	require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/tags/v1", Old: h2}))

	// The system write is untouched: zero Old overwrites an existing ref.
	require.NoError(t, s.UpdateRef(ctx, RefUpdate{Repo: "r", Name: "refs/heads/main", New: h1}))
	require.Equal(t, h1, refsOf(t, s, "r")["refs/heads/main"])
	require.NoError(t, s.UpdateRef(ctx, RefUpdate{Repo: "r", Name: "refs/heads/main"}))
	_, has = refsOf(t, s, "r")["refs/heads/main"]
	require.False(t, has)
}

// TestUpdateRefCheckedWeaves: a branch with subtree activity advertises its
// woven root view, which differs from the head the timeline stores. The
// comparison is against the advertised value and the CAS against the stored
// one, so the advertised head is what the client owes.
func TestUpdateRefCheckedWeaves(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	local, _ := commitRoot(t, s, "w", map[string]string{"README": "root", "lib/a.txt": "a-v1"})

	// A subtree commit below the root: the root view now weaves, so main's
	// advertised head is a synthesized commit, not the stored local one.
	// The subtree commit owes the subtree view's head as its base.
	subHead, _, err := s.Views.SubtreeHead(ctx, "w", model.AnchorPath("/lib"), "main")
	require.NoError(t, err)
	putFiles(t, s, "w", map[string]string{"lib/a.txt": "a-v2"})
	_, err = s.CreateCommit(ctx, CommitRequest{
		Repo: "w", Sub: "/lib", Branch: "main", Base: subHead, Message: "subtree",
		Changes: changesFor(map[string]string{"a.txt": "a-v2"}),
	})
	require.NoError(t, err)

	advertised := refsOf(t, s, "w")["refs/heads/main"]
	stored, err := s.Meta.Timeline(ctx, model.Timeline{Repo: "w", Anchor: model.RootAnchor, Name: "main"})
	require.NoError(t, err)
	require.NotEqual(t, stored.Head, advertised, "the fixture needs a woven root view")
	require.Equal(t, local, stored.Head)

	// The advertised head is accepted.
	require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "w", Name: "refs/heads/main", Old: advertised, New: local}))
	// The stored head is not: a client owes what it was shown.
	err = s.UpdateRefChecked(ctx, RefUpdate{Repo: "w", Name: "refs/heads/main", Old: stored.Head, New: local})
	var moved *ErrRefMoved
	require.ErrorAs(t, err, &moved)
	require.Equal(t, advertised, moved.Current)
}

func TestErrRefMovedIsNonFastForward(t *testing.T) {
	err := error(&ErrRefMoved{Ref: "refs/heads/x", Current: "abc"})
	require.ErrorIs(t, err, meta.ErrNonFastForward)
	require.False(t, errors.Is(err, meta.ErrTimelineUnknown))
}

// TestUpdateRefCheckedNeedsForceForDefault: the API write deletes the
// repository's default branch only with Force. The CLI's own check was all
// that stood there — a request made any other way went through, and a clone
// of the repository answered empty from then on.
func TestUpdateRefCheckedNeedsForceForDefault(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	h1, _ := commitRoot(t, s, "r", map[string]string{"README": "one"})
	require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/heads/dev", New: h1}))

	err := s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/heads/main", Old: h1})
	var force *ErrForceRequired
	require.ErrorAs(t, err, &force)
	require.Equal(t, "r", force.Repo)
	require.Equal(t, "refs/heads/main", force.Ref)
	code, data := Translate(err)
	require.Equal(t, "FORCE_REQUIRED", code)
	require.Equal(t, map[string]string{"repo": "r", "ref": "refs/heads/main"}, data)
	require.Contains(t, refsOf(t, s, "r"), "refs/heads/main", "nothing was deleted")

	// Another branch goes without it.
	require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/heads/dev", Old: h1}))
	_, has := refsOf(t, s, "r")["refs/heads/dev"]
	require.False(t, has)

	// Whichever branch the repository calls its default is the one that
	// needs it; the name main is nothing special.
	require.NoError(t, s.UpdateRef(ctx, RefUpdate{Repo: "r", Name: "refs/heads/dev", New: h1}))
	require.NoError(t, s.Meta.SetDefaultBranch(ctx, "r", "dev"))
	require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/heads/main", Old: h1}))
	_, has = refsOf(t, s, "r")["refs/heads/main"]
	require.False(t, has)
	require.ErrorAs(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/heads/dev", Old: h1}), &force)
	require.Equal(t, "refs/heads/dev", force.Ref)

	// Force deletes it, and the system write needs none.
	require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/heads/dev", Old: h1, Force: true}))
	require.Empty(t, refsOf(t, s, "r"))
	require.NoError(t, s.UpdateRef(ctx, RefUpdate{Repo: "r", Name: "refs/heads/dev", New: h1}))
	require.NoError(t, s.UpdateRef(ctx, RefUpdate{Repo: "r", Name: "refs/heads/dev", Old: h1}))
	require.Empty(t, refsOf(t, s, "r"))
}
