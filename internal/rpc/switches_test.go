package rpc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// TestRepositorySwitchesAreReadable (T277): GET on a repository's
// force-push switch and replica target answers anyone with a stake in the
// repository — a developer deciding whether a rollback push will land reads
// the first — where the writes stay the administrator's. Someone the
// repository is closed to reads neither.
func TestRepositorySwitchesAreReadable(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(context.Background(), "proj", model.SHA1))
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	s := NewServer(ms, objects, model.SHA1)
	// bob alone may fetch at the root: alice and dana are developers the
	// repository is closed to, and boss administers.
	s.Auth = &auth.StaticPolicy{
		Users:         map[string]string{"alice": "pw", "bob": "pw", "dana": "pw", "boss": "pw"},
		Admins:        []string{"boss"},
		SubtreeAccess: map[string][]string{"/": {"bob"}},
	}
	mux := http.NewServeMux()
	s.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	call := func(method, path, user string, body any) (int, map[string]any) {
		resp := apiAs(t, hs.URL, method, path, user, body)
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	write := map[string]any{"enabled": false, "replicas": 0}

	// The administrator's write stands.
	code, body := call(http.MethodPut, "/api/v1/repos/proj/force-push", "boss", map[string]bool{"enabled": true})
	require.Equal(t, http.StatusOK, code, "%v", body)

	for _, tc := range []struct {
		path string
		want map[string]any
	}{
		{"/api/v1/repos/proj/force-push", map[string]any{"repo": "proj", "enabled": true}},
		{"/api/v1/repos/proj/placement", map[string]any{"repo": "proj", "replicas": float64(0)}},
	} {
		// Read by a developer with a stake, and by the administrator.
		code, body := call(http.MethodGet, tc.path, "bob", nil)
		require.Equal(t, http.StatusOK, code, "%s: %v", tc.path, body)
		assert.Equal(t, tc.want, body, tc.path)
		code, _ = call(http.MethodGet, tc.path, "boss", nil)
		assert.Equal(t, http.StatusOK, code, tc.path)
		// The write stays management.
		code, body = call(http.MethodPut, tc.path, "bob", write)
		assert.Equal(t, http.StatusForbidden, code, "%s by a developer", tc.path)
		assert.Contains(t, fmt.Sprint(body), "management requires admin")
		// Closed to: no stake, no read.
		code, body = call(http.MethodGet, tc.path, "alice", nil)
		assert.Equal(t, http.StatusForbidden, code, "%s read by someone the repository is closed to", tc.path)
		assert.Contains(t, fmt.Sprint(body), "fetch permission required")
	}
	// Nothing moved: the administrator's value is what a reader still sees.
	_, body = call(http.MethodGet, "/api/v1/repos/proj/force-push", "boss", nil)
	assert.Equal(t, true, body["enabled"])
}
