// token_test.go — T221: a cluster whose roles share a token
// (docs/storage/ha.md §9) works end to end, and its two internal surfaces
// answer nobody else. Every client of those surfaces is on the road here:
// the storage nodes' heartbeat, the gateway's meta calls and pack traffic,
// and the reconciler's. A client that dropped the token would be refused at
// the surface it calls, and the step that needs it would fail.
package ha

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
)

func TestHAClusterToken(t *testing.T) {
	support.NeedGit(t)
	const bearer = "Bearer cluster-secret"
	c := startHAClusterWith(t, 4, "", "cluster-secret")

	// The heartbeat registered every node: nothing is placed on a node the
	// health table does not know. Each node beats the moment it starts, but
	// the table can still be filling when the cluster is built (a loaded
	// runner), so the read waits for all four.
	var cs struct {
		Nodes []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"nodes"`
	}
	healthy := func() int {
		resp, err := http.Get(c.gwURL() + "/api/v1/cluster/nodes")
		require.NoError(t, err)
		cs.Nodes = nil
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&cs))
		resp.Body.Close()
		n := 0
		for _, node := range cs.Nodes {
			if node.State == "healthy" {
				n++
			}
		}
		return n
	}
	for deadline := time.Now().Add(10 * time.Second); healthy() < 4; {
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	require.Len(t, cs.Nodes, 4, "every node heartbeated its way into the health table")
	for _, n := range cs.Nodes {
		assert.Equal(t, "healthy", n.State)
	}

	// The gateway's meta calls and its pack traffic both cross the surfaces.
	seed := support.SeedRepo(t, c.asServer(), "tok")
	packs := c.everyPackHolders(t, "tok")
	require.NotEmpty(t, packs, "the push registered its packs")
	for packOID, holders := range packs {
		assert.Len(t, holders, 3, "pack %s holders", packOID)
	}
	support.Write(t, filepath.Join(seed, "lib", "a.txt"), "a-v2\n")
	support.Git(t, seed, "add", "-A")
	support.Git(t, seed, "commit", "-qm", "tok: second")
	support.Git(t, seed, "push", "-q", c.gwURL()+"/r/tok.git", "main")
	g := support.CloneRepo(t, c.asServer(), c.gwURL()+"/r/tok.git")
	assert.Equal(t, "a-v2\n", support.ReadFile(t, filepath.Join(g, "lib", "a.txt")))

	// The reconciler repairs a pack that lost a holder, through a node
	// client it builds itself.
	dead := c.killPackHolder("tok")
	res := c.RefsSrv.Recon.RunOnce(context.Background())
	assert.Greater(t, res.Copied, 0, "the repair copies a pack (UnderReplicated=%d)", res.UnderReplicated)
	for packOID, holders := range c.everyPackHolders(t, "tok") {
		assert.Len(t, holders, 3, "after the pass pack %s holders", packOID)
		assert.NotContains(t, holders, dead)
	}
	g = support.CloneRepo(t, c.asServer(), c.gwURL()+"/r/tok.git")
	assert.Equal(t, "a-v2\n", support.ReadFile(t, filepath.Join(g, "lib", "a.txt")))
	c.restartGateway("") // a gateway built afresh carries the token too
	g = support.CloneRepo(t, c.asServer(), c.gwURL()+"/r/tok.git")
	assert.Equal(t, "a-v2\n", support.ReadFile(t, filepath.Join(g, "lib", "a.txt")))

	// Both surfaces answer the token alone, on a path they have and on one
	// they do not.
	ask := func(url, auth string) int {
		req, err := http.NewRequest(http.MethodGet, url, nil)
		require.NoError(t, err)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, path := range []string{"/internal/health/nodes", "/internal/authz/policy", "/internal/meta/list-repos", "/internal/no-such-endpoint"} {
		for _, auth := range []string{"", "Bearer wrong"} {
			assert.Equal(t, http.StatusUnauthorized, ask(c.RefsURL+path, auth), "refs %s with %q", path, auth)
		}
	}
	assert.Equal(t, http.StatusOK, ask(c.RefsURL+"/internal/health/nodes", bearer), "refs with the token")
	for id, node := range c.Storage {
		if node == nil {
			continue // the node the repair pass retired
		}
		assert.Equal(t, http.StatusUnauthorized, ask(node.URL+"/internal/status", ""), "node %s without the token", id)
		assert.Equal(t, http.StatusUnauthorized, ask(node.URL+"/internal/keys", "Bearer wrong"), "node %s with a wrong token", id)
		assert.Equal(t, http.StatusOK, ask(node.URL+"/internal/status", bearer), "node %s with the token", id)
	}
}
