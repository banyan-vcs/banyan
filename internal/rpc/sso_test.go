package rpc

// The identity-provider sign-in on the API (docs/gateway/authorization.md
// §8g) over a stub provider: the listing, a code trading for a ticket and
// then an account, the link call's two proofs and its write-rank fence,
// the refusals' codes, and whoami carrying the bindings.
import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/feishu"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/sso"
)

// person is what the stub provider answers for the good code.
var ssoStubUser = map[string]any{}

func newSsoStub(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/v3/token":
			_ = r.ParseForm()
			switch r.PostForm.Get("code") {
			case "good":
				_, _ = w.Write([]byte(`{"code":0,"access_token":"u-1"}`))
			case "denied":
				_, _ = w.Write([]byte(`{"code":20003,"msg":"code not found"}`))
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case "/open-apis/authen/v1/user_info":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": ssoStubUser})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// asPerson points the stub at someone.
func asPerson(ext, openID, userID string) {
	ssoStubUser = map[string]any{"name": "张三", "open_id": openID, "union_id": ext, "user_id": userID}
}

// ssoCall issues one call with explicit credentials ("" = anonymous) and
// answers the status and the decoded body.
func ssoCall(t *testing.T, hsURL, method, path, user, pass string, body any) (int, map[string]any) {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, hsURL+path, rdr)
	require.NoError(t, err)
	if user != "" {
		req.SetBasicAuth(user, pass)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func errCode(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	code, _ := e["code"].(string)
	return code
}

func TestSsoEndpoints(t *testing.T) {
	auth.BcryptCost = bcrypt.MinCost // CI runner CPU: hashing at MinCost
	t.Cleanup(func() { auth.BcryptCost = bcrypt.DefaultCost })
	s, ms, hs := newAuthStack(t)

	// --- without the sign-in wired: an empty listing, 501 on the rest ---
	status, body := ssoCall(t, hs.URL, http.MethodGet, "/api/v1/auth/sso/providers", "", "", nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, map[string]any{"providers": []any{}}, body)
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/session", "", "", map[string]string{"provider": "feishu", "code": "good"})
	require.Equal(t, http.StatusNotImplemented, status)
	require.Equal(t, "NO_SSO", errCode(body))
	status, _ = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/identities", "", "", map[string]string{"provider": "feishu"})
	require.Equal(t, http.StatusNotImplemented, status)

	// --- wired over the stub ---
	stub := newSsoStub(t)
	s.SSO = &sso.Service{
		Providers:  []sso.Provider{{ID: "feishu", Kind: sso.KindFeishu, Conn: sso.Feishu(feishu.New("cli_1", "sec", stub)), Scopes: []string{"contact:user.email:readonly"}}},
		Identities: ms, Users: ms, Tokens: ms,
		ConfigUsers: map[string]bool{"alice": true, "boss": true},
	}
	status, body = ssoCall(t, hs.URL, http.MethodGet, "/api/v1/auth/sso/providers", "", "", nil)
	require.Equal(t, http.StatusOK, status)
	require.JSONEq(t, `[{"id":"feishu","kind":"feishu","label":"","authorizeUrl":"`+stub+`/open-apis/authen/v1/authorize","clientId":"cli_1","agentId":"","scopes":"contact:user.email:readonly","autoRegister":false}]`,
		string(mustJSON(t, body["providers"])))
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "sec")

	// A code nobody is bound behind answers a ticket and a name to offer.
	asPerson("on_1", "ou_1", "zhangsan")
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/session", "", "", map[string]string{"provider": "feishu", "code": "good"})
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, sso.StatePending, body["state"])
	require.Equal(t, "张三", body["name"])
	require.Equal(t, "zhangsan", body["suggestedUsername"])
	require.Equal(t, false, body["usernameTaken"])
	require.NotEmpty(t, body["ticket"])
	ticket1, _ := body["ticket"].(string)

	// The refusals carry their codes.
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/session", "", "", map[string]string{"provider": "feishu", "code": "denied"})
	require.Equal(t, http.StatusUnauthorized, status)
	require.Equal(t, "SSO_DENIED", errCode(body))
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/session", "", "", map[string]string{"provider": "feishu", "code": "dead"})
	require.Equal(t, http.StatusBadGateway, status)
	require.Equal(t, "SSO_UNAVAILABLE", errCode(body))
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/session", "", "", map[string]string{"provider": "nope", "code": "good"})
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, "INVALID_ARG", errCode(body))
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/session", "", "", map[string]string{"provider": "feishu"})
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, "INVALID_ARG", errCode(body))
	status, _ = ssoCall(t, hs.URL, http.MethodGet, "/api/v1/auth/sso/session", "", "", nil)
	require.Equal(t, http.StatusMethodNotAllowed, status)

	// A name that is somebody's is a conflict; the suggested one makes the
	// account, and the session it answers signs in as that account.
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/session", "", "", map[string]string{"provider": "feishu", "ticket": ticket1, "username": "alice"})
	require.Equal(t, http.StatusConflict, status)
	require.Equal(t, "CONFLICT_SSO_NAME", errCode(body))
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/session", "", "", map[string]string{"provider": "feishu", "ticket": ticket1})
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, sso.StateCreated, body["state"])
	require.Equal(t, "zhangsan", body["user"])
	zhangToken, _ := body["token"].(string)
	require.NotEmpty(t, zhangToken)
	status, body = ssoCall(t, hs.URL, http.MethodGet, "/api/v1/auth/whoami", "zhangsan", zhangToken, nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "zhangsan", body["user"])
	ids, _ := body["identities"].([]any)
	require.Len(t, ids, 1)
	require.Equal(t, map[string]any{"provider": "feishu", "name": "张三"}, withoutKeys(ids[0], "linkedAt"))
	// The same ticket again: bound since, a conflict.
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/session", "", "", map[string]string{"provider": "feishu", "ticket": ticket1})
	require.Equal(t, http.StatusConflict, status)
	require.Equal(t, "CONFLICT_SSO_LINKED", errCode(body))

	// Linking with a password: the wrong one is refused, the right one
	// binds and answers a session.
	asPerson("on_2", "ou_2", "lisi")
	_, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/session", "", "", map[string]string{"provider": "feishu", "code": "good"})
	ticket2, _ := body["ticket"].(string)
	require.NotEmpty(t, ticket2)
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/identities", "", "", map[string]string{"provider": "feishu", "ticket": ticket2, "user": "alice", "password": "wrong"})
	require.Equal(t, http.StatusUnauthorized, status)
	require.Equal(t, "INVALID_CREDENTIALS", errCode(body))
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/identities", "", "", map[string]string{"provider": "feishu", "ticket": ticket2, "user": "alice", "password": "pw"})
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "alice", body["user"])
	require.NotEmpty(t, body["token"])
	status, body = ssoCall(t, hs.URL, http.MethodGet, "/api/v1/auth/whoami", "alice", "pw", nil)
	ids, _ = body["identities"].([]any)
	require.Len(t, ids, 1)

	// Linking with a session: one that already holds an identity of the
	// provider is refused; a read-scoped credential is no proof at all;
	// another account's session binds that account.
	asPerson("on_3", "ou_3", "wangwu")
	_, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/session", "", "", map[string]string{"provider": "feishu", "code": "good"})
	ticket3, _ := body["ticket"].(string)
	require.NotEmpty(t, ticket3)
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/identities", "alice", "pw", map[string]string{"provider": "feishu", "ticket": ticket3, "user": "alice"})
	require.Equal(t, http.StatusConflict, status)
	require.Equal(t, "CONFLICT_SSO_LINKED", errCode(body))
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/tokens", "alice", "pw", map[string]string{"name": "ro", "scope": "read"})
	require.Equal(t, http.StatusOK, status)
	readPAT, _ := body["token"].(string)
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/identities", "alice", readPAT, map[string]string{"provider": "feishu", "ticket": ticket3, "user": "alice"})
	require.Equal(t, http.StatusForbidden, status)
	require.Equal(t, "FORBIDDEN", errCode(body))
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/identities", "boss", "pw", map[string]string{"provider": "feishu", "ticket": ticket3, "user": "boss"})
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "boss", body["user"])
	// A session naming someone else proves nothing about this account.
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/identities", "alice", "pw", map[string]string{"provider": "feishu", "ticket": "x", "user": "boss"})
	require.Equal(t, http.StatusUnauthorized, status)

	// A ticket that is not one.
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/identities", "", "", map[string]string{"provider": "feishu", "ticket": ticket3 + "x", "user": "alice", "password": "pw"})
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, "SSO_TICKET", errCode(body))

	// Unbinding: the session token can, a read-scoped credential cannot,
	// and what is not bound is not found.
	status, body = ssoCall(t, hs.URL, http.MethodDelete, "/api/v1/auth/sso/identities/feishu", "zhangsan", zhangToken, nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, true, body["unlinked"])
	status, body = ssoCall(t, hs.URL, http.MethodGet, "/api/v1/auth/whoami", "zhangsan", zhangToken, nil)
	require.Equal(t, []any{}, body["identities"])
	status, body = ssoCall(t, hs.URL, http.MethodDelete, "/api/v1/auth/sso/identities/feishu", "zhangsan", zhangToken, nil)
	require.Equal(t, http.StatusNotFound, status)
	require.Equal(t, "NOT_FOUND", errCode(body))
	status, body = ssoCall(t, hs.URL, http.MethodDelete, "/api/v1/auth/sso/identities/feishu", "alice", readPAT, nil)
	require.Equal(t, http.StatusForbidden, status)
	status, _ = ssoCall(t, hs.URL, http.MethodDelete, "/api/v1/auth/sso/identities/feishu", "alice", "pw", nil)
	require.Equal(t, http.StatusOK, status)
	status, _ = ssoCall(t, hs.URL, http.MethodDelete, "/api/v1/auth/sso/identities/", "", "", nil)
	require.Equal(t, http.StatusUnauthorized, status)

	// A failure of the plane's own is one sentence to the anonymous
	// caller; the store's text is the log's, not the answer's. The person
	// is new and auto-register is on: the account is made, the session
	// cannot be written.
	asPerson("on_4", "ou_4", "zhaoliu")
	s.SSO.Providers[0].AutoRegister = true
	s.SSO.Tokens = failingTokens{ms}
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/session", "", "", map[string]string{"provider": "feishu", "code": "good"})
	require.Equal(t, http.StatusInternalServerError, status)
	require.Equal(t, "INTERNAL", errCode(body))
	raw, err = json.Marshal(body)
	require.NoError(t, err)
	require.Contains(t, string(raw), "could not be completed")
	require.NotContains(t, string(raw), "password authentication failed")
}

// failingTokens is a token registry whose writes fail with a text of the
// store's own — the kind an anonymous caller must not read.
type failingTokens struct{ meta.TokenRegistry }

func (failingTokens) PutToken(context.Context, meta.TokenInfo) error {
	return errors.New("pq: password authentication failed for user banyan")
}

// TestSsoLinkRoundTrip: the binding round trip's mark reaches the service.
// With auto_register on, a plain sign-in makes the person an account; the
// round trip answers the ticket the caller binds to their own account —
// otherwise an account with one could never be bound at all.
func TestSsoLinkRoundTrip(t *testing.T) {
	auth.BcryptCost = bcrypt.MinCost // CI runner CPU: hashing at MinCost
	t.Cleanup(func() { auth.BcryptCost = bcrypt.DefaultCost })
	s, ms, hs := newAuthStack(t)
	stub := newSsoStub(t)
	s.SSO = &sso.Service{
		Providers:  []sso.Provider{{ID: "feishu", Kind: sso.KindFeishu, Conn: sso.Feishu(feishu.New("cli_1", "sec", stub)), AutoRegister: true}},
		Identities: ms, Users: ms, Tokens: ms,
	}
	asPerson("on_9", "ou_9", "lisi")
	status, body := ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/session", "", "", map[string]any{"provider": "feishu", "code": "good", "link": true})
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, sso.StatePending, body["state"])
	require.NotEmpty(t, body["ticket"])
	if _, err := ms.UserByName(context.Background(), "lisi"); !errors.Is(err, meta.ErrUserUnknown) {
		t.Fatalf("the round trip made an account: %v", err)
	}
	// A plain sign-in makes one.
	status, body = ssoCall(t, hs.URL, http.MethodPost, "/api/v1/auth/sso/session", "", "", map[string]any{"provider": "feishu", "code": "good"})
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, sso.StateCreated, body["state"])
	require.Equal(t, "lisi", body["user"])
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

// withoutKeys drops keys from a decoded object for the comparison.
func withoutKeys(v any, drop ...string) map[string]any {
	m, _ := v.(map[string]any)
	for _, k := range drop {
		delete(m, k)
	}
	return m
}

// TestWhoamiWithoutBindings: an account with no binding behind it answers
// an empty list, and the deployment's config-file accounts do too.
func TestWhoamiListsBindings(t *testing.T) {
	_, ms, hs := newAuthStack(t)
	status, body := ssoCall(t, hs.URL, http.MethodGet, "/api/v1/auth/whoami", "alice", "pw", nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, []any{}, body["identities"])
	require.NoError(t, ms.PutIdentity(t.Context(), meta.Identity{Provider: "feishu", ExternalID: "on_9", User: "alice", Name: "Alice", Created: 42, Updated: 42}))
	_, body = ssoCall(t, hs.URL, http.MethodGet, "/api/v1/auth/whoami", "alice", "pw", nil)
	require.Equal(t, []any{map[string]any{"provider": "feishu", "name": "Alice", "linkedAt": float64(42)}}, body["identities"])
}
