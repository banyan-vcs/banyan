package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/model"
)

// The log with a sub walks the directory's view
// (docs/design/subtree-parity.md §5): the revision's head there, the
// commits a clone of the directory shows, and a path relative to the
// directory. Without it the walk is the root's, as before.
func TestTheLogWalksTheDirectorysView(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	c1, _ := commitRoot(t, s, "r", map[string]string{"README": "one", "lib/a.txt": "a-v1"})
	putFiles(t, s, "r", map[string]string{"README": "two", "lib/a.txt": "a-v2"})
	res, err := s.CreateCommit(ctx, CommitRequest{
		Repo: "r", Base: c1, Message: "second",
		Changes: changesFor(map[string]string{"README": "two", "lib/a.txt": "a-v2"}),
	})
	require.NoError(t, err)
	c2 := res.Head
	putFiles(t, s, "r", map[string]string{"a.txt": "a-local"})
	libMain, _, _, err := s.viewHead(ctx, "r", "/lib", "main")
	require.NoError(t, err)
	res, err = s.CreateCommit(ctx, CommitRequest{
		Repo: "r", Sub: "/lib", Base: libMain, Message: "in lib",
		Changes: changesFor(map[string]string{"a.txt": "a-local"}),
	})
	require.NoError(t, err)
	local := res.Head
	subjects := func(entries []LogEntry) []string {
		var out []string
		for _, e := range entries {
			out = append(out, e.Subject)
		}
		return out
	}

	// The root's walk is unchanged.
	entries, _, err := s.Log(ctx, "r", "", "", "", "", 100)
	require.NoError(t, err)
	require.Equal(t, []string{"in lib", "second", "seed"}, subjects(entries))

	// The directory's walk starts at the view's head and follows the
	// projection: the directory's own commit by its own id, then the two
	// root commits as the directory's clone shows them.
	entries, from, err := s.Log(ctx, "r", "/lib", "", "", "", 100)
	require.NoError(t, err)
	require.Equal(t, local, from)
	require.Equal(t, []string{"in lib", "second", "seed"}, subjects(entries))
	require.Equal(t, local, model.OID(entries[0].OID))
	head, err := s.SubtreeRev(ctx, "r", "/lib", "")
	require.NoError(t, err)
	require.Equal(t, local, head)
	// A tag names its commit at the directory as it does at the root.
	require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Name: "refs/tags/v1", New: c2}))
	head, err = s.SubtreeRev(ctx, "r", "/lib", "v1")
	require.NoError(t, err)
	require.Equal(t, c2, head)
	entries, from, err = s.Log(ctx, "r", "/lib", "v1", "", "", 100)
	require.NoError(t, err)
	require.Equal(t, c2, from, "a commit spelled by a tag is walked as itself")
	_, err = s.SubtreeRev(ctx, "r", "nope", "")
	require.Error(t, err, "a sub that is not a path")

	// A path is relative to the directory: the directory has a.txt and
	// nothing else, and every commit of its view touched a.txt.
	entries, _, err = s.Log(ctx, "r", "/lib", "", "", "a.txt", 100)
	require.NoError(t, err)
	require.Equal(t, 3, len(entries))
	entries, _, err = s.Log(ctx, "r", "/lib", "", "", "/a.txt", 100)
	require.NoError(t, err)
	require.Equal(t, 3, len(entries), "the anchor form is the same path")
	entries, _, err = s.Log(ctx, "r", "/lib", "", "", "README", 100)
	require.NoError(t, err)
	require.Empty(t, entries)
	// At the root the same path is the file under lib/.
	entries, _, err = s.Log(ctx, "r", "", "", "", "/lib/a.txt", 100)
	require.NoError(t, err)
	require.Equal(t, 3, len(entries))

	// A branch of the directory's own is walked from its own head.
	require.NoError(t, s.UpdateRefChecked(ctx, RefUpdate{Repo: "r", Sub: "/lib", Name: "refs/heads/topic", New: c2}))
	entries, from, err = s.Log(ctx, "r", "/lib", "topic", "", "", 100)
	require.NoError(t, err)
	require.Equal(t, c2, from)
	entries, _, err = s.Log(ctx, "r", "/lib", "never", "", "", 100)
	require.NoError(t, err)
	require.Empty(t, entries, "nothing of that name stands anywhere")
}
