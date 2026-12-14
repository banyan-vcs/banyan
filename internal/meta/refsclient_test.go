package meta

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/clusterauth"
)

// The refs client carries the cluster token on both of its surfaces — the
// meta RPC and the health view (docs/storage/ha.md §9) — and a bare
// refusal, one without an error envelope, comes back as the status it was.
func TestRefsClientCarriesTheToken(t *testing.T) {
	mux := http.NewServeMux()
	MountRPC(mux, NewMemoryMetaStore())
	mux.HandleFunc("/internal/health/nodes", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"nodes":[]}`))
	})
	hs := httptest.NewServer(clusterauth.Token("cluster-secret").Guard(mux))
	t.Cleanup(hs.Close)

	bare := &RemoteMeta{Refs: NewRefsClient(hs.URL)}
	_, err := bare.ListRepos(t.Context())
	require.Error(t, err)
	assert.True(t, answered(err, http.StatusUnauthorized), "a bare refusal crosses as its status: %v", err)
	_, err = bare.Refs.HealthyNodes(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "status 401")

	// Set after the client was built, the way the gateway role sets it.
	bare.Refs.Token = "cluster-secret"
	repos, err := bare.ListRepos(t.Context())
	require.NoError(t, err)
	assert.Empty(t, repos)
	nodes, err := bare.Refs.HealthyNodes(t.Context())
	require.NoError(t, err)
	assert.Empty(t, nodes)
}
