package rpc

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// emptyList reports whether the array under key is empty — [], null or
// absent.
func emptyList(t *testing.T, resp *http.Response, key string) bool {
	t.Helper()
	defer resp.Body.Close()
	var body map[string]json.RawMessage
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	var list []json.RawMessage
	require.NoError(t, json.Unmarshal(body[key], &list))
	return len(list) == 0
}

// TestRepoDelete: DELETE /api/v1/repos/{repo} removes a repository with
// everything keyed by it. It is management — boss is the stack's admin,
// alice is not — a name that is not there answers 404, and so does a second
// call: the first one did what it says. There was no such operation; a
// repository, once created, stayed.
func TestRepoDelete(t *testing.T) {
	_, _, hs := newAuthStack(t)
	const boss = "boss"

	for _, body := range []map[string]string{{"name": "scratch"}, {"name": "kid", "parent": "scratch"}, {"name": "full"}} {
		code, _, _ := answer(t, apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos", boss, body))
		require.Equal(t, http.StatusOK, code)
	}

	// Not management's: refused, and the repository stays.
	code, name, _ := answer(t, apiAs(t, hs.URL, http.MethodDelete, "/api/v1/repos/scratch", "alice", nil))
	assert.Equal(t, http.StatusForbidden, code)
	assert.Equal(t, "FORBIDDEN", name)
	code, _, _ = answer(t, apiAs(t, hs.URL, http.MethodGet, "/api/v1/repos/scratch/size", boss, nil))
	assert.Equal(t, http.StatusOK, code)

	// A name that is not there.
	code, name, _ = answer(t, apiAs(t, hs.URL, http.MethodDelete, "/api/v1/repos/never-there", boss, nil))
	assert.Equal(t, http.StatusNotFound, code)
	assert.Equal(t, "NOT_FOUND", name)

	code, _, _ = answer(t, apiAs(t, hs.URL, http.MethodDelete, "/api/v1/repos/scratch", boss, nil))
	require.Equal(t, http.StatusOK, code)

	// Gone: its size, and a second call. (The rows it carried are the
	// store's to drop — the conformance battery holds that — and the three
	// families below are read back here.)
	code, name, _ = answer(t, apiAs(t, hs.URL, http.MethodGet, "/api/v1/repos/scratch/size", boss, nil))
	assert.Equal(t, http.StatusNotFound, code)
	assert.Equal(t, "NOT_FOUND", name)
	code, _, _ = answer(t, apiAs(t, hs.URL, http.MethodDelete, "/api/v1/repos/scratch", boss, nil))
	assert.Equal(t, http.StatusNotFound, code)

	// The child it carried is re-homed to the parent's parent: the root.
	resp := apiAs(t, hs.URL, http.MethodGet, "/api/v1/repos/kid/parent", boss, nil)
	var kid struct{ Repo, Parent string }
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&kid))
	resp.Body.Close()
	assert.Equal(t, "", kid.Parent)

	// What a repository carried does not outlive it: one created under the
	// same name inherits nothing.
	for path, body := range map[string]any{
		"/api/v1/repos/full/branch-rules/main": map[string]string{"level": "protected"},
		"/api/v1/repos/full/hooks":             map[string]any{"id": "ci", "events": []string{"pre-receive"}, "url": "https://ci.example/hook"},
		"/api/v1/repos/full/members":           map[string]string{"user": "alice", "rank": "viewer"},
	} {
		code, _, _ = answer(t, apiAs(t, hs.URL, http.MethodPut, path, boss, body))
		require.Equal(t, http.StatusOK, code, path)
	}
	code, _, _ = answer(t, apiAs(t, hs.URL, http.MethodDelete, "/api/v1/repos/full", boss, nil))
	require.Equal(t, http.StatusOK, code)
	code, _, _ = answer(t, apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos", boss, map[string]string{"name": "full"}))
	require.Equal(t, http.StatusOK, code)
	for path, key := range map[string]string{
		"/api/v1/repos/full/branch-rules": "rules",
		"/api/v1/repos/full/hooks":        "hooks",
		"/api/v1/repos/full/members":      "direct",
	} {
		assert.True(t, emptyList(t, apiAs(t, hs.URL, http.MethodGet, path, boss, nil), key), "%s survived the deletion", key)
	}
}
