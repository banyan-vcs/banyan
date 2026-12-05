package rpc

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// answer reads one response as its status and its error envelope.
func answer(t *testing.T, resp *http.Response) (int, string, string) {
	t.Helper()
	defer resp.Body.Close()
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&env))
	return resp.StatusCode, env.Error.Code, env.Error.Message
}

// TestCallersErrorsAreNotInternal: input the caller got wrong is theirs —
// 400 or 404 with a code to branch on. Both were 500 until T145: a hook
// the stores refuse came back as INTERNAL (their refusals are plain text
// no table translates), and so did the hash of a token never issued.
func TestCallersErrorsAreNotInternal(t *testing.T) {
	_, _, hs := newAuthStack(t)
	// The hooks registry is management: boss is the stack's admin.
	const boss = "boss"

	resp := apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos", boss, map[string]string{"name": "demo"})
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	code, name, msg := answer(t, apiAs(t, hs.URL, http.MethodPut, "/api/v1/repos/demo/hooks", boss, map[string]any{}))
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Equal(t, "INVALID_ARG", name)
	assert.Equal(t, "hook id must be a non-empty single token", msg)

	code, name, msg = answer(t, apiAs(t, hs.URL, http.MethodDelete, "/api/v1/auth/tokens/never-issued", boss, nil))
	assert.Equal(t, http.StatusNotFound, code)
	assert.Equal(t, "NOT_FOUND", name)
	assert.Equal(t, "token unknown: never-issued", msg)

	// A hook that passes is stored as before.
	code, _, _ = answer(t, apiAs(t, hs.URL, http.MethodPut, "/api/v1/repos/demo/hooks", boss,
		map[string]any{"id": "ci", "events": []string{"pre-receive"}, "url": "https://ci.example/hook"}))
	assert.Equal(t, http.StatusOK, code)
}

// TestRepoNameTakenIsAConflict: a repository under a name that is taken,
// and a rename onto one, are the caller's conflict. Both answered INTERNAL
// until the sweep counted what a second creation reads.
func TestRepoNameTakenIsAConflict(t *testing.T) {
	_, _, hs := newAuthStack(t)
	const boss = "boss"

	code, _, _ := answer(t, apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos", boss, map[string]string{"name": "demo"}))
	require.Equal(t, http.StatusOK, code)

	code, name, msg := answer(t, apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos", boss, map[string]string{"name": "demo"}))
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "CONFLICT_REPO_NAME", name)
	assert.Equal(t, "repo already exists: demo", msg)

	code, _, _ = answer(t, apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos", boss, map[string]string{"name": "other"}))
	require.Equal(t, http.StatusOK, code)
	code, name, msg = answer(t, apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos/other/rename", boss, map[string]string{"to": "demo"}))
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "CONFLICT_REPO_NAME", name)
	assert.Equal(t, "repo already exists: demo", msg)
}
