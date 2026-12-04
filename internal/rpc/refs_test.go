package rpc

// The ref endpoint's compare-and-swap over HTTP (docs/gateway/service-api.md
// §3.3): Old is the head the client read, zero in either spelling (the empty
// string or git's all-zero hex). Zero Old on an existing ref and a stale Old
// on a delete answer 409 CONFLICT_REF_CAS with the current head in data.
import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/model"
)

// seedCommit lands one commit over the API and answers its head.
func seedCommit(t *testing.T, hsURL, repo, user, path, content string) string {
	t.Helper()
	resp := apiAs(t, hsURL, http.MethodPost, "/api/v1/objects/content", user, map[string]any{
		"repo": repo,
		"objects": []map[string]any{{
			"oid":  string(model.ObjectOID(model.BlobType, []byte(content), model.SHA1)),
			"type": "blob", "data": []byte(content),
		}},
	})
	require.Equal(t, http.StatusOK, resp.StatusCode, "blob upload")
	resp.Body.Close()
	resp = apiAs(t, hsURL, http.MethodPost, "/api/v1/commit", user, map[string]any{
		"repo": repo, "base": "", "message": "seed",
		"changes": []map[string]any{{"path": path, "blob": string(model.ObjectOID(model.BlobType, []byte(content), model.SHA1))}},
	})
	require.Equal(t, http.StatusOK, resp.StatusCode, "commit")
	var out struct {
		Head string `json:"head"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	resp.Body.Close()
	require.NotEmpty(t, out.Head)
	return out.Head
}

// refCall posts one ref update and answers the status and the decoded body.
func refCall(t *testing.T, hsURL, user string, body map[string]any) (int, map[string]any) {
	t.Helper()
	resp := apiAs(t, hsURL, http.MethodPost, "/api/v1/refs", user, body)
	var out map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	return resp.StatusCode, out
}

func TestRefEndpointCas(t *testing.T) {
	_, _, hs := newAuthStack(t)
	apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos", "boss", map[string]string{"name": "cas"}).Body.Close()
	head := seedCommit(t, hs.URL, "cas", "alice", "README", "cas fixture\n")

	// The listing is what the client owes: main advertises the commit.
	resp := apiAs(t, hs.URL, http.MethodGet, "/api/v1/refs?repo=cas", "alice", nil)
	var listed struct {
		Refs []struct {
			Name string `json:"name"`
			Head string `json:"head"`
		} `json:"refs"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&listed))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	advertised := map[string]string{}
	for _, r := range listed.Refs {
		advertised[r.Name] = r.Head
	}
	require.Equal(t, head, advertised["refs/heads/main"])

	zeroHex := "0000000000000000000000000000000000000000"
	dev := map[string]any{"repo": "cas", "name": "refs/heads/dev"}

	// Create with git's spelling of zero.
	status, out := refCall(t, hs.URL, "alice", withFields(dev, map[string]any{"old": zeroHex, "new": head}))
	require.Equal(t, http.StatusOK, status, "%v", out)

	// Create again with the empty string: the ref exists.
	status, out = refCall(t, hs.URL, "alice", withFields(dev, map[string]any{"old": "", "new": head}))
	require.Equal(t, http.StatusConflict, status, "%v", out)
	require.Equal(t, "CONFLICT_REF_CAS", errorCode(out))
	require.Equal(t, map[string]any{"head": head}, errorData(out), "the client learns where the ref is")

	// Delete with the advertised head, then once more.
	status, out = refCall(t, hs.URL, "alice", withFields(dev, map[string]any{"old": head, "new": ""}))
	require.Equal(t, http.StatusOK, status, "%v", out)
	status, out = refCall(t, hs.URL, "alice", withFields(dev, map[string]any{"old": head, "new": ""}))
	require.Equal(t, http.StatusConflict, status, "%v", out)
	require.Equal(t, map[string]any{"head": ""}, errorData(out))

	// An auxiliary ref rides the same contract.
	tag := map[string]any{"repo": "cas", "name": "refs/tags/v1"}
	status, out = refCall(t, hs.URL, "alice", withFields(tag, map[string]any{"old": "", "new": head}))
	require.Equal(t, http.StatusOK, status, "%v", out)
	status, out = refCall(t, hs.URL, "alice", withFields(tag, map[string]any{"old": "", "new": head}))
	require.Equal(t, http.StatusConflict, status, "%v", out)
	require.Equal(t, "CONFLICT_REF_CAS", errorCode(out))
}

// withFields joins maps for the request bodies below.
func withFields(base, extra map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(extra))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// errorCode and errorData read the error envelope's members.
func errorCode(out map[string]any) string {
	e, _ := out["error"].(map[string]any)
	code, _ := e["code"].(string)
	return code
}

func errorData(out map[string]any) any {
	e, _ := out["error"].(map[string]any)
	return e["data"]
}
