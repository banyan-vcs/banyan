package refs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// TestTakenRepoNameCrossesTheWire: a gateway learns why the refs service
// refused a write. A repository name that is taken arrives as
// ErrRepoExists, which the API answers with a conflict; as an unclassed
// message it read INTERNAL, a server fault.
func TestTakenRepoNameCrossesTheWire(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	mux := http.NewServeMux()
	NewServer(ms, Options{}).Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	remote := &meta.RemoteMeta{Refs: meta.NewRefsClient(hs.URL)}
	ctx := context.Background()

	require.NoError(t, remote.CreateRepo(ctx, "demo", model.SHA1))
	require.ErrorIs(t, remote.CreateRepo(ctx, "demo", model.SHA1), meta.ErrRepoExists)
	require.NoError(t, remote.CreateRepo(ctx, "other", model.SHA1))
	require.ErrorIs(t, remote.RenameRepo(ctx, "other", "demo"), meta.ErrRepoExists)
}
