package rpc

// The contract endpoint (api/README.md): served anonymously next to the
// capability broadcast, answering the committed bytes and revalidating on
// its ETag.
import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/api"
)

func TestContractServed(t *testing.T) {
	_, _, hs := newAuthStack(t)
	const path = "/api/v1/openapi.json"

	resp, err := http.Get(hs.URL + path) // NO credentials — by design
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	require.NotEmpty(t, resp.Header.Get("ETag"))

	// The served bytes are the committed ones: a stale embed would
	// publish a contract the tests never saw.
	require.Equal(t, string(api.OpenAPIJSON()), string(body))

	// Revalidation: the ETag answers 304 with no body.
	req, _ := http.NewRequest(http.MethodGet, hs.URL+path, nil)
	req.Header.Set("If-None-Match", resp.Header.Get("ETag"))
	again, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	again.Body.Close()
	require.Equal(t, http.StatusNotModified, again.StatusCode)

	// The document parses and names itself.
	var doc struct {
		OpenAPI string                     `json:"openapi"`
		Paths   map[string]json.RawMessage `json:"paths"`
	}
	require.NoError(t, json.Unmarshal(body, &doc))
	require.Equal(t, "3.1.0", doc.OpenAPI)
	require.Contains(t, doc.Paths, path)
	// The whole surface rides one document: gateway tier and web tier.
	for _, endpoint := range []string{
		"/api/v1/auth/tokens", "/api/v1/refs", "/api/v1/repos/{repo}/merge-requests/{iid}",
		"/api/v1/repos/{repo}/raw/{path}", "/api/v1/commit", "/api/v1/log",
		"/api/login", "/api/cli/poll",
	} {
		require.Contains(t, doc.Paths, endpoint, "the IDL must cover the endpoint")
	}
}
