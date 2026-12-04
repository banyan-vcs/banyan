package api_test

// The web tier against the contract: the same three angles as the gateway,
// on a web tier booted in process over the in-process gateway.

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/webapp"
)

// newWeb boots a web tier over an in-process gateway: the standalone
// profile, a temp database and a one-file dist.
func newWeb(t *testing.T) http.Handler {
	t.Helper()
	mux, _ := newGateway(t)
	gw := httptest.NewServer(mux)
	t.Cleanup(gw.Close)
	db, err := webapp.OpenDB("sqlite:" + filepath.Join(t.TempDir(), "web.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	dist := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dist, "index.html"), []byte("<!doctype html><title>banyan</title>"), 0o644))
	return webapp.New(webapp.Options{Gateway: gw.URL, DistDir: dist, DB: db})
}

// webOps lists the documented web-tier operations.
func webOps(doc map[string]any) []operation {
	var out []operation
	for _, op := range operations(doc) {
		if op.Tier == "web" {
			out = append(out, op)
		}
	}
	return out
}

// webCall drives the web tier in process: a redirect is seen, not followed.
func webCall(web http.Handler, method, target string, body any, cookie string) *httptest.ResponseRecorder {
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(marshal(body))
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, "http://web"+target, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	rec := httptest.NewRecorder()
	web.ServeHTTP(rec, req)
	return rec
}

func marshal(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}

// isFlatEnvelope reports whether a body is the web tier's {"error": "..."}.
func isFlatEnvelope(rec *httptest.ResponseRecorder) bool {
	var v map[string]any
	if json.Unmarshal(rec.Body.Bytes(), &v) != nil {
		return false
	}
	_, ok := v["error"].(string)
	return ok
}

// TestContractWebOperationsReachAHandler: each documented web operation is
// routed. The dispatcher answers an unknown /api path with the default
// 404 page; a handler's own 404 is the flat JSON envelope.
func TestContractWebOperationsReachAHandler(t *testing.T) {
	web := newWeb(t)
	doc := loadContract(t)
	schemas := schemasOf(doc)
	for _, op := range webOps(doc) {
		where := strings.ToUpper(op.Method) + " " + op.Path
		t.Run(where, func(t *testing.T) {
			rec := send(web, requestFor(schemas, op, map[string]string{"provider": "no-such-provider", "id": "0123456789abcdef0123"}), "", "")
			require.NotEqual(t, http.StatusMethodNotAllowed, rec.Code, "%s answers 405", where)
			if anonymous(op.Op) {
				require.False(t, rec.Code == http.StatusNotFound && !isFlatEnvelope(rec), "%s is anonymous and must route: %q", where, rec.Body.String())
			} else {
				require.Equal(t, http.StatusUnauthorized, rec.Code, "%s: without a session the web tier answers 401, got %d: %s", where, rec.Code, rec.Body.String())
			}
		})
	}
}

// TestContractWebCoversTheServer: every /api path the dispatcher compares
// or prefixes against is a documented web path.
func TestContractWebCoversTheServer(t *testing.T) {
	file := "../internal/webapp/server.go"
	documented := map[string]bool{}
	for _, op := range webOps(loadContract(t)) {
		documented[op.Path] = true
	}
	equalities, prefixes := dispatchLiterals(t, file, "ServeHTTP")
	for _, lit := range equalities {
		if !strings.HasPrefix(lit, "/api/") {
			continue // /cli-auth is a page, not an operation
		}
		require.True(t, documented[lit], "%s is dispatched but not documented", lit)
	}
	for _, lit := range prefixes {
		if lit == "/api/v1/" {
			continue // the gateway proxy: those paths are the gateway tier's
		}
		found := false
		for path := range documented {
			found = found || strings.HasPrefix(path, lit)
		}
		require.True(t, found, "no documented web path under %s", lit)
	}
}

// dispatchLiterals reads ServeHTTP and answers the literals pathname is
// compared with, then the arguments of strings.HasPrefix or HasSuffix on it.
func dispatchLiterals(t *testing.T, file, fn string) (equalities, prefixes []string) {
	// The literal on the other side of a comparison with pathname.
	compared := func(n ast.Node) ast.Expr {
		e, ok := n.(*ast.BinaryExpr)
		if !ok || (e.Op != token.EQL && e.Op != token.NEQ) {
			return nil
		}
		for _, pair := range [][2]ast.Expr{{e.X, e.Y}, {e.Y, e.X}} {
			if id, ok := pair[0].(*ast.Ident); ok && id.Name == "pathname" {
				return pair[1]
			}
		}
		return nil
	}
	prefixed := func(n ast.Node) ast.Expr {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) < 2 {
			return nil
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "HasPrefix" || sel.Sel.Name == "HasSuffix") {
			if id, ok := call.Args[0].(*ast.Ident); ok && id.Name == "pathname" {
				return call.Args[1]
			}
		}
		return nil
	}
	return stringLiterals(t, file, fn, compared), stringLiterals(t, file, fn, prefixed)
}

// TestContractWebAnswersWhatTheIDLDeclares: the mode, the session, the CLI
// login handshake, an import job and a failure, each answer validated
// against its schema.
func TestContractWebAnswersWhatTheIDLDeclares(t *testing.T) {
	web := newWeb(t)
	doc := loadContract(t)
	schemas := schemasOf(doc)
	ops := map[string]operation{}
	for _, op := range webOps(doc) {
		ops[op.Method+" "+op.Path] = op
	}
	// check validates a JSON answer against the documented response.
	check := func(method, path, code string, rec *httptest.ResponseRecorder) {
		t.Helper()
		op := ops[method+" "+path]
		require.NotNil(t, op.Op, "%s %s is not documented", method, path)
		schema := lookup(op.Op, "responses", code, "content", "application/json", "schema")
		require.NotNil(t, schema, "%s %s does not document %s", method, path, code)
		if problems := validate(schemas, schema, bodyJSON(t, rec), strings.ToUpper(method)+" "+path); len(problems) != 0 {
			t.Errorf("%s %s does not match its schema:\n  %s", method, path, strings.Join(problems, "\n  "))
		}
	}
	must := func(method, target string, body any, cookie string, code int) *httptest.ResponseRecorder {
		t.Helper()
		rec := webCall(web, strings.ToUpper(method), target, body, cookie)
		require.Equal(t, code, rec.Code, "%s %s answered: %s", method, target, rec.Body.String())
		return rec
	}

	mode := must("get", "/api/mode", nil, "", 200)
	check("get", "/api/mode", "200", mode)

	login := must("post", "/api/login", map[string]any{"user": "boss", "password": "pw"}, "", 200)
	check("post", "/api/login", "200", login)
	var cookie string
	for _, c := range login.Result().Cookies() {
		cookie += c.Name + "=" + c.Value + "; "
	}
	require.NotEmpty(t, cookie, "login sets the session cookie")
	check("post", "/api/login", "401", must("post", "/api/login", map[string]any{"user": "boss", "password": "wrong"}, "", 401))

	check("get", "/api/session", "200", must("get", "/api/session", nil, cookie, 200))
	check("get", "/api/session", "401", must("get", "/api/session", nil, "", 401))
	check("get", "/api/gitlab-names", "200", must("get", "/api/gitlab-names", nil, cookie, 200))

	// The CLI login: approve, claim once, then the same id is pending again.
	const handshake = "0123456789abcdef0123"
	check("post", "/api/cli/approve", "200", must("post", "/api/cli/approve", map[string]any{"id": handshake, "label": "laptop"}, cookie, 200))
	check("post", "/api/cli/poll", "200", must("post", "/api/cli/poll", map[string]any{"id": handshake}, "", 200))
	check("post", "/api/cli/poll", "200", must("post", "/api/cli/poll", map[string]any{"id": handshake}, "", 200))
	check("get", "/api/cli/poll", "200", must("get", "/api/cli/poll?id="+handshake, nil, "", 200))
	check("post", "/api/cli/poll", "400", must("post", "/api/cli/poll", map[string]any{"id": "short"}, "", 400))

	// An import job: accepted at once, then listed. The remote refuses the
	// connection at once, so the job fails on its own; only the shapes
	// matter here.
	check("post", "/api/imports", "202", must("post", "/api/imports", map[string]any{
		"name": "imported", "url": "http://127.0.0.1:1/nope.git", "auth": map[string]any{"mode": "token", "token": "x"},
	}, cookie, http.StatusAccepted))
	check("get", "/api/imports", "200", must("get", "/api/imports", nil, cookie, 200))

	// Failures carry the flat envelope.
	check("post", "/api/imports", "400", must("post", "/api/imports", map[string]any{"url": "not-a-url"}, cookie, 400))
	check("get", "/api/auth/{provider}", "404", must("get", "/api/auth/no-such-provider", nil, "", 404))
	// A redirect carries no schema: the callback only sends the browser on
	// (with Go's one-line "Found" page as the body).
	callback := must("get", "/auth/callback?code=x&state=y", nil, "", http.StatusFound)
	require.Contains(t, callback.Header().Get("Location"), "/login?error=")
	start := must("get", "/api/auth/no-such-provider", nil, "", 404)
	require.True(t, isFlatEnvelope(start))

	check("post", "/api/logout", "200", must("post", "/api/logout", nil, cookie, 200))
}
