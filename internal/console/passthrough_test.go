package console

// T216 (docs/web/console.md §1, §6): the management passthrough carries the
// caller's own name to the gateway and decides nothing in the caller's
// place. The gateway sees a request as the caller sent it — method, path,
// body — under the identity the console signed, and a project the caller
// cannot read never reaches it.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/tokenid"
)

const passSecret = "k-passthrough"

// arrived is one request as the passthrough left it at the gateway.
type arrived struct {
	method, path, query, body string
	vouched                   string // the user the identity header names; "" when none crossed
	signed                    bool   // an identity header crossed, whatever it names
	authorization             string // the client's Authorization, when one crossed
}

// recordingGateway stands where the gateway does: it answers 200 to
// everything and keeps what arrived, checking a vouching the way the
// gateway's policy does.
type recordingGateway struct {
	mu   sync.Mutex
	seen []arrived
}

func (g *recordingGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	one := arrived{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, body: string(raw),
		authorization: r.Header.Get("Authorization")}
	if v := r.Header.Get(auth.IdentityHeaderName); v != "" {
		user, ok := auth.ParseIdentity([]byte(passSecret), v, time.Now())
		if !ok {
			http.Error(w, "a vouching the console did not sign", http.StatusUnauthorized)
			return
		}
		one.vouched, one.signed = user, true
	}
	g.mu.Lock()
	g.seen = append(g.seen, one)
	g.mu.Unlock()
	if r.URL.Path == "/internal/authz/refresh" { // the kick's answer, as the gateway gives it
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

func (g *recordingGateway) requests() []arrived {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]arrived(nil), g.seen...)
}

func (g *recordingGateway) forget() {
	g.mu.Lock()
	g.seen = nil
	g.mu.Unlock()
}

// passthroughWorld is a console with a private and a public project, a
// second private one nobody below belongs to, and callers of every standing.
type passthroughWorld struct {
	front  *httptest.Server
	gw     *recordingGateway
	tokens map[string]string
}

func newPassthroughWorld(t *testing.T) *passthroughWorld {
	t.Helper()
	db := openTestDB(t)
	ctx := context.Background()
	w := &passthroughWorld{gw: &recordingGateway{}, tokens: map[string]string{}}
	users := map[string]User{}
	for _, name := range []string{"root", "owner", "alice", "carol", "dave", "rev"} {
		u, err := db.CreateUser(ctx, name, name == "root")
		require.NoError(t, err)
		users[name] = u
		pat := "pat-" + name
		tok, err := db.CreateToken(ctx, u.ID, name, tokenid.Hash(pat), 0)
		require.NoError(t, err)
		w.tokens[name] = pat
		if name == "rev" {
			require.NoError(t, db.RevokeToken(ctx, tok.ID, u.ID)) // a dead token
		}
	}

	g, err := db.CreateGroup(ctx, "acme")
	require.NoError(t, err)
	projects := map[string]Node{}
	for _, name := range []string{"private", "public", "secret"} {
		p, err := db.CreateProject(ctx, g.ID, name, "p_"+name)
		require.NoError(t, err)
		projects[name] = p
	}
	require.NoError(t, db.SetVisibility(ctx, projects["public"].ID, Public))
	svc, err := db.CreateSubproject(ctx, projects["private"].ID, "services/auth")
	require.NoError(t, err)
	for node, ms := range map[int64]map[string]Role{
		projects["private"].ID: {"owner": RoleOwner, "alice": RoleDeveloper},
		svc.ID:                 {"carol": RoleMaintainer},
	} {
		for name, role := range ms {
			require.NoError(t, db.SetMember(ctx, node, users[name].ID, role))
		}
	}

	gateway := httptest.NewServer(w.gw)
	t.Cleanup(gateway.Close)
	srv := NewServer(db, gateway.URL, []byte(passSecret))
	mux := http.NewServeMux()
	srv.Register(mux)
	w.front = httptest.NewServer(mux)
	t.Cleanup(w.front.Close)
	return w
}

// send is one request to the console's face. headers are set as spelled, so
// a test can bring a vouching of its own. The answer's envelope is decoded
// when there is one.
func (w *passthroughWorld) send(t *testing.T, method, path, token, body string, headers map[string]string) (int, map[string]any, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, w.front.URL+path, strings.NewReader(body))
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header[k] = []string{v}
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out, resp.Header
}

// went is the one request the gateway saw, read off its end; nothing else
// crossed before it.
func (w *passthroughWorld) went(t *testing.T) arrived {
	t.Helper()
	seen := w.gw.requests()
	require.Len(t, seen, 1, "exactly one request reached the gateway: %+v", seen)
	w.gw.forget()
	return seen[0]
}

// crossed is whether anything reached the gateway.
func (w *passthroughWorld) crossed(t *testing.T) []arrived {
	t.Helper()
	seen := w.gw.requests()
	w.gw.forget()
	return seen
}

// field reads a JSON body's field.
func field(t *testing.T, body, name string) any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &m), body)
	return m[name]
}

func TestPassthroughCarriesTheCallersName(t *testing.T) {
	w := newPassthroughWorld(t)
	const rules = "/api/v1/repos/acme/private/branch-rules"

	// The path's project: mapped to its repository, under the caller's name.
	code, _, _ := w.send(t, http.MethodGet, rules, w.tokens["alice"], "", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, arrived{method: "GET", path: "/api/v1/repos/p_private/branch-rules", vouched: "alice", signed: true},
		w.went(t), "mapped, signed as the caller, and the client's credentials left behind")

	// An administrator crosses as themselves: the console's service name is
	// for the calls the console makes on its own.
	code, _, _ = w.send(t, http.MethodGet, "/api/v1/repos/acme/private/size", w.tokens["root"], "", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "root", w.went(t).vouched)

	// The body's repository: commit and sync name it there.
	code, _, _ = w.send(t, http.MethodPost, "/api/v1/commit", w.tokens["alice"],
		`{"repo":"acme/private","branch":"main","message":"m","changes":[]}`, nil)
	require.Equal(t, http.StatusOK, code)
	one := w.went(t)
	assert.Equal(t, "alice", one.vouched)
	assert.Equal(t, "/api/v1/commit", one.path)
	assert.Equal(t, "p_private", field(t, one.body, "repo"))
	assert.Equal(t, "main", field(t, one.body, "branch"), "the rest of the body rides along")
	code, _, _ = w.send(t, http.MethodPost, "/api/v1/sync", w.tokens["alice"],
		`{"repo":"acme/private","sub":"/services/auth","branch":"main"}`, nil)
	require.Equal(t, http.StatusOK, code)
	one = w.went(t)
	assert.Equal(t, "p_private", field(t, one.body, "repo"))
	assert.Equal(t, "/services/auth", field(t, one.body, "sub"), "the anchor is the gateway's to judge")

	// The query's repository, with a body that is not JSON: it crosses as it is.
	code, _, _ = w.send(t, http.MethodPut, "/api/v1/objects/content?repo=acme/private", w.tokens["alice"], "\x00\x01not json", nil)
	require.Equal(t, http.StatusOK, code)
	one = w.went(t)
	assert.Equal(t, "/api/v1/objects/content", one.path)
	assert.Equal(t, "repo=p_private", one.query)
	assert.Equal(t, "\x00\x01not json", one.body)

	// A name that is no project of this console's — a repository's own name
	// in a body, a project that is not there in a path — goes on unchanged,
	// signed all the same.
	code, _, _ = w.send(t, http.MethodPost, "/api/v1/repack", w.tokens["alice"], `{"repo":"p_private"}`, nil)
	require.Equal(t, http.StatusOK, code)
	one = w.went(t)
	assert.Equal(t, `{"repo":"p_private"}`, one.body)
	assert.Equal(t, "alice", one.vouched)
	code, _, _ = w.send(t, http.MethodGet, "/api/v1/repos/acme/missing/size", w.tokens["alice"], "", nil)
	require.Equal(t, http.StatusOK, code)
	one = w.went(t)
	assert.Equal(t, "/api/v1/repos/acme/missing/size", one.path)
	assert.Equal(t, "alice", one.vouched)
}

func TestPassthroughCarriesNobodyForAnUnauthenticatedCall(t *testing.T) {
	w := newPassthroughWorld(t)
	// Without credentials there is no name to sign; the gateway answers as
	// it answers any unauthenticated request.
	for _, path := range []string{"/api/v1/version", "/api/v1/repos/acme/public/branch-rules"} {
		code, _, _ := w.send(t, http.MethodGet, path, "", "", nil)
		require.Equal(t, http.StatusOK, code, path)
		one := w.went(t)
		assert.False(t, one.signed, "%s: nobody is vouched for", path)
		assert.Equal(t, "", one.authorization, "%s: no credentials cross", path)
		if strings.Contains(path, "acme/public") {
			assert.Equal(t, "/api/v1/repos/p_public/branch-rules", one.path, "a public project is mapped all the same")
		}
	}
	// A dead token, and a Basic whose username is not the token's owner, are
	// no credentials.
	for _, credentials := range []string{"Bearer " + w.tokens["rev"], "Basic YWxpY2U6cGF0LWRhdmU="} { // alice:pat-dave
		code, _, _ := w.send(t, http.MethodGet, "/api/v1/version", "", "", map[string]string{"Authorization": credentials})
		require.Equal(t, http.StatusOK, code, credentials)
		assert.False(t, w.went(t).signed, "credentials %q", credentials)
	}
}

func TestPassthroughKeepsAProjectTheCallerCannotRead(t *testing.T) {
	w := newPassthroughWorld(t)
	const rules = "/api/v1/repos/acme/private/branch-rules"

	// Without credentials the project needs them.
	code, out, head := w.send(t, http.MethodGet, rules, "", "", nil)
	assert.Equal(t, http.StatusUnauthorized, code, "%v", out)
	assert.Equal(t, `Basic realm="banyan"`, head.Get("WWW-Authenticate"))
	assert.Empty(t, w.crossed(t), "nothing reached the gateway")

	// A caller with no role there is told it is not there, whichever of the
	// three places names it, and nothing crosses.
	for _, call := range []struct{ method, path, body string }{
		{http.MethodGet, rules, ""},
		{http.MethodPut, rules + "/main", `{"direct_push":"developer"}`},
		{http.MethodGet, "/api/v1/repos/acme/private/tree?sub=/services/auth", ""},
		{http.MethodPost, "/api/v1/commit", `{"repo":"acme/private","branch":"main"}`},
		{http.MethodPut, "/api/v1/objects/content?repo=acme/private", "\x00"},
	} {
		code, out, _ := w.send(t, call.method, call.path, w.tokens["dave"], call.body, nil)
		assert.Equal(t, http.StatusNotFound, code, "%s %s as dave: %v", call.method, call.path, out)
		assert.Equal(t, "NOT_FOUND", out["error"].(map[string]any)["code"], "%s %s", call.method, call.path)
	}
	assert.Empty(t, w.crossed(t), "none of them reached the gateway")

	// A request that names two projects is held back by the one the caller
	// cannot read: the readable name in its path would tell the gateway where
	// the other one lives.
	code, out, _ = w.send(t, http.MethodGet, "/api/v1/repos/acme/private/merge-requests?repo=acme/secret", w.tokens["alice"], "", nil)
	assert.Equal(t, http.StatusNotFound, code, "%v", out)
	assert.Empty(t, w.crossed(t))

	// A role at one anchor reads that anchor and no other — the question the
	// git front asks, from ?sub= or from the body.
	code, _, _ = w.send(t, http.MethodGet, "/api/v1/repos/acme/private/tree?sub=/services/auth", w.tokens["carol"], "", nil)
	require.Equal(t, http.StatusOK, code)
	one := w.went(t)
	assert.Equal(t, "/api/v1/repos/p_private/tree", one.path)
	assert.Equal(t, "carol", one.vouched)
	code, _, _ = w.send(t, http.MethodPost, "/api/v1/sync", w.tokens["carol"], `{"repo":"acme/private","sub":"/services/auth","branch":"main"}`, nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "carol", w.went(t).vouched, "the anchor a body names counts")
	for _, call := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/repos/acme/private/tree", ""},
		{http.MethodGet, "/api/v1/repos/acme/private/tree?sub=/docs", ""},
		{http.MethodGet, rules, ""},
		{http.MethodPost, "/api/v1/sync", `{"repo":"acme/private","sub":"/docs","branch":"main"}`},
		{http.MethodPost, "/api/v1/sync", `{"repo":"acme/private","branch":"main"}`},
	} {
		code, out, _ := w.send(t, call.method, call.path, w.tokens["carol"], call.body, nil)
		assert.Equal(t, http.StatusNotFound, code, "carol away from her anchor: %s %s %s: %v", call.method, call.path, call.body, out)
	}
	assert.Empty(t, w.crossed(t), "nothing of the root reached the gateway")
}

func TestPassthroughSignsOnlyWhatItVerified(t *testing.T) {
	w := newPassthroughWorld(t)
	// A vouching the client brings — here one for the administrator, signed
	// with the very secret, in the header's other case — gives way to the
	// console's own.
	forged := map[string]string{"x-banyan-identity": auth.SignIdentity([]byte(passSecret), "root", time.Now())}
	code, _, _ := w.send(t, http.MethodGet, "/api/v1/nodes", w.tokens["dave"], "", forged)
	require.Equal(t, http.StatusOK, code)
	one := w.went(t)
	assert.Equal(t, "dave", one.vouched, "the caller's name, not the one they brought")
	assert.Equal(t, "", one.authorization)
	// With no credentials there is no name to sign, and the brought one
	// stands in for nobody.
	code, _, _ = w.send(t, http.MethodGet, "/api/v1/nodes", "", "", forged)
	require.Equal(t, http.StatusOK, code)
	assert.False(t, w.went(t).signed)
	// It opens no project: the caller is still who the token names.
	code, _, _ = w.send(t, http.MethodGet, "/api/v1/repos/acme/secret/size", w.tokens["dave"], "", forged)
	assert.Equal(t, http.StatusNotFound, code)
	assert.Empty(t, w.crossed(t))
	// The git front keeps one out the same way: a public clone of nobody's is
	// vouched as the anonymous reader.
	code, _, _ = w.send(t, http.MethodGet, "/acme/public.git/info/refs?service=git-upload-pack", "", "", forged)
	require.Equal(t, http.StatusOK, code)
	one = w.went(t)
	assert.Equal(t, auth.AnonymousUser, one.vouched)
	assert.Equal(t, "/r/p_public.git/info/refs", one.path)
}

// The snapshot face rides the listener every client reaches, so it is the
// gateway's alone: a call vouched as the gateway with the shared secret.
// The kick the other way carries the console's signature (T218).
func TestTheSnapshotIsTheGatewaysAlone(t *testing.T) {
	w := newPassthroughWorld(t)
	const face = "/internal/authz/policy/v2"
	vouch := func(secret, user string) map[string]string {
		return map[string]string{"X-Banyan-Identity": auth.SignIdentity([]byte(secret), user, time.Now())}
	}
	for name, call := range map[string]struct {
		token  string
		header map[string]string
	}{
		"nobody":             {},
		"a client's PAT":     {token: w.tokens["root"]},
		"a user's signature": {header: vouch(passSecret, "root")},
		"another secret":     {header: vouch("k-another", auth.GatewayUser)},
	} {
		code, out, _ := w.send(t, http.MethodGet, face, call.token, "", call.header)
		assert.Equal(t, http.StatusForbidden, code, "%s: %v", name, out)
	}

	// The gateway's own call reads it: who is who, and where they stand.
	code, out, _ := w.send(t, http.MethodGet, face, "", "", vouch(passSecret, auth.GatewayUser))
	require.Equal(t, http.StatusOK, code, "%v", out)
	assert.ElementsMatch(t, []any{"root", auth.ConsoleUser}, out["admins"])
	assert.ElementsMatch(t, []any{"root", "owner", "alice", "carol", "dave", "rev"}, out["users"])
	repos, _ := out["repos"].(map[string]any)
	priv, _ := repos["p_private"].(map[string]any)
	require.NotNil(t, priv, "%v", repos)
	root, _ := priv["anchors"].(map[string]any)[""].(map[string]any)
	assert.Equal(t, map[string]any{"alice": "developer", "owner": "owner"}, root["members"])
	pub, _ := repos["p_public"].(map[string]any)
	assert.Equal(t, true, pub["public"], "%v", pub)

	// The kick the other way is signed as the console.
	code, out, _ = w.send(t, http.MethodPut, "/api/v1/repos/acme/private/members/dave", w.tokens["owner"], `{"role":"developer"}`, nil)
	require.Equal(t, http.StatusOK, code, "%v", out)
	kicks := w.crossed(t)
	require.Len(t, kicks, 1, "%+v", kicks)
	assert.Equal(t, arrived{method: "POST", path: "/internal/authz/refresh", vouched: auth.ConsoleUser, signed: true}, kicks[0])
}
