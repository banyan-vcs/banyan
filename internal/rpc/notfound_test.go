package rpc

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// TestUnknownAPIPathIsNotFound: a path no operation owns is the envelope's
// NOT_FOUND on every server, not only where nothing else serves "/". The
// root banner banyand registers answered a 200 here, and `banyan api` took
// it for the endpoint's answer.
func TestUnknownAPIPathIsNotFound(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	s := NewServer(ms, objects, model.SHA1)
	mux := http.NewServeMux()
	s.Register(mux)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }) // the banner's stand-in
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)

	for _, probe := range [][2]string{
		{http.MethodGet, "/api/v1/no-such-endpoint"},
		{http.MethodPost, "/api/v1/no-such-endpoint"},
		{http.MethodGet, "/api/v1/auth/no-such-sub"},
		{http.MethodGet, "/api/v1/no-such-endpoint/more"},
	} {
		req, err := http.NewRequest(probe[0], hs.URL+probe[1], nil)
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		var env struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&env))
		resp.Body.Close()
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, probe)
		assert.Equal(t, "NOT_FOUND", env.Error.Code, probe)
	}

	resp, err := http.Get(hs.URL + "/")
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode, "the root itself is not the API's to answer")
}
