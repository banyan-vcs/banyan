package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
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

// TestBranchNamesMayHoldSlashes: the root ref write takes a branch name
// with slashes, as the git wire does — a pushed feature/x is a root
// timeline of that name, and the import and the restore paths land such
// branches through this write. Each component keeps git's rules: the JSON
// and gitaly doors have no git client in front to refuse them.
func TestBranchNamesMayHoldSlashes(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	h, _ := commitRoot(t, s, "r", map[string]string{"README": "one"})
	for _, name := range []string{"feature/x", "release/v2", "a/b/c", "ünïcode/分支"} {
		full := "refs/heads/" + name
		require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: full, New: h}), name)
		require.Equal(t, h, refsOf(t, s, "r")[full], "advertised under its full name")
	}
	// Moved and deleted like any other branch, and shared with a directory:
	// the same name at a subtree is the root's.
	require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/heads/feature/x", Old: h}))
	_, has := refsOf(t, s, "r")["refs/heads/feature/x"]
	require.False(t, has)
	require.NoError(t, s.UpdateRef(ctx, RefUpdate{Repo: "r", Name: "refs/tags/release/v2", New: h}), "a tag with a slash was always a ref")

	for name, why := range map[string]string{
		"":        "empty",
		"-x":      "dash",
		"a//b":    "empty path component",
		"/a":      "empty path component",
		"a/":      "empty path component",
		"a/./b":   "component beginning with a dot",
		"a/../b":  "two dots in a row",
		".hidden": "component beginning with a dot",
		"x.lock":  ".lock",
		"x.":      "ends with a dot",
		"a b":     "space",
		"a~b":     "~^:?*[\\",
		"a:b":     "~^:?*[\\",
		"@":       "git's own",
		"a@{b":    "git's own",
		"a\x01b":  "control character",
	} {
		err := s.UpdateRef(ctx, RefUpdate{Repo: "r", Name: "refs/heads/" + name, New: h})
		require.Error(t, err, "%q", name)
		code, _ := Translate(err)
		require.Equal(t, "INVALID_ARG", code, "%q", name)
		assert.Contains(t, err.Error(), why, "%q", name)
	}
	_, has = refsOf(t, s, "r")["refs/heads/a/b/c"]
	require.True(t, has, "a refused name moved nothing")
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

// A directory's branches are on the ref API as they are on the git wire
// (docs/design/subtree-parity.md §5). The listing answers every branch's
// view at the path — it answered HEAD and the default branch alone. The
// write creates and deletes the branches the root does not have, by the head
// the listing advertised; a name the root has is the whole repository's.
func TestASubtreesBranchesAreOnTheRefAPI(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	main, _ := commitRoot(t, s, "r", map[string]string{"README": "one", "lib/a.txt": "a-v1"})
	// The directory commits on main: its view at the path is more than the
	// projection of the root's history.
	putFiles(t, s, "r", map[string]string{"a.txt": "a-v2"})
	libMain, _, _, err := s.viewHead(ctx, "r", "/lib", "main")
	require.NoError(t, err)
	res, err := s.CreateCommit(ctx, CommitRequest{
		Repo: "r", Sub: "/lib", Base: libMain, Message: "in lib",
		Changes: changesFor(map[string]string{"a.txt": "a-v2"}),
	})
	require.NoError(t, err)
	libMain, _, _, err = s.viewHead(ctx, "r", "/lib", "main")
	require.NoError(t, err)
	require.Equal(t, res.Head, libMain)
	libRefs := func() map[string]model.OID {
		refs, err := s.ListRefs(ctx, "r", "/lib")
		require.NoError(t, err)
		out := map[string]model.OID{}
		for _, r := range refs {
			out[r.Name] = r.Head
		}
		return out
	}

	// A branch of the directory's own is created at the head the listing
	// showed, forked from the default branch's root-local head.
	require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Sub: "/lib", Name: "refs/heads/topic", New: libMain}))
	st, err := s.Meta.Timeline(ctx, model.Timeline{Repo: "r", Anchor: "/lib", Name: "topic"})
	require.NoError(t, err)
	require.Equal(t, libMain, st.Head)
	require.Equal(t, main, st.Base, "the base is the default branch's root-local head")
	refs := libRefs()
	require.Equal(t, libMain, refs["HEAD"], "HEAD is the default branch's view")
	require.Equal(t, libMain, refs["refs/heads/main"])
	require.Equal(t, libMain, refs["refs/heads/topic"], "the directory's own branch is listed")

	// A root branch is listed by its view at the path, and is not the
	// directory's to write: created or deleted, the answer is SHARED_BRANCH.
	require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/heads/feature", New: main}))
	projMain, _, _, err := s.viewHead(ctx, "r", "/lib", "feature")
	require.NoError(t, err)
	require.NotEqual(t, libMain, projMain, "the projection alone, none of the directory's commit")
	require.Equal(t, projMain, libRefs()["refs/heads/feature"])
	for _, req := range []RefUpdate{
		{Repo: "r", Sub: "/lib", Name: "refs/heads/feature", New: main},
		{Repo: "r", Sub: "/lib", Name: "refs/heads/feature", Old: projMain},
		{Repo: "r", Sub: "/lib", Name: "refs/heads/main", Old: libMain},
	} {
		var shared *ErrSharedBranch
		require.ErrorAs(t, s.UpdateRefChecked(ctx, req), &shared, "%+v", req)
		require.Equal(t, req.Name, shared.Ref)
	}
	code, data := Translate(&ErrSharedBranch{Repo: "r", Sub: "/lib", Ref: "refs/heads/feature"})
	require.Equal(t, "SHARED_BRANCH", code)
	require.Equal(t, map[string]string{"repo": "r", "sub": "/lib", "ref": "refs/heads/feature"}, data)

	// A name that stands is not created over, with or without a tip named;
	// a move is not this door's; the system write moves it anyway.
	var moved *ErrRefMoved
	require.ErrorAs(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Sub: "/lib", Name: "refs/heads/topic", New: projMain}), &moved)
	require.Equal(t, libMain, moved.Current)
	require.ErrorAs(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Sub: "/lib", Name: "refs/heads/late", Old: main, New: main}), &moved)
	require.Empty(t, moved.Current, "nothing of that name stands")
	require.ErrorAs(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Sub: "/lib", Name: "refs/heads/topic", Old: libMain, New: projMain}), &moved)
	require.NoError(t, s.UpdateRef(ctx, RefUpdate{Repo: "r", Sub: "/lib", Name: "refs/heads/topic", Old: libMain, New: projMain}))
	st, err = s.Meta.Timeline(ctx, model.Timeline{Repo: "r", Anchor: "/lib", Name: "topic"})
	require.NoError(t, err)
	require.Equal(t, projMain, st.Head)

	// Deletion is by the advertised head too: a stale one is refused and
	// the branch stands; the right one takes the timeline with it.
	topic := model.Timeline{Repo: "r", Anchor: "/lib", Name: "topic"}
	require.ErrorAs(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Sub: "/lib", Name: "refs/heads/topic", Old: libMain}), &moved)
	require.Equal(t, projMain, moved.Current)
	require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Sub: "/lib", Name: "refs/heads/topic", Old: projMain}))
	_, err = s.Meta.Timeline(ctx, topic)
	require.ErrorIs(t, err, meta.ErrTimelineUnknown)
	_, listed := libRefs()["refs/heads/topic"]
	require.False(t, listed)

	// A subtree has branches only.
	require.Error(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Sub: "/lib", Name: "refs/tags/v1", New: main}))
	_, err = s.Meta.Timeline(ctx, model.Timeline{Repo: "r", Anchor: "/lib", Name: "refs/tags/v1"})
	require.ErrorIs(t, err, meta.ErrTimelineUnknown)
}
