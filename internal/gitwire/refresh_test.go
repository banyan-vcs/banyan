package gitwire

// The console's kick (docs/web/console.md §5) is the console's alone: the
// face rides the gateway's own listener, so a call is taken only when it is
// vouched with the secret the two share — the way the gateway's call for
// the snapshot is (T218).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/auth"
)

func TestTheKickIsTheConsolesAlone(t *testing.T) {
	const secret = "k-kick"
	syncs := 0
	// The console's face as the gateway sees it: the snapshot, to a call
	// vouched as the gateway and to nobody else.
	console := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		syncs++
		if !auth.Vouched([]byte(secret), r, auth.GatewayUser) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version": 2, "admins": []string{auth.ConsoleUser}, "users": []string{"alice"}, "repos": map[string]any{},
		})
	}))
	t.Cleanup(console.Close)
	policy := auth.NewUpstreamPolicy(console.URL, []byte(secret))
	s := &Server{Auth: policy}
	mux := http.NewServeMux()
	s.Register(mux)
	gateway := httptest.NewServer(mux)
	t.Cleanup(gateway.Close)

	decide := func() {
		t.Helper()
		policy.CanFetch(auth.Identity{User: "alice"}, "p_x", "")
	}
	kick := func(vouch func(*http.Request)) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, gateway.URL+"/internal/authz/refresh", nil)
		require.NoError(t, err)
		if vouch != nil {
			vouch(req)
		}
		resp, err := gateway.Client().Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		return resp.StatusCode
	}
	signed := func(secret, user string) func(*http.Request) {
		return func(r *http.Request) {
			r.Header.Set(auth.IdentityHeaderName, auth.SignIdentity([]byte(secret), user, time.Now()))
		}
	}

	// The first decision syncs — a call of the gateway's own, vouched.
	decide()
	require.Equal(t, 1, syncs)

	// A kick from anywhere else is refused and leaves the cached snapshot
	// standing: the next decision does not sync again.
	for name, vouch := range map[string]func(*http.Request){
		"nobody":            nil,
		"the gateway's own": signed(secret, auth.GatewayUser),
		"a user's":          signed(secret, "alice"),
		"another secret":    signed("k-another", auth.ConsoleUser),
	} {
		require.Equal(t, http.StatusForbidden, kick(vouch), name)
		decide()
		assert.Equal(t, 1, syncs, "%s: the cache stood", name)
	}

	// The console's kick drops it: the next decision syncs.
	assert.Equal(t, http.StatusNoContent, kick(signed(secret, auth.ConsoleUser)))
	decide()
	assert.Equal(t, 2, syncs)

	// The face is a POST, and a policy that caches nothing has nothing to
	// drop: the kick is answered and changes nothing.
	req, err := http.NewRequest(http.MethodGet, gateway.URL+"/internal/authz/refresh", nil)
	require.NoError(t, err)
	resp, err := gateway.Client().Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
	s.Auth = &auth.StaticPolicy{}
	assert.Equal(t, http.StatusNoContent, kick(nil))
}
