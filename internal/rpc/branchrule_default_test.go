package rpc

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// A rule put with nothing said is the design's default rule — the owner
// pushes, nobody deletes, no rewind, one approval — and the answer and the
// store carry the same four settings (docs/design/branch-protection.md §2,
// T246). The defaults have one home: the JSON face writes
// meta.DefaultBranchRule, and the count below is the literal the design
// names, not the constructor's word for it.
func TestARuleWithNothingSaidTakesTheDefaults(t *testing.T) {
	s, ms, hs := ledgerStack(t)
	readWorld(t, s, hs.URL)
	resp := apiAs(t, hs.URL, http.MethodPut, "/api/v1/repos/priv/branch-rules/main", "alice", map[string]any{})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var got meta.BranchRule
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
	resp.Body.Close()

	// What the store kept: the constructor's count and the two settings it
	// fills, with the derived label on the wire.
	want := meta.BranchRule{Repo: "priv", Anchor: model.RootAnchor, Branch: "main", Level: meta.RuleProtected,
		Approvals: meta.DefaultRuleApprovals, DirectPush: meta.RuleOwner, Delete: meta.RuleNone}
	assert.Equal(t, want, got)
	assert.Equal(t, 1, got.Approvals)
	assert.Equal(t, meta.RuleOwner, got.DirectPush)
	assert.Equal(t, meta.RuleNone, got.Delete)
	assert.False(t, got.ForcePush)

	stored, ok, err := ms.BranchRuleOf(context.Background(), "priv", model.RootAnchor, "main")
	require.NoError(t, err)
	assert.True(t, ok, "the rule is on the store")
	assert.Equal(t, want, stored, "the store holds what the answer said")
}
