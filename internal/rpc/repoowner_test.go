package rpc

// Repositories record who created them (docs/design/branch-protection.md
// §6): the API and the import name the acting user as the owner, except on
// the dev plane, which has no identity, and behind a console, which creates
// as a service. The create answer keeps its shape; the listing carries the
// owner, as the contract's RepoSummary names it.
import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
)

func ownerOf(t *testing.T, ms *meta.MemoryMetaStore, repo string) string {
	t.Helper()
	info, err := ms.GetRepo(context.Background(), repo)
	require.NoError(t, err)
	return info.Owner
}

// createRepoAs posts a repository creation with whatever credential is
// given — the stack's password, a token, or none.
func createRepoAs(t *testing.T, hs *httptest.Server, user, pass, name string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, hs.URL+"/api/v1/repos", strings.NewReader(`{"name":"`+name+`"}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(user, pass)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestRepoCreateRecordsTheOwner(t *testing.T) {
	_, ms, hs := newAuthStack(t)

	resp := createRepoAs(t, hs, "alice", "pw", "opened")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.NotContains(t, string(body), "owner", "the create answer keeps its shape")
	assert.Equal(t, "alice", ownerOf(t, ms, "opened"))

	// A token names its account: the owner is the user, not the credential.
	write := mintAs(t, hs, "boss", "pw", "write")
	resp = createRepoAs(t, hs, "boss", write, "bytoken")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp.Body.Close()
	assert.Equal(t, "boss", ownerOf(t, ms, "bytoken"))

	// The listing carries the owner too, as the contract's RepoSummary
	// names it (docs/design/branch-protection.md §8).
	resp = apiAs(t, hs.URL, http.MethodGet, "/api/v1/repos", "alice", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	var listing struct {
		Repos []struct {
			ID    string `json:"id"`
			Owner string `json:"owner"`
		} `json:"repos"`
	}
	require.NoError(t, json.Unmarshal(body, &listing))
	owners := map[string]string{}
	for _, repo := range listing.Repos {
		owners[repo.ID] = repo.Owner
	}
	assert.Equal(t, "alice", owners["opened"])
	assert.Equal(t, "boss", owners["bytoken"])
}

func TestRepoCreateRecordsNoOwnerWithoutAnIdentity(t *testing.T) {
	s, ms, hs := newAuthStack(t)

	// The dev plane has no identity to record.
	s.Auth = nil
	resp := createRepoAs(t, hs, "", "", "dev")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp.Body.Close()
	assert.Equal(t, "", ownerOf(t, ms, "dev"))

	// The console creates as a service; project ownership lives in its own
	// snapshot, not on the gateway's record.
	console := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(console.Close)
	secret := []byte("s3cret")
	s.Auth = auth.NewUpstreamPolicy(console.URL, secret)
	req, err := http.NewRequest(http.MethodPost, hs.URL+"/api/v1/repos", strings.NewReader(`{"name":"viaconsole"}`))
	require.NoError(t, err)
	req.Header.Set(auth.IdentityHeaderName, auth.SignIdentity(secret, "console", time.Now()))
	resp2, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { resp2.Body.Close() })
	require.Equal(t, http.StatusOK, resp2.StatusCode)
	assert.Equal(t, "", ownerOf(t, ms, "viaconsole"))
}
