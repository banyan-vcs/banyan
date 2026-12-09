package rpc

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

// A rule that lets nobody push directly is the root's alone (T215): the
// merge request is the way in, and a directory timeline has none. Over the
// API the store's refusal is the ordinary refused argument; the owner's
// line on the same timeline is taken, and the root takes the gate.
func TestADirectoryRuleCannotLetNobodyPush(t *testing.T) {
	s, _, hs := ledgerStack(t)
	readWorld(t, s, hs.URL)
	const directory = "/api/v1/repos/priv/branch-rules/gate?sub=/lib"
	for _, body := range []map[string]any{
		{"direct_push": "none", "approvals": 1},
		{"level": "merge-request-only", "approvals": 1},
	} {
		resp := apiAs(t, hs.URL, http.MethodPut, directory, "alice", body)
		var refused struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&refused); err != nil {
			t.Fatalf("%v: %v", body, err)
		}
		resp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "%v on a directory timeline", body)
		assert.Equal(t, "INVALID_ARG", refused.Error.Code, "%v", body)
		assert.Contains(t, refused.Error.Message, "belongs at the root", "%v", body)
	}
	assert.Equal(t, http.StatusOK, callStatus(t, hs, http.MethodPut, "/api/v1/repos/priv/branch-rules/gate", "alice",
		map[string]any{"direct_push": "none", "approvals": 1}), "the root takes the gate")
	assert.Equal(t, http.StatusOK, callStatus(t, hs, http.MethodPut, directory, "alice",
		map[string]any{"direct_push": "owner"}), "the directory takes the owner's line")
}
