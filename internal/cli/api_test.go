package cli

// The API lane (docs/client/cli.md §5b): the root flags, BANYAN_TOKEN,
// client.call and the api / whoami / version commands. The servers here
// are scripted; their shapes copy the contract (api/gen/openapi.json),
// and whether the real server keeps those shapes is the contract tests'
// job under api/. The real stack gets its own run in integration/cli.

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/apitypes"
)

// seen is one request that reached a scripted server.
type seen struct {
	method, path, query string
	header              http.Header
	body                []byte
}

// fakeGateway records every request in order and answers from a table
// keyed "METHOD /path". A key that is missing answers the way the
// gateway's own mux does: a JSON envelope with NOT_FOUND.
type fakeGateway struct {
	mu    sync.Mutex
	seen  []seen
	table map[string]fakeAnswer
}

type fakeAnswer struct {
	status int
	ctype  string // "" is application/json
	body   string
	header map[string]string
}

func (f *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.seen = append(f.seen, seen{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Clone(), body})
	answer, ok := f.table[r.Method+" "+r.URL.Path]
	f.mu.Unlock()
	if !ok {
		answer = fakeAnswer{status: http.StatusNotFound, body: `{"error":{"code":"NOT_FOUND","message":"no such endpoint"}}`}
	}
	for k, v := range answer.header {
		w.Header().Set(k, v)
	}
	if answer.ctype == "" {
		answer.ctype = "application/json"
	}
	w.Header().Set("Content-Type", answer.ctype)
	w.WriteHeader(answer.status)
	_, _ = io.WriteString(w, answer.body)
}

// last is the newest request; requests is all of them.
func (f *fakeGateway) last() seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seen[len(f.seen)-1]
}

func (f *fakeGateway) requests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.seen)
}

// snapshot is a copy of every request so far. Assertions run on the copy:
// the lock is not held across a run, whose requests need it.
func (f *fakeGateway) snapshot() []seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seen(nil), f.seen...)
}

// newFake boots the scripted gateway and clears the credential channels:
// an empty config, no server or token in the environment. Each test then
// sets exactly what it means to exercise.
func newFake(t *testing.T, table map[string]fakeAnswer) (*fakeGateway, string) {
	t.Helper()
	t.Setenv("BANYAN_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("BANYAN_HOME", t.TempDir())
	t.Setenv("BANYAN_SERVER", "")
	t.Setenv("BANYAN_TOKEN", "")
	t.Setenv("BANYAN_USER", "")
	f := &fakeGateway{table: table}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv.URL
}

func run(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	var out, errb strings.Builder
	code := Run(args, &out, &errb)
	return out.String(), errb.String(), code
}

func basic(user, secret string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+secret))
}

// TestAPITokenFromTheEnvironment: BANYAN_TOKEN is a credential without a
// login. It rides as Basic — with BANYAN_USER when set, an empty name
// otherwise — ahead of a stored session, and behind a URL's own userinfo.
func TestAPITokenFromTheEnvironment(t *testing.T) {
	const whoami = `{"user":"alice","mustChange":false}`
	f, server := newFake(t, map[string]fakeAnswer{
		"GET /api/v1/auth/whoami":  {status: 200, body: whoami},
		"POST /api/v1/auth/tokens": {status: 200, body: `{"token":"banyan_x","hash":"h","scope":"write","expires":0}`},
	})
	putCred(server, credential{User: "bob", Token: "banyan_stored", Method: "web"}) // a logged-in session

	// Without the variable the stored session rides.
	t.Setenv("BANYAN_SERVER", server)
	_, errb, code := run(t, "whoami")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, basic("bob", "banyan_stored"), f.last().header.Get("Authorization"))

	// The variable wins over the store, and is never written into it.
	t.Setenv("BANYAN_TOKEN", "banyan_env")
	out, errb, code := run(t, "whoami")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "alice\n", out)
	assert.Equal(t, basic("", "banyan_env"), f.last().header.Get("Authorization"))
	t.Setenv("BANYAN_USER", "alice")
	_, errb, code = run(t, "whoami")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, basic("alice", "banyan_env"), f.last().header.Get("Authorization"))
	raw, err := os.ReadFile(filepath.Join(os.Getenv("BANYAN_CONFIG")))
	if err == nil {
		assert.NotContains(t, string(raw), "banyan_env", "the token stays in the environment")
	}
	assert.NotEqual(t, "banyan_env", credForHost(server).Token)

	// A clone URL's userinfo outranks both.
	t.Setenv("BANYAN_TOKEN", "banyan_env")
	flags = apiFlags{repo: "http://carol:pw@" + strings.TrimPrefix(server, "http://") + "/r/demo"}
	r, err := resolveRemote(t.TempDir(), true)
	require.NoError(t, err)
	assert.Equal(t, basic("carol", "pw"), r.client.authHeader)
	assert.False(t, r.client.envToken)
}

// TestAPIAnswerFormats: --json is the server's answer indented with every
// digit kept; --jq filters it (a string raw, one result per line).
func TestAPIAnswerFormats(t *testing.T) {
	const body = `{"iid":9007199254740993,"title":"a","items":[1,2],"nested":{"ok":true},"when":1762300000123}`
	f, server := newFake(t, map[string]fakeAnswer{
		"GET /api/v1/repos/demo/merge-requests/7": {status: 200, body: body},
	})
	t.Setenv("BANYAN_SERVER", server)

	out, errb, code := run(t, "--json", "api", "repos/demo/merge-requests/7")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "{\n  \"iid\": 9007199254740993,\n  \"title\": \"a\",\n  \"items\": [\n    1,\n    2\n  ],\n  \"nested\": {\n    \"ok\": true\n  },\n  \"when\": 1762300000123\n}\n", out)

	out, _, code = run(t, "--jq", ".nested", "api", "repos/demo/merge-requests/7")
	require.Equal(t, 0, code)
	assert.Equal(t, "{\"ok\":true}\n", out)
	out, _, _ = run(t, "--jq", ".iid", "api", "repos/demo/merge-requests/7")
	assert.Equal(t, "9007199254740993\n", out)
	out, _, _ = run(t, "--jq", ".title", "api", "repos/demo/merge-requests/7")
	assert.Equal(t, "a\n", out)
	out, _, _ = run(t, "--jq", ".items[] | . * 2", "api", "repos/demo/merge-requests/7")
	assert.Equal(t, "2\n4\n", out)
	out, _, _ = run(t, "--jq", ".missing", "api", "repos/demo/merge-requests/7")
	assert.Equal(t, "null\n", out)

	// A program that does not parse is a usage error BEFORE anything is
	// sent: a write must not go through and come back unprintable.
	sent := f.requests()
	out, errb, code = run(t, "--jq", ".items[", "api", "repos/demo/merge-requests/7")
	assert.Equal(t, 2, code)
	assert.Empty(t, out)
	assert.True(t, strings.HasPrefix(errb, "error: --jq:"), errb)
	assert.Equal(t, sent, f.requests())
}

func TestAPICommand(t *testing.T) {
	table := map[string]fakeAnswer{
		"GET /api/v1/repos":       {status: 200, body: `{"ok":true}`},
		"POST /api/v1/repos":      {status: 201, body: `{"ok":true}`},
		"POST /api/v1/refs":       {status: 200, body: `{"repo":"demo","refs":[{"name":"refs/heads/x","head":"abc"}]}`},
		"GET /api/v1/refs":        {status: 200, body: `{"repo":"demo","refs":[]}`},
		"GET /api/v1/diff":        {status: 200, ctype: "text/plain", body: "--- a\n+++ b\n"},
		"GET /api/v1/nope":        {status: 409, body: `{"error":{"code":"CONFLICT_REF_CAS","message":"timeline head moved","data":{"head":"def"}}}`},
		"GET /api/v1/forbidden":   {status: 403, body: `{"error":{"code":"FORBIDDEN","message":"read-scope credential"}}`},
		"GET /api/v1/auth/whoami": {status: 401, ctype: "text/plain", body: "authentication required\n"},
		"GET /api/v1/objects":     {status: 200, ctype: "application/octet-stream", body: "\x00\x01binary"},
		"GET /api/v1/proxy":       {status: 502, ctype: "text/html", body: "<html><body>bad gateway</body></html>"},
	}
	f, server := newFake(t, table)
	t.Setenv("BANYAN_SERVER", server)

	// A bare endpoint is relative to /api/v1; the answer prints indented.
	out, errb, code := run(t, "api", "repos")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "{\n  \"ok\": true\n}\n", out)
	assert.Equal(t, "GET", f.last().method)
	assert.Equal(t, "/api/v1/repos", f.last().path)
	assert.Empty(t, f.last().header.Get("Authorization"), "no credential at hand: the call is anonymous")

	// Fields make it a POST with a JSON body; -F types its values, and
	// the last spelling of a key wins. The method is said on stderr: one
	// path can answer GET and POST with two different operations.
	_, errb, code = run(t, "api", "refs", "-f", "repo=demo", "-F", "old=0", "-F", "old=1", "-F", "note=true")
	require.Equal(t, 0, code, errb)
	last := f.last()
	assert.Equal(t, "POST", last.method)
	assert.JSONEq(t, `{"repo":"demo","old":1,"note":true}`, string(last.body))
	assert.Equal(t, "application/json", last.header.Get("Content-Type"))
	assert.Equal(t, "api: sent as POST, because fields or --input were given; -X GET sends them as the query string\n", errb)

	// On an explicit GET the fields ride the query string instead, and
	// nothing is said about a method the caller chose.
	_, errb, code = run(t, "api", "-X", "GET", "refs", "-f", "repo=demo", "-F", "all=true")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "GET", f.last().method)
	assert.Equal(t, "all=true&repo=demo", f.last().query)
	assert.Empty(t, errb)

	// -F reads a file as text; --input sends a body's bytes verbatim,
	// with a header of its own.
	note := filepath.Join(t.TempDir(), "note.txt")
	require.NoError(t, os.WriteFile(note, []byte("from a file"), 0o644))
	_, errb, code = run(t, "api", "-F", "message=@"+note, "refs")
	require.Equal(t, 0, code, errb)
	assert.JSONEq(t, `{"message":"from a file"}`, string(f.last().body))
	body := filepath.Join(t.TempDir(), "body.json")
	require.NoError(t, os.WriteFile(body, []byte(`{"name":"demo"}`), 0o644))
	_, errb, code = run(t, "api", "-X", "POST", "--input", body, "-H", "X-Trace: 1", "repos")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, `{"name":"demo"}`, string(f.last().body))
	assert.Equal(t, "application/json", f.last().header.Get("Content-Type"))
	assert.Equal(t, "1", f.last().header.Get("X-Trace"))
	_, errb, code = run(t, "api", "-X", "POST", "--input", body, "-H", "Content-Type: text/plain", "repos")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "text/plain", f.last().header.Get("Content-Type"))

	// -i prints the status line and the headers first, as they ride the wire.
	table["GET /api/v1/repos"] = fakeAnswer{status: 200, body: `{"ok":true}`, header: map[string]string{"X-Request-Id": "abc"}}
	out, errb, code = run(t, "api", "-i", "repos")
	require.Equal(t, 0, code, errb)
	assert.True(t, strings.HasPrefix(out, "HTTP/1.1 200 OK\r\n"), out)
	assert.Contains(t, out, "X-Request-Id: abc\r\n")
	assert.Contains(t, out, "\r\n\r\n{\n  \"ok\": true\n}\n")

	// A text answer passes through untouched; so does a binary one.
	out, _, code = run(t, "api", "diff")
	require.Equal(t, 0, code)
	assert.Equal(t, "--- a\n+++ b\n", out)
	out, _, code = run(t, "api", "objects")
	require.Equal(t, 0, code)
	assert.Equal(t, "\x00\x01binary", out)

	// Failures keep the gateway's code and the usual exit codes: a 409
	// is a conflict (1), the rest is 2. The auth fence's plain text is
	// quoted as the message; an HTML page is not.
	out, errb, code = run(t, "api", "nope")
	assert.Equal(t, 1, code)
	assert.Empty(t, out)
	assert.Equal(t, "error: CONFLICT_REF_CAS: timeline head moved\n", errb)
	_, errb, code = run(t, "api", "forbidden")
	assert.Equal(t, 2, code)
	assert.Equal(t, "error: FORBIDDEN: read-scope credential\n", errb)
	_, errb, code = run(t, "api", "auth/whoami")
	assert.Equal(t, 2, code)
	assert.Equal(t, "error: HTTP_401: authentication required\n", errb)
	_, errb, code = run(t, "api", "proxy")
	assert.Equal(t, 2, code)
	assert.Equal(t, "error: HTTP_502: unexpected response\n", errb)
	_, errb, code = run(t, "api", "definitely/not/registered")
	assert.Equal(t, 2, code)
	assert.Equal(t, "error: NOT_FOUND: no such endpoint\n", errb)

	// Usage: a field without "=", a header without ":" and a missing
	// file are refused before anything is sent.
	sent := f.requests()
	_, errb, code = run(t, "api", "-f", "repo", "repos")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "want k=v")
	_, errb, code = run(t, "api", "-H", "broken", "repos")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "want 'Name: value'")
	_, errb, code = run(t, "api", "-F", "message=@/no/such/file.txt", "repos")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "no/such/file.txt")
	_, _, code = run(t, "api")
	assert.Equal(t, 2, code, "the endpoint is required")
	assert.Equal(t, sent, f.requests())
}

// TestAPIRepoFlag: -R is a name or a clone URL; the workspace answers
// for both flags when it belongs to the resolved server.
func TestAPIRepoFlag(t *testing.T) {
	_, server := newFake(t, nil)

	// A clone URL on -R names the server, the repo and the subtree — no
	// --server, no workspace, no environment.
	flags = apiFlags{repo: server + "/r/demo.git/tree/lib"}
	r, err := resolveRemote(t.TempDir(), true)
	require.NoError(t, err)
	assert.Equal(t, "demo", r.repo)
	assert.Equal(t, "/lib", r.sub)
	assert.Equal(t, server, r.server)
	assert.Nil(t, r.ws)

	// Userinfo on the URL is the credential, as on clone.
	flags = apiFlags{repo: "http://alice:pw@" + strings.TrimPrefix(server, "http://") + "/r/demo"}
	r, err = resolveRemote(t.TempDir(), true)
	require.NoError(t, err)
	assert.Equal(t, basic("alice", "pw"), r.client.authHeader)

	// --subtree overrides the URL's, in either spelling.
	for spelling, want := range map[string]string{"docs/intro/": "/docs/intro", "/docs": "/docs", "docs": "/docs"} {
		flags = apiFlags{repo: server + "/r/demo.git/tree/lib", sub: spelling}
		r, err = resolveRemote(t.TempDir(), true)
		require.NoError(t, err)
		assert.Equal(t, want, r.sub)
	}

	// A bare name is a repository only: the server still has to come
	// from somewhere, and a slash in the name is refused.
	flags = apiFlags{repo: "demo"}
	_, err = resolveRemote(t.TempDir(), true)
	assert.Error(t, err, "no server around")
	flags = apiFlags{repo: "a/b", server: server}
	_, err = resolveRemote(t.TempDir(), true)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "is not a repository name")
	flags = apiFlags{repo: "http://" + strings.TrimPrefix(server, "http://") + "/nope", server: server}
	_, err = resolveRemote(t.TempDir(), true)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "-R: bad repo in URL")

	// A workspace of that server: its repo and subtree are the defaults.
	ws := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".banyan"), 0o755))
	writeWS := func(server, repo, sub string) {
		cfg, _ := json.Marshal(wsConfig{Server: server, Repo: repo, Sub: sub, Branch: "main"})
		require.NoError(t, os.WriteFile(filepath.Join(ws, ".banyan", "config.json"), cfg, 0o644))
	}
	writeWS(server, "demo", "/lib")
	flags = apiFlags{}
	r, err = resolveRemote(ws, true)
	require.NoError(t, err)
	assert.Equal(t, server, r.server)
	assert.Equal(t, "demo", r.repo)
	assert.Equal(t, "/lib", r.sub)
	assert.NotNil(t, r.ws)
	assert.Equal(t, "main", r.branch())

	// --server elsewhere does not carry the workspace's repo over...
	flags = apiFlags{server: "http://elsewhere.invalid"}
	_, err = resolveRemote(ws, true)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no repository")
	// ...but the same server under another spelling is still its own.
	flags = apiFlags{server: server + "/"}
	r, err = resolveRemote(ws, true)
	require.NoError(t, err)
	assert.Equal(t, "demo", r.repo)
	assert.Equal(t, "main", r.branch(), "the workspace stays in view under another spelling of its server")

	// Another -R drops the workspace's subtree; the same name keeps it.
	flags = apiFlags{repo: "other"}
	r, err = resolveRemote(ws, true)
	require.NoError(t, err)
	assert.Equal(t, "other", r.repo)
	assert.Equal(t, "", r.sub)
	flags = apiFlags{repo: "demo"}
	r, err = resolveRemote(ws, true)
	require.NoError(t, err)
	assert.Equal(t, "/lib", r.sub)

	// A URL on -R and an explicit --server have to agree.
	flags = apiFlags{repo: server + "/r/demo", server: "http://elsewhere.invalid"}
	_, err = resolveRemote(ws, true)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "different servers")

	// BANYAN_SERVER is the third rung; the default host the last.
	t.Setenv("BANYAN_SERVER", server)
	flags = apiFlags{repo: "demo"}
	r, err = resolveRemote(t.TempDir(), true)
	require.NoError(t, err)
	assert.Equal(t, server, r.server)
	t.Setenv("BANYAN_SERVER", "")
	cfg := loadConfig()
	cfg.DefaultHost = server
	saveConfig(cfg)
	flags = apiFlags{repo: "demo"}
	r, err = resolveRemote(t.TempDir(), true)
	require.NoError(t, err)
	assert.Equal(t, server, r.server)
}

func TestAPINoServerIsAUsageError(t *testing.T) {
	_, _ = newFake(t, nil)
	out, errb, code := run(t, "api", "repos")
	assert.Equal(t, 2, code)
	assert.Empty(t, out)
	assert.Contains(t, errb, "no server")
	_, errb, code = run(t, "whoami")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "no server")
	_, errb, code = run(t, "api", "repos", "--server", "http://127.0.0.1:1")
	assert.Equal(t, 3, code, "a dead server is a network error, not a usage one")
	assert.Contains(t, errb, "network error:")
}

func TestAPIWhoamiAndVersion(t *testing.T) {
	_, server := newFake(t, map[string]fakeAnswer{
		"GET /api/v1/auth/whoami": {status: 200, body: `{"user":"alice","mustChange":true}`},
		"GET /api/v1/proto":       {status: 200, body: `{"proto":2,"server":"banyand","features":["objects-batch"]}`},
	})
	t.Setenv("BANYAN_SERVER", server)

	out, _, code := run(t, "whoami")
	require.Equal(t, 0, code)
	assert.Equal(t, "alice\n(the account must choose its own password at the next login)\n", out)

	out, _, code = run(t, "--json", "whoami")
	require.Equal(t, 0, code)
	assert.JSONEq(t, `{"user":"alice","mustChange":true}`, out)

	out, _, code = run(t, "version")
	require.Equal(t, 0, code)
	assert.Contains(t, out, "banyan devel (go")
	assert.Contains(t, out, "banyand proto 2 at "+server)

	out, errb, code := run(t, "version", "--json")
	require.Equal(t, 0, code, errb)
	var doc struct {
		Client buildInfo      `json:"client"`
		Server *serverVersion `json:"server"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &doc))
	assert.Equal(t, "devel", doc.Client.Version)
	assert.NotEmpty(t, doc.Client.Go)
	require.NotNil(t, doc.Server)
	assert.Equal(t, []string{"objects-batch"}, doc.Server.Features)

	out, _, code = run(t, "version", "--jq", ".client.go")
	require.Equal(t, 0, code)
	assert.Equal(t, currentBuild().Go+"\n", out)

	// No server at all: the client's version alone, still exit 0 and
	// without a note. An unreachable one is a note on stderr, still 0.
	t.Setenv("BANYAN_SERVER", "")
	out, errb, code = run(t, "version")
	require.Equal(t, 0, code, errb)
	assert.Contains(t, out, "banyan devel (go")
	assert.Empty(t, errb)
	t.Setenv("BANYAN_SERVER", "http://127.0.0.1:1")
	out, errb, code = run(t, "version")
	require.Equal(t, 0, code, errb)
	assert.Contains(t, out, "banyan devel (go")
	assert.Contains(t, errb, "unreachable")

	// --version on the root is the conventional short form.
	out, errb, code = run(t, "--version")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "banyan version "+currentBuild().Version+"\n", out)

	// --jq is validated here too.
	_, errb, code = run(t, "version", "--jq", "{bad")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, "error: --jq:")
}

// A 2xx answer that is not the JSON the command declares is an error under
// --json and --jq as well, naming the call: the raw bytes are not passed
// off as the answer.
func TestAPINonContractAnswerIsAnError(t *testing.T) {
	_, server := newFake(t, map[string]fakeAnswer{
		"GET /api/v1/auth/whoami": {status: 200, body: `not json`},
	})
	t.Setenv("BANYAN_SERVER", server)

	for _, args := range [][]string{{"whoami"}, {"--json", "whoami"}, {"--jq", ".user", "whoami"}} {
		out, errb, code := run(t, args...)
		assert.Equal(t, 2, code, args)
		assert.Empty(t, out, args)
		assert.Contains(t, errb, "GET /api/v1/auth/whoami: not the JSON the contract declares", args)
	}
}

func TestAPITokenHintOn401(t *testing.T) {
	_, server := newFake(t, map[string]fakeAnswer{
		"GET /api/v1/auth/whoami": {status: 401, ctype: "text/plain", body: "authentication required\n"},
	})
	t.Setenv("BANYAN_SERVER", server)

	// With BANYAN_TOKEN the hint points at the variable, not at login.
	t.Setenv("BANYAN_TOKEN", "banyan_stale")
	_, errb, code := run(t, "whoami")
	assert.Equal(t, 2, code)
	assert.Equal(t, "error: HTTP_401: authentication required — BANYAN_TOKEN was rejected: check the token, and BANYAN_USER when it is set\n", errb)

	// With a stored session it stays the re-login line.
	t.Setenv("BANYAN_TOKEN", "")
	putCred(server, credential{User: "bob", Token: "banyan_stored", Method: "web", Expires: time.Now().Add(time.Hour).Unix()})
	_, errb, code = run(t, "whoami")
	assert.Equal(t, 2, code)
	assert.Equal(t, "error: HTTP_401: authentication required — re-login: banyan login "+server+"\n", errb)
}

// TestAPICallDecodesTheContractTypes: call hands a generated type the
// wire names and keeps the raw bytes beside them; a struct goes out as
// JSON and []byte as octet-stream; a failure keeps the envelope's code.
func TestAPICallDecodesTheContractTypes(t *testing.T) {
	const body = `{"repo":"demo","refs":[{"name":"refs/heads/main","head":"abc"}]}`
	f, server := newFake(t, map[string]fakeAnswer{
		"GET /api/v1/refs":   {status: 200, body: body},
		"POST /api/v1/repos": {status: 201, body: `{"name":"demo","parent":""}`},
		"POST /api/v1/blob":  {status: 200, body: `{"oid":"abc"}`},
		"POST /api/v1/refs":  {status: 409, body: `{"error":{"code":"CONFLICT_REF_CAS","message":"timeline head moved","data":{"head":"def"}}}`},
		"GET /api/v1/text":   {status: 200, ctype: "text/plain", body: "not json"},
	})
	c := newClient(server)

	var refs apitypes.ListRefsResponse
	res, err := c.call(http.MethodGet, "/api/v1/refs?repo=demo", nil, &refs)
	require.NoError(t, err)
	assert.Equal(t, "demo", refs.Repo)
	require.Len(t, refs.Refs, 1)
	assert.Equal(t, apitypes.Ref{Name: "refs/heads/main", Head: "abc"}, refs.Refs[0])
	assert.Equal(t, body, string(res.body))

	// A struct goes out as JSON; a 201 is a success like 200.
	var created apitypes.CreateRepoResponse
	_, err = c.call(http.MethodPost, "/api/v1/repos", apitypes.CreateRepoRequest{Name: "demo"}, &created)
	require.NoError(t, err)
	assert.Equal(t, "demo", created.Name)
	assert.Equal(t, "", created.Parent)
	assert.Equal(t, "application/json", f.last().header.Get("Content-Type"))
	assert.JSONEq(t, `{"name":"demo"}`, string(f.last().body))

	// A body that is not the declared JSON is an error naming the call,
	// not a silent zero value; the raw text is still there for --json.
	_, err = c.call(http.MethodGet, "/api/v1/text", nil, &refs)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "GET /api/v1/text: not the JSON the contract declares")
	res, err = c.call(http.MethodGet, "/api/v1/text", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "not json", string(res.body))

	// A failure is an *apiError with the envelope's code, so cmdErr maps
	// a 409 to exit 1 and the rest to 2.
	var buf strings.Builder
	_, err = c.call(http.MethodPost, "/api/v1/refs", map[string]string{"repo": "demo"}, nil)
	require.Error(t, err)
	var api *apiError
	require.ErrorAs(t, err, &api)
	assert.Equal(t, "CONFLICT_REF_CAS", api.Code)
	assert.Equal(t, 409, api.Status)
	assert.Equal(t, 1, cmdErr(&buf, err))
	assert.Equal(t, "error: CONFLICT_REF_CAS: timeline head moved\n", buf.String())
}

// fileFake is a scripted repository for the file family's write path: a
// default branch at one head, the registry that names it, the account the
// credential belongs to, and whatever the commit operation is told to
// answer.
func fileFake(t *testing.T, commitStatus int, commitBody string) (*fakeGateway, string) {
	t.Helper()
	head := strings.Repeat("a", 40)
	return newFake(t, map[string]fakeAnswer{
		"GET /api/v1/refs":             {status: 200, body: `{"repo":"demo","refs":[{"name":"HEAD","head":"` + head + `"},{"name":"refs/heads/main","head":"` + head + `"}]}`},
		"GET /api/v1/repos":            {status: 200, body: `{"repos":[{"id":"demo","defaultBranch":"main","algorithm":"sha1"}]}`},
		"GET /api/v1/auth/whoami":      {status: 200, body: `{"user":"alice","mustChange":false}`},
		"POST /api/v1/objects/content": {status: 200, body: `{"ok":true}`},
		"POST /api/v1/refs":            {status: 200, body: `{"ok":true}`},
		"POST /api/v1/commit":          {status: commitStatus, body: commitBody},
	})
}

// TestFileWriteConflictHint: a base that moved is a conflict — exit 1 —
// and the hint says what to do about it.
func TestFileWriteConflictHint(t *testing.T) {
	f, server := fileFake(t, 409, `{"error":{"code":"CONFLICT_BASE_MOVED","message":"base moved","data":{"head":"`+strings.Repeat("b", 40)+`"}}}`)
	t.Setenv("BANYAN_SERVER", server)
	local := filepath.Join(t.TempDir(), "x.txt")
	require.NoError(t, os.WriteFile(local, []byte("x\n"), 0o644))

	out, errb, code := run(t, "-R", "demo", "file", "put", "x.txt="+local, "-m", "add x")
	assert.Equal(t, 1, code)
	assert.Empty(t, out)
	assert.Contains(t, errb, "error: CONFLICT_BASE_MOVED: base moved")
	assert.Contains(t, errb, "hint: the branch moved since it was read")

	// A removal uploads nothing: the blob store is not asked.
	before := f.requests()
	_, _, code = run(t, "-R", "demo", "file", "rm", "y.txt", "-m", "rm y")
	assert.Equal(t, 1, code)
	sawUpload := false
	f.mu.Lock()
	for _, s := range f.seen[before:] {
		sawUpload = sawUpload || s.path == "/api/v1/objects/content"
	}
	f.mu.Unlock()
	assert.False(t, sawUpload)

	// A missing message is a usage error; nothing is sent at all.
	sent := f.requests()
	_, errb, code = run(t, "-R", "demo", "file", "put", "x.txt="+local)
	assert.Equal(t, 2, code)
	assert.Equal(t, sent, f.requests(), errb)
}

// TestFileWriteCreatesTheBranch: a -b branch that does not exist is
// created at the default head before the commit, and the note says so.
func TestFileWriteCreatesTheBranch(t *testing.T) {
	f, server := fileFake(t, 200, `{"head":"`+strings.Repeat("c", 40)+`","rootView":"`+strings.Repeat("c", 40)+`","tree":"`+strings.Repeat("d", 40)+`"}`)
	t.Setenv("BANYAN_SERVER", server)
	local := filepath.Join(t.TempDir(), "x.txt")
	require.NoError(t, os.WriteFile(local, []byte("x\n"), 0o644))

	out, errb, code := run(t, "-R", "demo", "file", "put", "x.txt="+local, "-m", "on new", "-b", "newbr")
	require.Zero(t, code, errb)
	assert.Equal(t, "note: created branch newbr at aaaaaaaa\n", errb)
	assert.Equal(t, "committed cccccccc on newbr (1 change(s))\n", out)

	// The order on the wire: the branch first (old zero), then the commit
	// with that head as its base and the new branch as its target. The
	// registry is asked once — its hash algorithm is kept for the blobs —
	// and the account once, for the author.
	sent := f.snapshot()
	var paths []string
	for _, s := range sent {
		paths = append(paths, s.method+" "+s.path)
	}
	assert.Equal(t, []string{"GET /api/v1/refs", "GET /api/v1/repos", "POST /api/v1/refs", "POST /api/v1/objects/content", "GET /api/v1/auth/whoami", "POST /api/v1/commit"}, paths)
	for _, s := range sent {
		switch s.path {
		case "/api/v1/refs":
			if s.method == "POST" {
				assert.JSONEq(t, `{"repo":"demo","name":"refs/heads/newbr","old":"","new":"`+strings.Repeat("a", 40)+`"}`, string(s.body))
			}
		case "/api/v1/commit":
			var req struct {
				Base   string `json:"base"`
				Branch string `json:"branch"`
				Author struct {
					Name  string `json:"name"`
					Email string `json:"email"`
				} `json:"author"`
				Changes []struct {
					Path string  `json:"path"`
					Blob *string `json:"blob"`
				} `json:"changes"`
			}
			require.NoError(t, json.Unmarshal(s.body, &req))
			assert.Equal(t, strings.Repeat("a", 40), req.Base)
			assert.Equal(t, "newbr", req.Branch)
			assert.Equal(t, "alice", req.Author.Name, "authored as the account the credential belongs to")
			assert.Equal(t, "alice@banyan.local", req.Author.Email)
			require.Len(t, req.Changes, 1)
			assert.Equal(t, "x.txt", req.Changes[0].Path)
			require.NotNil(t, req.Changes[0].Blob)
			assert.Equal(t, "587be6b4c3f93f93c489c0111bba5596147a26cb", *req.Changes[0].Blob, "the blob of \"x\n\", hashed by the client")
		}
	}

	// --json is the server's answer; the notes stay on stderr.
	out, errb, code = run(t, "-R", "demo", "--json", "file", "put", "x.txt="+local, "-m", "again", "-b", "another")
	require.Zero(t, code, errb)
	assert.JSONEq(t, `{"head":"`+strings.Repeat("c", 40)+`","rootView":"`+strings.Repeat("c", 40)+`","tree":"`+strings.Repeat("d", 40)+`"}`, out)
	assert.Contains(t, errb, "note: created branch another")
}

// TestFileWriteOnAnEmptyRepository: the first commit is the default
// branch's — a -b name gives way with a note — and it creates no branch:
// there is nothing to branch from, and the commit takes a zero base.
func TestFileWriteOnAnEmptyRepository(t *testing.T) {
	head := strings.Repeat("c", 40)
	// No ref write is scripted: one on the wire answers 404 and fails the run.
	f, server := newFake(t, map[string]fakeAnswer{
		"GET /api/v1/refs":             {status: 200, body: `{"repo":"demo","refs":[]}`},
		"GET /api/v1/repos":            {status: 200, body: `{"repos":[{"id":"demo","defaultBranch":"main","algorithm":"sha1"}]}`},
		"GET /api/v1/auth/whoami":      {status: 200, body: `{"user":"alice","mustChange":false}`},
		"POST /api/v1/objects/content": {status: 200, body: `{"ok":true}`},
		"POST /api/v1/commit":          {status: 200, body: `{"head":"` + head + `","rootView":"` + head + `","tree":"` + strings.Repeat("d", 40) + `"}`},
	})
	t.Setenv("BANYAN_SERVER", server)
	local := filepath.Join(t.TempDir(), "x.txt")
	require.NoError(t, os.WriteFile(local, []byte("x\n"), 0o644))

	out, errb, code := run(t, "-R", "demo", "file", "put", "x.txt="+local, "-m", "first", "-b", "feat")
	require.Zero(t, code, errb)
	assert.Equal(t, "note: demo is empty, so the commit lands on its default branch main\n", errb)
	assert.Equal(t, "committed cccccccc on main (1 change(s))\n", out)
	var paths []string
	for _, s := range f.snapshot() {
		paths = append(paths, s.method+" "+s.path)
	}
	assert.Equal(t, []string{"GET /api/v1/refs", "GET /api/v1/repos", "POST /api/v1/objects/content", "GET /api/v1/auth/whoami", "POST /api/v1/commit"}, paths)
	assert.JSONEq(t, `{"repo":"demo","base":"","branch":"main","message":"first","changes":[{"path":"x.txt","blob":"587be6b4c3f93f93c489c0111bba5596147a26cb"}],"author":{"name":"alice","email":"alice@banyan.local"}}`,
		string(f.last().body))
}

// TestFileWriteAuthor: the flags win field by field, and a server that
// cannot name the account leaves the workspace commands' default.
func TestFileWriteAuthor(t *testing.T) {
	head := strings.Repeat("c", 40)
	local := filepath.Join(t.TempDir(), "x.txt")
	require.NoError(t, os.WriteFile(local, []byte("x\n"), 0o644))
	authorOf := func(f *fakeGateway) string {
		t.Helper()
		var req struct {
			Author struct {
				Name  string `json:"name"`
				Email string `json:"email"`
			} `json:"author"`
		}
		require.NoError(t, json.Unmarshal(f.last().body, &req))
		return req.Author.Name + " <" + req.Author.Email + ">"
	}

	// No whoami is scripted: the account cannot be read, and $USER stands.
	f, server := newFake(t, map[string]fakeAnswer{
		"GET /api/v1/refs":             {status: 200, body: `{"repo":"demo","refs":[{"name":"HEAD","head":"` + head + `"},{"name":"refs/heads/main","head":"` + head + `"}]}`},
		"GET /api/v1/repos":            {status: 200, body: `{"repos":[{"id":"demo","defaultBranch":"main","algorithm":"sha1"}]}`},
		"POST /api/v1/objects/content": {status: 200, body: `{"ok":true}`},
		"POST /api/v1/commit":          {status: 200, body: `{"head":"` + head + `"}`},
	})
	t.Setenv("BANYAN_SERVER", server)
	name, email := defaultAuthor()
	_, errb, code := run(t, "-R", "demo", "file", "put", "x.txt="+local, "-m", "no account")
	require.Zero(t, code, errb)
	assert.Equal(t, name+" <"+email+">", authorOf(f))

	// One flag: that field is the flag's, the other the account's. Both
	// flags: the account is not asked at all.
	f, server = fileFake(t, 200, `{"head":"`+head+`"}`)
	t.Setenv("BANYAN_SERVER", server)
	_, errb, code = run(t, "-R", "demo", "file", "put", "x.txt="+local, "-m", "a name only", "--name", "Lane Author")
	require.Zero(t, code, errb)
	assert.Equal(t, "Lane Author <alice@banyan.local>", authorOf(f))
	before := f.requests()
	_, errb, code = run(t, "-R", "demo", "file", "put", "x.txt="+local, "-m", "both", "--name", "Lane Author", "--email", "lane@example.org")
	require.Zero(t, code, errb)
	assert.Equal(t, "Lane Author <lane@example.org>", authorOf(f))
	asked := false
	for _, s := range f.snapshot()[before:] {
		asked = asked || s.path == "/api/v1/auth/whoami"
	}
	assert.False(t, asked, "nothing to ask: both fields were given")
}

// TestJQOverBytes: an answer that is not JSON — a diff — passes through
// as it is, and under --jq the program runs over it as one string.
func TestJQOverBytes(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	_, server := newFake(t, map[string]fakeAnswer{
		"GET /api/v1/refs": {status: 200, body: `{"repo":"demo","refs":[{"name":"refs/heads/a","head":"` + a + `"},{"name":"refs/heads/b","head":"` + b + `"}]}`},
		"GET /api/v1/diff": {status: 200, ctype: "text/plain", body: "+a\n+b\n"},
	})
	t.Setenv("BANYAN_SERVER", server)

	out, errb, code := run(t, "-R", "demo", "diff", "a", "b")
	require.Zero(t, code, errb)
	assert.Equal(t, "+a\n+b\n", out)
	out, errb, code = run(t, "-R", "demo", "diff", "a", "b", "--jq", "length")
	require.Zero(t, code, errb)
	assert.Equal(t, "6\n", out)
	out, errb, code = run(t, "-R", "demo", "diff", "a", "b", "--jq", `split("\n") | .[1]`)
	require.Zero(t, code, errb)
	assert.Equal(t, "+b\n", out)
}
