package gitwire

// The first push that creates a repository names its author as the owner
// (docs/design/branch-protection.md §6) — unless there is no identity to
// name: the dev plane runs without a policy, the anonymous identity owns
// nothing, and the console-fronted topology vouches as a service.
import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

func TestNoteRepoOwner(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	s := &Server{Meta: ms}
	ctx := context.Background()
	owner := func(repo string) string {
		info, err := ms.GetRepo(ctx, repo)
		require.NoError(t, err)
		return info.Owner
	}
	alice := auth.Identity{User: "alice"}
	for _, repo := range []string{"dev", "anon", "stacked", "viaconsole", "late"} {
		require.NoError(t, ms.CreateRepo(ctx, repo, model.SHA1))
	}

	s.noteRepoOwner(ctx, alice, "dev")
	assert.Equal(t, "", owner("dev"), "the dev plane has no identity to record")

	s.Auth = &auth.StaticPolicy{}
	s.noteRepoOwner(ctx, auth.Identity{}, "anon")
	assert.Equal(t, "", owner("anon"), "the anonymous identity owns nothing")
	s.noteRepoOwner(ctx, alice, "stacked")
	assert.Equal(t, "alice", owner("stacked"))

	console := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(console.Close)
	s.Auth = auth.NewUpstreamPolicy(console.URL, nil)
	s.noteRepoOwner(ctx, alice, "viaconsole")
	assert.Equal(t, "", owner("viaconsole"), "the console keeps ownership in its own snapshot")

	// A repository that is already there keeps its owner; a repository that
	// is not is no error — the push goes on either way.
	s.Auth = &auth.StaticPolicy{}
	s.noteRepoOwner(ctx, auth.Identity{User: "bob"}, "stacked")
	assert.Equal(t, "bob", owner("stacked"), "the record says who came last")
	s.noteRepoOwner(ctx, alice, "nope")
}
