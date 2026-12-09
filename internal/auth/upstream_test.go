package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testSnapshot() *UpstreamSnapshot {
	return &UpstreamSnapshot{
		Version: 2,
		Admins:  []string{"root"},
		Users:   []string{"root", "alice", "bob"},
		Repos: map[string]UpstreamRepo{
			"p_x": {
				Anchors: map[string]UpstreamAnchor{
					"":             {Members: map[string]string{"alice": "owner", "bob": "developer"}},
					"services/api": {Members: map[string]string{"carol": "maintainer"}},
				},
			},
			"p_pub": {
				Public: true,
				Anchors: map[string]UpstreamAnchor{
					"": {Members: map[string]string{}},
				},
			},
		},
	}
}

func newTestUpstream(t *testing.T, snap *UpstreamSnapshot) *UpstreamPolicy {
	t.Helper()
	p := NewUpstreamPolicy("http://unused", []byte("k-test"))
	p.snap = snap
	p.at = time.Now()
	return p
}

func idOf(user string) Identity { return Identity{User: user, Name: user} }

// Identity header roundtrip plus tamper/replay resistance.
func TestSignedIdentity(t *testing.T) {
	secret := []byte("k-test")
	now := time.Now()
	v := SignIdentity(secret, "alice", now)
	user, ok := ParseIdentity(secret, v, now)
	require.True(t, ok)
	require.Equal(t, "alice", user)

	_, ok = ParseIdentity([]byte("wrong"), v, now)
	require.False(t, ok)
	_, ok = ParseIdentity(secret, v+"00", now)
	require.False(t, ok)
	_, ok = ParseIdentity(secret, "alice."+now.Format("150405")+".deadbeef", now)
	require.False(t, ok)
	// Outside the ±30s window: stale and future both fail.
	_, ok = ParseIdentity(secret, SignIdentity(secret, "alice", now.Add(-2*time.Minute)), now)
	require.False(t, ok)
	_, ok = ParseIdentity(secret, SignIdentity(secret, "alice", now.Add(2*time.Minute)), now)
	require.False(t, ok)
}

// The gateway-side aggregation mirrors the console's max-over-prefix-chain.
func TestUpstreamPolicyDecisions(t *testing.T) {
	p := newTestUpstream(t, testSnapshot())

	// Fetch: member yes, stranger no, public anonymous-equivalent yes.
	require.True(t, p.CanFetch(idOf("bob"), "p_x", ""))
	require.True(t, p.CanFetch(idOf("bob"), "p_x", "services/api"))
	require.False(t, p.CanFetch(idOf("stranger"), "p_x", ""))
	require.True(t, p.CanFetch(Identity{}, "p_pub", ""))
	// Carol holds maintainer ONLY at the anchor: root fetch is denied, the
	// anchor itself works (granting at depth is the enforceable direction).
	require.False(t, p.CanFetch(idOf("carol"), "p_x", ""))
	require.True(t, p.CanFetch(idOf("carol"), "p_x", "services/api"))

	// Push: a developer on any branch — main included, its name protects
	// nothing at the policy layer (T170, docs/design/branch-protection.md
	// §7); what a branch's rule says is the gateway's own question. Below
	// developer nothing pushes.
	require.True(t, p.CanPush(idOf("bob"), "p_x", "", "feature"))
	require.True(t, p.CanPush(idOf("bob"), "p_x", "", "main"))
	require.True(t, p.CanPush(idOf("alice"), "p_x", "", "main"))
	require.False(t, p.CanPush(idOf("carol"), "p_x", "", "feature"), "no role at the root")
	require.True(t, p.CanPush(idOf("carol"), "p_x", "services/api", "main"), "maintainer at her anchor")
	// Admin sees and does everything (docs/gateway/authorization.md §3).
	require.True(t, p.CanPush(idOf("root"), "p_x", "", "main"))

	// Personal branches: owner or admin only.
	require.True(t, p.CanPush(idOf("bob"), "p_x", "", "bob/wip"))
	require.False(t, p.CanPush(idOf("alice"), "p_x", "", "bob/wip"))
	require.True(t, p.CanPush(idOf("root"), "p_x", "", "bob/wip"))

	// Unknown repos deny (with a force-refresh attempt against a dead URL:
	// fail closed, fast).
	require.False(t, p.CanFetch(idOf("alice"), "p_missing", ""))

	// VisibleRefs: a personal branch hides from strangers, not its owner.
	refs := []Ref{{Name: "refs/heads/main"}, {Name: "refs/heads/alice/wip"}}
	vis := p.VisibleRefs(idOf("bob"), "p_x", refs)
	require.Len(t, vis, 1)
	vis = p.VisibleRefs(idOf("alice"), "p_x", refs)
	require.Len(t, vis, 2)
}

// Identify reads only the signed header — Basic credentials have no effect
// in this topology.
func TestUpstreamIdentify(t *testing.T) {
	p := newTestUpstream(t, testSnapshot())
	h, _ := http.NewRequest("GET", "/x", nil)
	require.True(t, p.Identify(h).Anonymous())
	h.Header.Set("Authorization", "Basic YWxpY2U6cGFzcw==")
	require.True(t, p.Identify(h).Anonymous())
	h.Header.Set(IdentityHeaderName, SignIdentity(p.Secret, "alice", time.Now()))
	require.Equal(t, "alice", p.Identify(h).User)
}

// The snapshot is the gateway's alone to read (T218): the sync is vouched
// as the gateway with the secret the two share, and a console that holds
// another secret is never read — the policy stays closed.
func TestTheSnapshotIsTheGatewaysAlone(t *testing.T) {
	secret := []byte("k-test")
	var callers []string
	console := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claimed, _, _ := strings.Cut(r.Header.Get(IdentityHeaderName), ".")
		callers = append(callers, claimed)
		if !Vouched(secret, r, GatewayUser) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(testSnapshot())
	}))
	t.Cleanup(console.Close)

	snap := NewUpstreamPolicy(console.URL, secret).snapshot(false)
	require.NotNil(t, snap, "the gateway's own call reads it")
	assert.Equal(t, "developer", snap.Repos["p_x"].Anchors[""].Members["bob"])
	assert.Equal(t, []string{GatewayUser}, callers)

	callers = nil
	assert.Nil(t, NewUpstreamPolicy(console.URL, []byte("k-another")).snapshot(false), "another secret reads nothing")
	assert.Nil(t, NewUpstreamPolicy(console.URL, nil).snapshot(false), "and no secret at all")
	assert.Equal(t, []string{GatewayUser, GatewayUser}, callers, "both tried, signed as the gateway")
}
