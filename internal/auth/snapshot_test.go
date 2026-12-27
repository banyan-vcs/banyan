package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

// cheapBcrypt makes the test's verifiers quick to build and to check.
func cheapBcrypt(t *testing.T) {
	t.Helper()
	saved := BcryptCost
	BcryptCost = bcrypt.MinCost
	t.Cleanup(func() { BcryptCost = saved })
}

// basic is a request carrying HTTP Basic credentials.
func basic(user, pass string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.SetBasicAuth(user, pass)
	return r
}

// A snapshot of the policy carries every config user's verifier and no
// password (T250): the refs role hands it to the gateways over the cluster's
// internal surface, and what a gateway holds must not be enough to log in
// as anyone. The gateway checks a verifier the way it checks the account
// table, and the rest of the policy rides as it was.
func TestASnapshotCarriesVerifiersNotPasswords(t *testing.T) {
	cheapBcrypt(t)
	p := &StaticPolicy{
		Users:         map[string]string{"alice": "alice-pw", "bob": "bob-pw"},
		Admins:        []string{"alice"},
		SubtreeAccess: map[string][]string{"/lib": {"bob"}},
		Keys:          map[string][]string{"alice": {"ssh-ed25519 AAAA key"}},
	}
	snap, err := p.Snapshot()
	require.NoError(t, err)
	for _, user := range []string{"alice", "bob"} {
		verifier := snap.Users[user]
		assert.True(t, isVerifier(verifier), "%s rides as a bcrypt verifier", user)
		assert.NotContains(t, verifier, user+"-pw")
	}
	assert.Equal(t, p.Admins, snap.Admins)
	assert.Equal(t, p.SubtreeAccess, snap.SubtreeAccess)
	assert.Equal(t, p.Keys, snap.Keys)
	wire, err := json.Marshal(snap)
	require.NoError(t, err)
	assert.NotContains(t, string(wire), "alice-pw")
	assert.NotContains(t, string(wire), "bob-pw")

	// The gateway's side: the right password is admitted — twice, so the
	// verified-credential cache is on the path — and a wrong one is not.
	assert.Equal(t, Identity{User: "alice", Name: "alice"}, snap.Identify(basic("alice", "alice-pw")))
	assert.Equal(t, Identity{User: "alice", Name: "alice"}, snap.Identify(basic("alice", "alice-pw")))
	assert.Equal(t, Identity{}, snap.Identify(basic("alice", "bob-pw")))
	assert.Equal(t, Identity{}, snap.Identify(basic("carol", "alice-pw")))

	// A policy built in-process holds the passwords and compares as before.
	assert.Equal(t, Identity{User: "bob", Name: "bob"}, p.Identify(basic("bob", "bob-pw")))
	assert.Equal(t, Identity{}, p.Identify(basic("bob", "alice-pw")))
}

// A refreshed snapshot keeps what was verified against the one before: the
// gateway re-reads the policy every few seconds, and a verifier per config
// user would otherwise cost a bcrypt per credential per refresh.
func TestARemotePolicyKeepsVerifiedCredentialsAcrossARefresh(t *testing.T) {
	cheapBcrypt(t)
	policy := &StaticPolicy{Users: map[string]string{"alice": "alice-pw"}, Admins: []string{"alice"}}
	snap, err := policy.Snapshot()
	require.NoError(t, err)
	wire, err := json.Marshal(snap)
	require.NoError(t, err)
	var fetches int
	serving := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetches++
		_, _ = w.Write(wire)
	}))
	t.Cleanup(serving.Close)
	p := NewRemotePolicy(serving.URL)

	assert.Equal(t, Identity{User: "alice", Name: "alice"}, p.Identify(basic("alice", "alice-pw")))
	assert.Equal(t, 1, fetches)
	key := credKey("alice", "alice-pw")
	assert.True(t, p.snap.verified.get(key), "the credential was verified against the first snapshot")

	// The sync TTL lapses: the next read fetches again, and what was
	// verified before is still verified after it — with no bcrypt in
	// between to tell.
	p.mu.Lock()
	p.at = time.Now().Add(-2 * policySyncTTL)
	p.mu.Unlock()
	_ = p.snapshot()
	assert.Equal(t, 2, fetches)
	assert.True(t, p.snap.verified.get(key), "still verified against the refreshed snapshot")
}
