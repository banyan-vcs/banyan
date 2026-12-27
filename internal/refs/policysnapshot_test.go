package refs

// The policy snapshot the refs service serves (docs/gateway/authorization.md
// §4) carries each config user's verifier, never the password (T250).
import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
)

func TestThePolicySnapshotCarriesNoPassword(t *testing.T) {
	saved := auth.BcryptCost
	auth.BcryptCost = bcrypt.MinCost
	t.Cleanup(func() { auth.BcryptCost = saved })

	srv := NewServer(meta.NewMemoryMetaStore(), Options{})
	srv.Policy = &auth.StaticPolicy{Users: map[string]string{"alice": "alice-pw"}, Admins: []string{"alice"}}
	mux := http.NewServeMux()
	srv.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)

	get := func() string {
		resp, err := http.Get(hs.URL + "/internal/authz/policy")
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		return string(body)
	}
	first := get()
	assert.NotContains(t, first, "alice-pw", "the password stays on refs")
	assert.Contains(t, first, `"alice":"$2`, "the user rides as a bcrypt verifier")
	assert.Contains(t, first, `"Admins":["alice"]`)
	assert.Equal(t, first, get(), "one verifier per user: the snapshot is built once per policy")

	// A gateway logs in against what crossed the wire.
	right := httptest.NewRequest(http.MethodGet, "/", nil)
	right.SetBasicAuth("alice", "alice-pw")
	assert.Equal(t, auth.Identity{User: "alice", Name: "alice"}, auth.NewRemotePolicy(hs.URL).Identify(right))
	wrong := httptest.NewRequest(http.MethodGet, "/", nil)
	wrong.SetBasicAuth("alice", "not-the-password")
	assert.Equal(t, auth.Identity{}, auth.NewRemotePolicy(hs.URL).Identify(wrong))
}
