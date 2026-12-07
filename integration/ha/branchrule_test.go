// branchrule_test.go — T173: a gateway role holds no store of its own
// (docs/design/branch-protection.md §1, §5). The branch rule set through
// its API lands on the refs service and judges the very next push on its
// git wire, until it is removed the same way.
package ha

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/model"
)

func TestHABranchRulesCrossTheWire(t *testing.T) {
	support.NeedGit(t)
	c := startHACluster(t, 4)
	seed := support.SeedRepo(t, c.asServer(), "harule")
	support.Git(t, seed, "push", "-q", c.gwURL()+"/r/harule.git", "main")

	// ruleCall is the rule face of the gateway's API. The plane has no
	// identity, so there is no rank to gate the write with.
	ruleCall := func(method, path, body string) int {
		t.Helper()
		req, err := http.NewRequest(method, c.gwURL()+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.GW.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		return resp.StatusCode
	}
	const rules = "/api/v1/repos/harule/branch-rules"
	ruled := func() bool {
		_, has, err := c.Meta.BranchRuleOf(context.Background(), "harule", model.RootAnchor, "main")
		require.NoError(t, err)
		return has
	}
	require.Equal(t, http.StatusOK, ruleCall(http.MethodPut, rules+"/main", `{}`), "the gateway takes the rule")
	require.True(t, ruled(), "the rule is kept on the refs service, not on the gateway")

	// The gateway's git wire reads it there at the write. On a plane without
	// identities everybody is a developer, and the default rule admits the
	// owner alone.
	support.Write(t, filepath.Join(seed, "lib", "a.txt"), "a-v2\n")
	support.Git(t, seed, "add", "-A")
	support.Git(t, seed, "commit", "-qm", "harule: under the rule")
	out, err := support.GitTry(seed, "push", c.gwURL()+"/r/harule.git", "main")
	require.Error(t, err, "the direct push must bounce: %s", out)
	require.Contains(t, out, "protected branch: open a merge request")

	// A branch without a rule is as it was.
	support.Git(t, seed, "branch", "topic")
	support.Git(t, seed, "push", "-q", c.gwURL()+"/r/harule.git", "topic")

	// Removed the same way, the next push lands.
	require.Equal(t, http.StatusOK, ruleCall(http.MethodDelete, rules+"/main", ""))
	require.False(t, ruled())
	support.Git(t, seed, "push", "-q", c.gwURL()+"/r/harule.git", "main")
}
