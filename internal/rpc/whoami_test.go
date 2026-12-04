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

// TestWhoamiWithoutAuth: the identity read on a server that has no auth
// service. The CLI asks it for the author of a commit it makes, and on
// such a server nobody is behind any credential; the answer is the 501
// every other auth endpoint gives. It used to be a nil dereference, and
// no plane recovers a handler's panic: the connection dropped, and the
// CLI reported a network error.
func TestWhoamiWithoutAuth(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	s := NewServer(ms, objects, model.SHA1) // Auth stays nil: authorization is off
	mux := http.NewServeMux()
	s.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)

	resp, err := http.Get(hs.URL + "/api/v1/auth/whoami")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusNotImplemented, resp.StatusCode)
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&env))
	assert.Equal(t, "AUTH_DISABLED", env.Error.Code)

	resp, err = http.Post(hs.URL+"/api/v1/auth/whoami", "application/json", nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode, "the method check comes first")
}
