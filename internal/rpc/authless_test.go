package rpc

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// TestSelfServiceWithoutAuth: the endpoints that name the account behind
// the credential, on a server that has no auth service. Nobody stands
// behind any credential there, and the answer is the 501 whoami and login
// give. These read the absent service instead: a panic, which nothing
// recovers — on the wire the connection dropped.
func TestSelfServiceWithoutAuth(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	s := NewServer(ms, objects, model.SHA1) // Auth stays nil: authorization is off
	mux := http.NewServeMux()
	s.Register(mux)

	for _, probe := range [][2]string{
		{http.MethodGet, "/api/v1/auth/tokens"},
		{http.MethodPost, "/api/v1/auth/tokens"},
		{http.MethodDelete, "/api/v1/auth/tokens/abc"},
		{http.MethodGet, "/api/v1/auth/ssh-keys"},
		{http.MethodPost, "/api/v1/auth/ssh-keys"},
			{http.MethodDelete, "/api/v1/auth/ssh-keys?fingerprint=abc"},
			{http.MethodPost, "/api/v1/auth/password"},
			{http.MethodPost, "/api/v1/auth/cli-session"},
		} {
		rec := httptest.NewRecorder()
		require.NotPanics(t, func() { mux.ServeHTTP(rec, httptest.NewRequest(probe[0], probe[1], nil)) }, probe)
		assert.Equal(t, http.StatusNotImplemented, rec.Code, probe)
		assert.Contains(t, rec.Body.String(), "AUTH_DISABLED", probe)
	}
}
