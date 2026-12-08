package api_test

// The gateway tier against the contract: forward (every documented
// operation reaches a handler), reverse (every registered pattern and
// every sub-route the hand-written routers dispatch on is documented) and
// conformance (what a seeded repository answers validates against the
// documented schemas).

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/gitaly"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/rpc"
	"github.com/banyan-vcs/banyan/internal/storage"
)

const rpcDir = "../internal/rpc"

// newAPI is the JSON front-end the way banyand composes it — the diff and
// blame engines injected (internal/rpc does not import internal/gitaly).
// Auth is the caller's business.
func newAPI(ms meta.MetaStore, objects *storage.ObjectService) *rpc.Server {
	s := rpc.NewServer(ms, objects, model.SHA1)
	s.DiffBlame = gitaly.Engines(ms, objects, model.SHA1, s.Svc)
	return s
}

// newGateway boots the gateway in process on the production metadata plane
// (SQLite), so every optional store exists, with the production auth stack:
// TokenPolicy over the static table, which also owns the account table.
func newGateway(t *testing.T) (*http.ServeMux, *meta.SQLMetaStore) {
	t.Helper()
	ms, err := meta.NewSQLiteMetaStore(filepath.Join(t.TempDir(), "meta.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ms.Close() })
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	s := newAPI(ms, objects)
	static := &auth.StaticPolicy{Users: map[string]string{"alice": "pw", "bob": "pw", "boss": "pw"}, Admins: []string{"boss"}}
	static.UserSource = ms
	s.Auth = &auth.TokenPolicy{Inner: static, Tokens: ms}
	mux := http.NewServeMux()
	s.Register(mux)
	return mux, ms
}

// unknownValues name nothing that exists. A probe carrying them must still
// reach a handler, which then answers for itself.
var unknownValues = map[string]string{
	"repo": "no-such-repo", "iid": "1", "id": "1", "hash": "0", "name": "no-such-name",
	"branch": "no-such-branch", "path": "no/such/file", "oid": strings.Repeat("0", 40),
	"rev": "main", "sub": "", "limit": "5", "from": "", "to": "", "state": "open", "all": "",
	"user": "no-such-user", "fingerprint": "no-such-fingerprint",
}

// TestContractGatewayOperationsReachAHandler is the forward angle: each
// documented method and path is routed. The probe carries names that do
// not exist, so the handler's own answer is a 404 envelope or a refusal.
// Three answers mean the document describes a route the server lacks: the
// mux's own 404 (plain text), the catch-all's for a path no operation owns
// (an envelope too, told apart by its words) and a handler's "want ..." 404
// (no such sub-route).
func TestContractGatewayOperationsReachAHandler(t *testing.T) {
	mux, _ := newGateway(t)
	unowned := send(mux, httptest.NewRequest(http.MethodGet, "/api/v1/no/such/route", nil), "", "").Body.String()
	doc := loadContract(t)
	schemas := schemasOf(doc)
	for _, op := range operations(doc) {
		if op.Tier != "gateway" {
			continue
		}
		where := strings.ToUpper(op.Method) + " " + op.Path
		t.Run(where, func(t *testing.T) {
			rec := send(mux, requestFor(schemas, op, unknownValues), "alice", "pw")
			require.NotEqual(t, http.StatusMethodNotAllowed, rec.Code, "%s answers 405: %s", where, rec.Body.String())
			if rec.Code == http.StatusNotFound {
				require.True(t, isEnvelope(rec), "%s: the mux has no route for it: %q", where, rec.Body.String())
				require.NotEqual(t, unowned, rec.Body.String(), "%s: no handler owns it, the catch-all answered", where)
				var body map[string]any
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
				msg, _ := lookup(body, "error", "message").(string)
				require.NotContains(t, msg, "want ", "%s: the handler has no sub-route here: %q", where, msg)
			}
			anon := send(mux, requestFor(schemas, op, unknownValues), "", "")
			if anonymous(op.Op) {
				require.NotEqual(t, http.StatusNotFound, anon.Code, "%s is anonymous and must route without credentials", where)
			} else {
				require.Equal(t, http.StatusUnauthorized, anon.Code, "%s: without credentials the gateway answers 401, got %d: %s", where, anon.Code, anon.Body.String())
			}
		})
	}
}

// TestContractGatewayNeverAnswersInternal asks every gateway operation for
// names that do not exist, twice: with credentials, and on a server that
// has no auth service. Whatever a handler answers to that is its own — a
// 404, a 400, a 409, the 501 of an auth endpoint. 500 INTERNAL is a bug:
// an error nobody translated, a nil dereference. On the second server the
// dereference is a panic, caught here as one; on the wire it only ever
// showed as a dropped connection, which no plane turns into a status.
func TestContractGatewayNeverAnswersInternal(t *testing.T) {
	authed, _ := newGateway(t)
	ms := meta.NewMemoryMetaStore()
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	off := http.NewServeMux()
	newAPI(ms, objects).Register(off) // no Auth: authorization is off

	schemas := schemasOf(loadContract(t))
	for _, op := range operations(loadContract(t)) {
		if op.Tier != "gateway" {
			continue
		}
		where := strings.ToUpper(op.Method) + " " + op.Path
		t.Run(where, func(t *testing.T) {
			for _, plane := range []struct {
				name string
				h    http.Handler
				user string
			}{
				{"with credentials", authed, "alice"},
				{"authorization off", off, ""},
			} {
				var rec *httptest.ResponseRecorder
				require.NotPanics(t, func() { rec = send(plane.h, requestFor(schemas, op, unknownValues), plane.user, "pw") }, "%s, %s", where, plane.name)
				require.NotEqual(t, http.StatusInternalServerError, rec.Code, "%s, %s: %s", where, plane.name, rec.Body.String())
			}
		})
	}
}

// TestContractGatewayCoversTheServer is the reverse angle: what the server
// registers and dispatches on is in the document. net/http offers no list
// of a ServeMux's patterns, so the registrations are read from the two
// functions that make them.
func TestContractGatewayCoversTheServer(t *testing.T) {
	_, _ = newGateway(t)
	documented := map[string]bool{}
	for _, op := range operations(loadContract(t)) {
		if op.Tier == "gateway" {
			documented[op.Path] = true
		}
	}
	// under answers whether a documented path is exactly prefix or lies
	// below it.
	under := func(prefix string) bool {
		for path := range documented {
			if path == prefix || strings.HasPrefix(path, prefix+"/") {
				return true
			}
		}
		return false
	}

	var patterns []string
	patterns = append(patterns, registeredPatterns(t, rpcDir+"/server.go", "Register")...)
	patterns = append(patterns, registeredPatterns(t, rpcDir+"/openapi.go", "registerContract")...)
	require.Greater(t, len(patterns), 30, "the scan must find the registrations")
	for _, pattern := range patterns {
		if !strings.HasPrefix(pattern, "/api/v1") {
			continue // the git surface and the internal plane are not in the contract
		}
		if strings.HasSuffix(pattern, "/") {
			require.True(t, under(pattern[:len(pattern)-1]), "no documented path under the registered pattern %s", pattern)
		} else {
			require.True(t, documented[pattern], "%s is registered but not documented", pattern)
		}
	}

	// The hand-written routers: the sub-routes they dispatch on.
	for _, s := range mapKeyLiterals(t, rpcDir+"/repos.go", "repoSubRoutes") {
		require.True(t, under("/api/v1/repos/{repo}/"+s), "repos/%s is dispatched but not documented", s)
	}
	for _, s := range comparedSegments(t, rpcDir+"/mergerequests.go", "handleMergeRequests", "rest", 1) {
		require.True(t, under("/api/v1/repos/{repo}/merge-requests/{iid}/"+s), "merge-requests/<iid>/%s is dispatched but not documented", s)
	}
	for _, s := range comparedSegments(t, rpcDir+"/mergerequests.go", "handleMergeRequests", "rest", 3) {
		require.True(t, under("/api/v1/repos/{repo}/merge-requests/{iid}/comments/{id}/"+s), "merge-requests/<iid>/comments/<id>/%s is dispatched but not documented", s)
	}
	for _, s := range suffixArguments(t, rpcDir+"/groups.go", "handleGroupSub") {
		require.True(t, under("/api/v1/groups/{name}"+s), "groups/<name>%s is dispatched but not documented", s)
	}
}

// mapKeyLiterals answers the string keys of a package-level map literal.
func mapKeyLiterals(t *testing.T, file, varName string) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	require.NoError(t, err)
	var out []string
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if name.Name != varName || i >= len(vs.Values) {
					continue
				}
				cl, ok := vs.Values[i].(*ast.CompositeLit)
				require.True(t, ok, "%s is not a composite literal", varName)
				for _, elt := range cl.Elts {
					kv, ok := elt.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					if lit, ok := kv.Key.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						s, err := strconv.Unquote(lit.Value)
						require.NoError(t, err)
						out = append(out, s)
					}
				}
			}
		}
	}
	require.NotEmpty(t, out, "no keys found in %s (%s)", varName, file)
	sort.Strings(out)
	return out
}

// registeredPatterns answers the patterns a function hands to
// mux.HandleFunc or mux.Handle: the source is the only list there is.
func registeredPatterns(t *testing.T, file, fn string) []string {
	return stringLiterals(t, file, fn, func(n ast.Node) ast.Expr {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return nil
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "HandleFunc" || sel.Sel.Name == "Handle") {
			return call.Args[0]
		}
		return nil
	})
}

// comparedSegments answers the string literals an index of base is compared
// against inside a handler: the sub-routes a hand-written router dispatches
// on.
func comparedSegments(t *testing.T, file, fn, base string, index int) []string {
	// The literal on the other side of base[index] == "lit".
	compared := func(expr, other ast.Expr) ast.Expr {
		idx, ok := expr.(*ast.IndexExpr)
		if !ok {
			return nil
		}
		if id, ok := idx.X.(*ast.Ident); !ok || id.Name != base {
			return nil
		}
		lit, ok := idx.Index.(*ast.BasicLit)
		if !ok || lit.Kind != token.INT {
			return nil
		}
		if n, err := strconv.Atoi(lit.Value); err != nil || n != index {
			return nil
		}
		if str, ok := other.(*ast.BasicLit); ok && str.Kind == token.STRING {
			return str
		}
		return nil
	}
	out := stringLiterals(t, file, fn, func(n ast.Node) ast.Expr {
		bin, ok := n.(*ast.BinaryExpr)
		if !ok || (bin.Op != token.EQL && bin.Op != token.NEQ) {
			return nil
		}
		if lit := compared(bin.X, bin.Y); lit != nil {
			return lit
		}
		return compared(bin.Y, bin.X)
	})
	sort.Strings(out)
	return out
}

// suffixArguments answers the string literals a handler passes to
// strings.CutSuffix or strings.HasSuffix: the sub-routes cut off a name.
func suffixArguments(t *testing.T, file, fn string) []string {
	return stringLiterals(t, file, fn, func(n ast.Node) ast.Expr {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return nil
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "CutSuffix" || sel.Sel.Name == "HasSuffix") {
			return call.Args[len(call.Args)-1]
		}
		return nil
	})
}

// fixture is a seeded gateway plus the ids the seeded data carries.
type fixture struct {
	t    *testing.T
	mux  *http.ServeMux
	ms   *meta.SQLMetaStore
	doc  map[string]any
	ops  map[string]operation
	vals map[string]string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	mux, ms := newGateway(t)
	f := &fixture{t: t, mux: mux, ms: ms, doc: loadContract(t), ops: map[string]operation{}, vals: map[string]string{
		"repo": "demo", "iid": "1", "id": "1", "branch": "main", "name": "team", "path": "README.md",
		"rev": "main", "sub": "", "limit": "5", "from": "", "to": "", "state": "", "all": "",
	}}
	for _, op := range operations(f.doc) {
		f.ops[op.Method+" "+op.Path] = op
	}
	return f
}

// call sends one documented operation with the fixture's values, the
// overrides and the body given, and checks the answer against the
// document: the status must be the documented success and the body must
// validate. It answers the decoded body.
func (f *fixture) call(method, path string, body any, user string, override map[string]string) map[string]any {
	f.t.Helper()
	op, ok := f.ops[method+" "+path]
	require.True(f.t, ok, "%s %s is not documented", method, path)
	where := strings.ToUpper(method) + " " + path + " as " + user
	values := map[string]string{}
	for k, v := range f.vals {
		values[k] = v
	}
	for k, v := range override {
		values[k] = v
	}
	target := concrete(op.Path, values)
	if q := requestFor(schemasOf(f.doc), op, values).URL.RawQuery; q != "" {
		target += "?" + q
	}
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(f.t, err)
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(strings.ToUpper(method), "http://contract"+target, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := send(f.mux, req, user, "pw")
	require.Equal(f.t, successCode(op.Op), strconv.Itoa(rec.Code), "%s answered: %s", where, rec.Body.String())
	f.checkBody(op, rec, where)
	if isJSON(rec) {
		return bodyJSON(f.t, rec).(map[string]any)
	}
	return nil
}

// checkBody validates one successful answer against the operation's schema,
// or, for a raw response, its media type.
func (f *fixture) checkBody(op operation, rec *httptest.ResponseRecorder, where string) {
	f.t.Helper()
	code := successCode(op.Op)
	content, _ := lookup(op.Op, "responses", code, "content").(map[string]any)
	require.Len(f.t, content, 1, where+": one media type on %s", code)
	for media, mediaType := range content {
		if media == "application/json" {
			require.True(f.t, isJSON(rec), where+": Content-Type %q, want application/json; body %q", rec.Header().Get("Content-Type"), rec.Body.String())
			schema := mediaType.(map[string]any)["schema"]
			if problems := validate(schemasOf(f.doc), schema, bodyJSON(f.t, rec), where); len(problems) != 0 {
				f.t.Errorf("%s does not match its schema:\n  %s", where, strings.Join(problems, "\n  "))
			}
			continue
		}
		require.True(f.t, strings.HasPrefix(rec.Header().Get("Content-Type"), media), "%s: Content-Type %q, want %s", where, rec.Header().Get("Content-Type"), media)
		require.NotEmpty(f.t, rec.Body.Bytes(), "%s: an empty %s body", where, media)
	}
}

// isJSON reports whether the response says it is JSON.
func isJSON(rec *httptest.ResponseRecorder) bool {
	return strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json")
}

// TestContractGatewayAnswersWhatTheIDLDeclares is the conformance angle: a
// seeded repository is read through every documented read, and the writes
// that seeded it were checked on the way. Every answer validates against
// its schema, strictly: an undeclared field is a failure.
func TestContractGatewayAnswersWhatTheIDLDeclares(t *testing.T) {
	auth.BcryptCost = bcrypt.MinCost
	t.Cleanup(func() { auth.BcryptCost = bcrypt.DefaultCost })
	f := newFixture(t)

	// The repository and three commits across branches.
	f.call("post", "/api/v1/repos", map[string]any{"name": "demo"}, "boss", nil)
	readme := "hello, contract\n"
	readmeOID := string(model.ObjectOID(model.BlobType, []byte(readme), model.SHA1))
	f.put("demo", map[string]string{"README.md": readme})
	h1 := f.commit("boss", map[string]any{"repo": "demo", "base": "", "message": "seed", "changes": []any{map[string]any{"path": "README.md", "blob": readmeOID}}})
	f.put("demo", map[string]string{"docs/guide.md": "guide\n"})
	h2 := f.commit("boss", map[string]any{"repo": "demo", "base": h1, "message": "docs", "changes": []any{map[string]any{"path": "docs/guide.md", "blob": f.oidOf("guide\n")}}})
	for _, branch := range []string{"dev", "feature", "wip"} {
		f.call("post", "/api/v1/refs", map[string]any{"repo": "demo", "name": "refs/heads/" + branch, "old": "", "new": h2}, "boss", nil)
	}
	f.put("demo", map[string]string{"docs/dev.txt": "dev\n", "docs/feature.txt": "feature\n", "docs/wip.txt": "wip\n"})
	h3 := f.commit("boss", map[string]any{"repo": "demo", "branch": "dev", "base": h2, "message": "dev", "changes": []any{map[string]any{"path": "docs/dev.txt", "blob": f.oidOf("dev\n")}}})
	h4 := f.commit("boss", map[string]any{"repo": "demo", "branch": "feature", "base": h2, "message": "feature", "changes": []any{map[string]any{"path": "docs/feature.txt", "blob": f.oidOf("feature\n")}}})
	f.commit("boss", map[string]any{"repo": "demo", "branch": "wip", "base": h2, "message": "wip", "changes": []any{map[string]any{"path": "docs/wip.txt", "blob": f.oidOf("wip\n")}}})
	f.call("post", "/api/v1/refs", map[string]any{"repo": "demo", "name": "refs/tags/v1", "old": "", "new": h1}, "boss", nil)
	f.call("post", "/api/v1/refs", map[string]any{"repo": "demo", "name": "refs/tags/v1.1", "old": "", "new": h4}, "boss", nil)

	// Merge requests: one open with a discussion and an approval, one
	// merged through the approval gate, one closed.
	for i, source := range []string{"dev", "feature", "wip"} {
		f.call("post", "/api/v1/repos/{repo}/merge-requests", map[string]any{
			"source": source, "target": "main", "title": source + " into main", "description": "take " + source,
		}, "alice", map[string]string{"iid": strconv.Itoa(i + 1)})
	}
	f.call("post", "/api/v1/repos/{repo}/merge-requests/{iid}/comments", map[string]any{"body": "looks good"}, "bob", nil)
	f.call("post", "/api/v1/repos/{repo}/merge-requests/{iid}/comments", map[string]any{"body": "typo here", "path": "README.md", "side": "new", "line": 1}, "bob", nil)
	f.call("post", "/api/v1/repos/{repo}/merge-requests/{iid}/comments", map[string]any{"body": "fixed on the next push", "parent_id": 2}, "alice", nil)
	f.call("post", "/api/v1/repos/{repo}/merge-requests/{iid}/comments/{id}/resolve", map[string]any{"resolved": true}, "bob", nil)
	f.call("post", "/api/v1/repos/{repo}/merge-requests/{iid}/review", map[string]any{"verdict": "approve", "body": "ship it"}, "bob", nil)
	f.call("post", "/api/v1/repos/{repo}/merge-requests/{iid}/approve", nil, "bob", map[string]string{"iid": "2"})
	f.call("post", "/api/v1/repos/{repo}/merge-requests/{iid}/merge", map[string]any{"message": "merge feature"}, "alice", map[string]string{"iid": "2"})
	f.call("post", "/api/v1/repos/{repo}/merge-requests/{iid}/close", nil, "alice", map[string]string{"iid": "3"})
	f.call("put", "/api/v1/repos/{repo}/branch-rules/{branch}", map[string]any{"level": "merge-request-only", "approvals": 1}, "boss", map[string]string{"branch": "main"})
	f.call("put", "/api/v1/repos/{repo}/branch-rules/{branch}", map[string]any{"level": "protected"}, "boss", map[string]string{"branch": "release/v2"})

	// Organization: hierarchy, description, group, members.
	f.call("post", "/api/v1/repos", map[string]any{"name": "child", "parent": "demo", "description": "nested"}, "boss", nil)
	f.call("post", "/api/v1/groups", map[string]any{"name": "team", "description": "the team"}, "boss", nil)
	f.call("put", "/api/v1/groups/{name}/members", map[string]any{"user": "alice", "rank": "developer"}, "boss", nil)
	f.call("put", "/api/v1/repos/{repo}/group", map[string]any{"group": "team"}, "boss", nil)
	f.call("put", "/api/v1/repos/{repo}/members", map[string]any{"user": "bob", "rank": "viewer"}, "boss", nil)
	f.call("put", "/api/v1/repos/{repo}/description", map[string]any{"description": "the demo"}, "boss", nil)

	// Management: hooks, access rules, placement, the force-push switch.
	f.call("put", "/api/v1/repos/{repo}/hooks", map[string]any{"id": "lint", "dir": "", "events": []string{"pre-receive"}, "url": "https://example.invalid/hook"}, "boss", nil)
	f.call("put", "/api/v1/repos/{repo}/subtree-access", map[string]any{"path": "/secret", "users": []string{"alice"}}, "boss", nil)
	f.call("put", "/api/v1/repos/{repo}/placement", map[string]any{"replicas": 1}, "boss", nil)
	f.call("put", "/api/v1/repos/{repo}/force-push", map[string]any{"enabled": false}, "boss", nil)

	// Content moves that are not commits.
	f.call("post", "/api/v1/objects", map[string]any{"repo": "demo", "oids": []string{readmeOID}}, "boss", nil)
	f.call("post", "/api/v1/fetch-trees", map[string]any{"repo": "demo"}, "boss", nil)
	f.call("post", "/api/v1/sync", map[string]any{"repo": "demo", "sub": "/docs", "branch": "main"}, "boss", nil)
	f.call("post", "/api/v1/repack", map[string]any{"repo": "demo", "threshold": 0}, "boss", nil)

	// Credentials and profile.
	token := f.call("post", "/api/v1/auth/tokens", map[string]any{"name": "ci", "scope": "read"}, "boss", nil)
	key := f.call("post", "/api/v1/auth/ssh-keys", map[string]any{"key": sshPublicKey()}, "boss", nil)
	f.call("post", "/api/v1/auth/login", map[string]any{"user": "boss", "password": "pw"}, "", nil)
	f.call("post", "/api/v1/auth/cli-session", map[string]any{"label": "laptop"}, "alice", nil)
	f.call("post", "/api/v1/objects/batch", map[string]any{"repo": "demo", "oids": []string{readmeOID}}, "boss", nil)
	f.call("post", "/api/v1/resolve", map[string]any{"repo": "demo", "path": "README.md"}, "boss", nil)

	// Accounts: a table account changes its own password, sets its avatar,
	// then an admin resets the password. An avatar belongs to an account
	// row only: the config-file accounts above answer 404 here.
	hash, err := auth.HashPassword("first-password")
	require.NoError(t, err)
	require.NoError(t, f.ms.PutUser(t.Context(), meta.User{Name: "carol", Password: hash, CreatedAt: 1}))
	change := send(f.mux, requestWithBody("POST", "/api/v1/auth/password", map[string]any{"current": "first-password", "next": "second-password"}), "carol", "first-password")
	require.Equal(f.t, 200, change.Code, change.Body.String())
	f.checkBody(f.ops["post /api/v1/auth/password"], change, "password change")
	avatar := send(f.mux, requestWithBody("PUT", "/api/v1/me/avatar", map[string]any{"avatarUrl": "https://example.invalid/carol.png"}), "carol", "second-password")
	require.Equal(f.t, 200, avatar.Code, avatar.Body.String())
	f.checkBody(f.ops["put /api/v1/me/avatar"], avatar, "set avatar")
	f.call("post", "/api/v1/auth/reset-password", map[string]any{"user": "carol"}, "boss", nil)
	avatar404 := send(f.mux, requestWithBody("PUT", "/api/v1/me/avatar", map[string]any{"avatarUrl": ""}), "boss", "pw")
	require.Equal(t, http.StatusNotFound, avatar404.Code, avatar404.Body.String())
	f.checkError(f.ops["put /api/v1/me/avatar"], "404", avatar404, "an avatar on a config-file account")

	// The deletions: each removes something the seed created for it.
	f.call("post", "/api/v1/repos/{repo}/merge-requests/{iid}/approve", nil, "bob", nil)
	f.call("delete", "/api/v1/repos/{repo}/merge-requests/{iid}/approve", nil, "bob", nil)
	shortLived := f.call("post", "/api/v1/auth/tokens", map[string]any{"name": "shortlived"}, "alice", nil)["hash"].(string)
	f.call("delete", "/api/v1/auth/tokens/{hash}", nil, "boss", map[string]string{"hash": shortLived})
	brief := f.call("post", "/api/v1/auth/ssh-keys", map[string]any{"key": sshPublicKey()}, "boss", nil)["fingerprint"].(string)
	f.call("delete", "/api/v1/auth/ssh-keys", nil, "boss", map[string]string{"fingerprint": brief})
	f.call("delete", "/api/v1/repos/{repo}/hooks", nil, "boss", map[string]string{"id": "lint"})
	f.call("delete", "/api/v1/repos/{repo}/subtree-access", nil, "boss", map[string]string{"path": "/secret"})
	f.call("delete", "/api/v1/repos/{repo}/branch-rules/{branch}", nil, "boss", map[string]string{"branch": "release/v2"})
	f.call("post", "/api/v1/groups", map[string]any{"name": "temp"}, "boss", nil)
	f.call("delete", "/api/v1/groups/{name}", nil, "boss", map[string]string{"name": "temp"})
	f.call("post", "/api/v1/repos", map[string]any{"name": "scratch"}, "boss", nil)
	f.call("delete", "/api/v1/repos/{repo}", nil, "boss", map[string]string{"repo": "scratch"})
	// Under a rename fence the deletion is a conflict that passes, and says
	// so — not a server fault.
	f.call("post", "/api/v1/repos", map[string]any{"name": "fenced"}, "boss", nil)
	require.NoError(t, f.ms.BeginRename(t.Context(), "fenced", "fenced2"))
	blocked := send(f.mux, requestWithBody("DELETE", "/api/v1/repos/fenced", nil), "boss", "pw")
	require.Equal(t, http.StatusConflict, blocked.Code, blocked.Body.String())
	f.checkError(f.ops["delete /api/v1/repos/{repo}"], "409", blocked, "a deletion under a rename fence")

	// The values the seeded data carries, for the reads below.
	f.vals["hash"] = token["hash"].(string)
	f.vals["fingerprint"] = key["fingerprint"].(string)
	f.vals["oid"] = readmeOID
	delete(f.vals, "from") // the log's pager: absent is the first page
	delete(f.vals, "to")

	// Every read, through the fixture, as the admin (some reads are
	// admin-only) and with the values each one needs.
	overrides := map[string]map[string]string{
		"get /api/v1/tree":                        {"path": ""},
		"get /api/v1/log":                         {"path": ""},
		"get /api/v1/diff":                        {"from": h3, "to": h2, "path": ""},
		"get /api/v1/merge-requests":              {"state": "open"},
		"get /api/v1/repos/{repo}/merge-requests": {"state": ""},
		"get /api/v1/auth/tokens":                 {"all": "1"},
		"get /api/v1/users/{name}/avatar":         {"name": "carol"},
	}
	for _, op := range operations(f.doc) {
		if op.Tier == "gateway" && op.Method == "get" {
			f.call("get", op.Path, nil, "boss", overrides["get "+op.Path])
		}
	}

	// The merge request reads across the three states: open, merged, closed.
	for _, state := range []string{"open", "merged", "closed"} {
		f.call("get", "/api/v1/merge-requests", nil, "boss", map[string]string{"state": state})
	}
	for iid := "1"; iid != "4"; iid = strconv.Itoa(mustAtoi(iid) + 1) {
		f.call("get", "/api/v1/repos/{repo}/merge-requests/{iid}", nil, "boss", map[string]string{"iid": iid})
		f.call("get", "/api/v1/repos/{repo}/merge-requests/{iid}/comments", nil, "boss", map[string]string{"iid": iid})
	}

	// An empty repository: every repository-scoped read answers its empty
	// shape, which is where a nil slice would surface as JSON null. The
	// reads that address content (a tree, a diff, a merge request) have
	// nothing to find there and answer 404.
	f.call("post", "/api/v1/repos", map[string]any{"name": "empty"}, "boss", nil)
	needsContent := map[string]bool{
		"get /api/v1/diff": true, "get /api/v1/blame": true,
		"get /api/v1/objects": true, "get /api/v1/tree": true,
		"get /api/v1/repos/{repo}/raw/{path}":                    true,
		"get /api/v1/repos/{repo}/merge-requests/{iid}":          true,
		"get /api/v1/repos/{repo}/merge-requests/{iid}/comments": true,
	}
	scoped := 0
	for _, op := range operations(f.doc) {
		if op.Tier != "gateway" || op.Method != "get" || needsContent["get "+op.Path] {
			continue
		}
		values := map[string]string{"repo": "empty"}
		query := parameters(op.Op, "query")
		if !strings.Contains(op.Path, "{repo}") && (len(query) == 0 || query[0]["name"] != "repo") {
			continue
		}
		f.call("get", op.Path, nil, "boss", values)
		scoped++
	}
	require.GreaterOrEqual(t, scoped, 15, "the repository-scoped reads")

	// The oracle is strict: a field the IDL does not name fails, so a
	// passing run above means the wire and the document agree.
	proto := send(f.mux, httptest.NewRequest("GET", "http://contract/api/v1/proto", nil), "", "")
	value := bodyJSON(t, proto).(map[string]any)
	require.Empty(t, validate(schemasOf(f.doc), successSchema(f.ops["get /api/v1/proto"]), value, "proto"))
	value["surprise"] = true
	require.Equal(t, []string{"proto: undeclared property surprise"}, validate(schemasOf(f.doc), successSchema(f.ops["get /api/v1/proto"]), value, "proto"))

	// The documented failures: a stale old on a ref and a stale base on a
	// commit answer the envelope the IDL names.
	stale := send(f.mux, requestWithBody("POST", "/api/v1/refs", map[string]any{"repo": "demo", "name": "refs/heads/dev", "old": h1, "new": h1}), "boss", "pw")
	require.Equal(t, http.StatusConflict, stale.Code)
	f.checkError(f.ops["post /api/v1/refs"], "409", stale, "a stale ref CAS")
	moved := send(f.mux, requestWithBody("POST", "/api/v1/commit", map[string]any{"repo": "demo", "branch": "dev", "base": h2, "message": "late", "changes": []any{}}), "boss", "pw")
	require.Equal(t, http.StatusConflict, moved.Code)
	f.checkError(f.ops["post /api/v1/commit"], "409", moved, "a stale commit base")
	forbidden := send(f.mux, requestWithBody("POST", "/api/v1/repos/demo/rename", map[string]any{"to": "elsewhere"}), "alice", "pw")
	require.Equal(t, http.StatusForbidden, forbidden.Code)
	f.checkError(f.ops["post /api/v1/repos/{repo}/rename"], "403", forbidden, "a write without the rank")
}

// mustAtoi parses a decimal iid; the seed only writes small ones.
func mustAtoi(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		panic(err)
	}
	return n
}

// successSchema answers the schema of an operation's successful JSON body.
func successSchema(op operation) any {
	return lookup(op.Op, "responses", successCode(op.Op), "content", "application/json", "schema")
}

// checkError validates an error answer against the documented response: the
// envelope for the gateway tier.
func (f *fixture) checkError(op operation, code string, rec *httptest.ResponseRecorder, what string) {
	f.t.Helper()
	schema := lookup(op.Op, "responses", code, "content", "application/json", "schema")
	require.NotNil(f.t, schema, "%s: %s %s does not document %s", what, op.Method, op.Path, code)
	if problems := validate(schemasOf(f.doc), schema, bodyJSON(f.t, rec), what); len(problems) != 0 {
		f.t.Errorf("%s does not match the documented %s:\n  %s", what, code, strings.Join(problems, "\n  "))
	}
}

// requestWithBody builds a JSON request.
func requestWithBody(method, target string, body any) *http.Request {
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, "http://contract"+target, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	return req
}

// sshPublicKey answers one authorized_keys line for a fresh ed25519 key:
// the wire blob is the algorithm name and the key, each length-prefixed.
func sshPublicKey() string {
	pub, _, _ := ed25519.GenerateKey(nil)
	sshString := func(b []byte) []byte {
		return append([]byte{0, 0, 0, byte(len(b))}, b...)
	}
	blob := append(sshString([]byte("ssh-ed25519")), sshString(pub)...)
	return "ssh-ed25519 " + base64.StdEncoding.EncodeToString(blob) + " contract"
}

// put uploads blobs through the documented endpoint.
func (f *fixture) put(repo string, files map[string]string) {
	f.t.Helper()
	objects := []any{}
	for _, content := range files {
		objects = append(objects, map[string]any{"oid": f.oidOf(content), "type": "blob", "data": []byte(content)})
	}
	f.call("post", "/api/v1/objects/content", map[string]any{"repo": repo, "objects": objects}, "boss", nil)
}

func (f *fixture) oidOf(content string) string {
	return string(model.ObjectOID(model.BlobType, []byte(content), model.SHA1))
}

// commit lands one commit through the documented endpoint and answers its
// head; the answer is checked like any other.
func (f *fixture) commit(user string, body map[string]any) string {
	f.t.Helper()
	return f.call("post", "/api/v1/commit", body, user, nil)["head"].(string)
}
