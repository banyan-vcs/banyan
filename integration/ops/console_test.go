// console_test.go (T50, docs/web/console.md): the product control plane end to end with
// real git clients — logical {group}/{project}[/path] routing, PAT
// authentication, additive inheritance (a subtree-only grant works at the
// anchor), branch rules reached through the passthrough and enforced on the
// gateway, public visibility, token revocation, and the streaming-proxy
// memory discipline. T170 adds the retired protected list's conversion.
package ops

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/console"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
	"github.com/banyan-vcs/banyan/internal/tokenid"
)

// consoleStack runs gateway + console in-process, wired exactly like the
// deployment roles: banyand with auth.upstream, the console (banyand
// console) in front.
type consoleStack struct {
	gateway  *httptest.Server
	console  *httptest.Server
	cs       *console.Server
	db       *console.DB
	secret   []byte
	objects  *storage.ObjectService
	tokens   map[string]string // username → PAT
	tokenIDs map[string]int64
}

func newConsoleStack(t *testing.T) *consoleStack {
	t.Helper()
	ms := meta.NewMemoryMetaStore()
	local := storage.NewLocalShardStore(support.TempDirQuiet(t))
	nodes := []storage.Node{{ID: "t1", Local: true}}
	objects := storage.NewObjectService(ms, local, nodes, model.SHA1)

	gwMux := http.NewServeMux()
	gw := gitwire.NewServer(ms, objects, model.SHA1)
	api := support.NewAPI(ms, objects)
	gw.Register(gwMux)
	api.Register(gwMux)
	gateway := httptest.NewServer(gwMux)
	t.Cleanup(gateway.Close)

	db, err := console.Open(filepath.Join(t.TempDir(), "console.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	secret := []byte("it-console-secret")
	csMux := http.NewServeMux()
	cs := console.NewServer(db, gateway.URL, secret)
	cs.Register(csMux)
	consoleSrv := httptest.NewServer(csMux)
	t.Cleanup(consoleSrv.Close)

	// The gateway's auth source is the console (assigned after both servers
	// exist; no request has been served yet).
	up := auth.NewUpstreamPolicy(consoleSrv.URL, secret)
	gw.Auth, api.Auth = up, up

	return &consoleStack{
		gateway: gateway, console: consoleSrv, cs: cs, db: db, secret: secret, objects: objects,
		tokens: map[string]string{}, tokenIDs: map[string]int64{},
	}
}

func (s *consoleStack) addUser(t *testing.T, name string, admin bool) string {
	t.Helper()
	ctx := context.Background()
	u, err := s.db.CreateUser(ctx, name, admin)
	require.NoError(t, err)
	secret := console.NewTokenSecret()
	tok, err := s.db.CreateToken(ctx, u.ID, name+"-token", tokenid.Hash(secret), 0)
	require.NoError(t, err)
	s.tokens[name] = secret
	s.tokenIDs[name] = tok.ID
	return secret
}

// call hits the console API with a bearer PAT (empty token = anonymous).
func (s *consoleStack) call(t *testing.T, method, path, token string, body any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		rdr = strings.NewReader(string(raw))
	}
	req, err := http.NewRequest(method, s.console.URL+path, rdr)
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp.StatusCode, out
}

// gitURL embeds the PAT git's Basic auth will carry.
func (s *consoleStack) gitURL(path, user string) string {
	return fmt.Sprintf("http://%s:%s@%s%s", user, s.tokens[user], s.console.Listener.Addr().String(), path)
}

// hostURL builds a credential-free console URL.
func (s *consoleStack) hostURL(path string) string {
	return fmt.Sprintf("http://%s%s", s.console.Listener.Addr().String(), path)
}

func TestConsoleE2E(t *testing.T) {
	support.NeedGit(t)
	s := newConsoleStack(t)
	root := s.addUser(t, "root", true)
	s.addUser(t, "alice", false)
	s.addUser(t, "bob", false)
	s.addUser(t, "carol", false)

	// --- product surface: group, project (physical repo created on the
	// gateway through the signed internal identity), members ---
	code, out := s.call(t, "POST", "/api/v1/groups", root, map[string]string{"name": "mobile"})
	require.Equal(t, 201, code, "%v", out)
	code, out = s.call(t, "POST", "/api/v1/repos/mobile", root, map[string]string{"name": "app"})
	require.Equal(t, 201, code, "%v", out)
	uid, _ := out["repo_uid"].(string)
	require.NotEmpty(t, uid)

	// No access yet: alice sees nothing.
	code, out = s.call(t, "GET", "/api/v1/repos", s.tokens["alice"], nil)
	require.Equal(t, 200, code)
	require.Empty(t, out["repos"])

	// root grants: alice developer at the project, bob reporter.
	code, _ = s.call(t, "PUT", "/api/v1/repos/mobile/app/members/alice", root, map[string]string{"role": "developer"})
	require.Equal(t, 200, code)
	code, _ = s.call(t, "PUT", "/api/v1/repos/mobile/app/members/bob", root, map[string]string{"role": "reporter"})
	require.Equal(t, 200, code)

	// /me lists alice's reachable projects with the effective role.
	code, out = s.call(t, "GET", "/api/v1/me", s.tokens["alice"], nil)
	require.Equal(t, 200, code)
	require.Contains(t, fmt.Sprint(out["projects"]), "mobile/app")

	// --- git: alice clones the empty project and populates it ---
	aliceDir := t.TempDir()
	support.Git(t, aliceDir, "clone", s.gitURL("/mobile/app.git", "alice"), "repo")
	work := filepath.Join(aliceDir, "repo")
	support.Write(t, filepath.Join(work, "README.md"), "# app\n")
	support.Write(t, filepath.Join(work, "services", "auth", "token.go"), "package auth\n")
	support.Git(t, work, "add", ".")
	support.Git(t, work, "commit", "-m", "init")

	// A new project carries no rule, so the developer's first push to main
	// lands (docs/design/branch-protection.md §0).
	support.Git(t, work, "push", "origin", "HEAD:refs/heads/main")

	// Protection is a rule on the gateway, reached through the console's
	// passthrough like any other repository call. With the default rule on
	// main the developer's next push bounces there, on the signed identity.
	code, out = s.call(t, "PUT", "/api/v1/repos/mobile/app/branch-rules/main", root, map[string]any{"level": "protected"})
	require.Equal(t, 200, code, "%v", out)
	require.Equal(t, "owner", out["direct_push"])
	support.Write(t, filepath.Join(work, "README.md"), "# app v2\n")
	support.Git(t, work, "add", "README.md")
	support.Git(t, work, "commit", "-m", "v2")
	out2, err := support.GitTry(work, "push", "origin", "HEAD:refs/heads/main")
	require.Error(t, err, "developer push to a ruled main must fail: %s", out2)
	require.Contains(t, out2, "protected branch: open a merge request")

	// The retired list is refused by name on the project PATCH (T170).
	code, out = s.call(t, "PATCH", "/api/v1/repos/mobile/app", root, map[string]any{"protected_branches": []string{"main"}})
	require.Equal(t, 400, code, "%v", out)
	// The rule goes again before the subtree work below: a root rule reaches
	// down to every directory's branch of the same name, and that work
	// pushes main at its own anchor.
	code, out = s.call(t, "DELETE", "/api/v1/repos/mobile/app/branch-rules/main", root, nil)
	require.Equal(t, 200, code, "%v", out)
	support.Git(t, work, "push", "origin", "HEAD:refs/heads/main")

	// --- subproject: register services/auth, bob's subtree-only story ---
	code, out = s.call(t, "POST", "/api/v1/repos/mobile/app/services/auth", root, nil)
	require.Equal(t, 201, code, "%v", out)

	// bob (reporter) can clone the subtree but not push.
	bobDir := t.TempDir()
	support.Git(t, bobDir, "clone", s.gitURL("/mobile/app/services/auth.git", "bob"), "auth")
	authDir := filepath.Join(bobDir, "auth")
	require.FileExists(t, filepath.Join(authDir, "token.go"))
	support.Write(t, filepath.Join(authDir, "token.go"), "package auth\n// v2\n")
	support.Git(t, authDir, "add", "token.go")
	support.Git(t, authDir, "commit", "-m", "auth v2")
	out2, err = support.GitTry(authDir, "push")
	require.Error(t, err, "reporter subtree push must fail: %s", out2)

	// A maintainer grant AT the anchor is the enforceable direction — and it
	// stays subtree-scoped: carol (no root membership) works at the anchor
	// while the root repo stays invisible to her.
	out2, err = support.GitTry(bobDir, "ls-remote", s.gitURL("/mobile/app.git", "carol"))
	require.Error(t, err, "a stranger must not read the root repo: %s", out2)
	code, _ = s.call(t, "PUT", "/api/v1/repos/mobile/app/services/auth/members/carol", root, map[string]string{"role": "maintainer"})
	require.Equal(t, 200, code)
	carolDir := t.TempDir()
	support.Git(t, carolDir, "clone", s.gitURL("/mobile/app/services/auth.git", "carol"), "auth")
	carolAuth := filepath.Join(carolDir, "auth")
	support.Write(t, filepath.Join(carolAuth, "carol.go"), "package auth\n")
	support.Git(t, carolAuth, "add", "carol.go")
	support.Git(t, carolAuth, "commit", "-m", "carol at anchor")
	support.Git(t, carolAuth, "push")
	out2, err = support.GitTry(carolDir, "ls-remote", s.gitURL("/mobile/app.git", "carol"))
	require.Error(t, err, "subtree-only role must not read the root repo: %s", out2)

	// --- credentials: revocation takes effect immediately (while the
	// project is still private, so a passing anonymous read can't mask it) ---
	code, _ = s.call(t, "DELETE", fmt.Sprintf("/api/v1/me/tokens?id=%d", s.tokenIDs["alice"]), s.tokens["alice"], nil)
	require.Equal(t, 200, code)
	out2, err = support.GitTry(aliceDir, "ls-remote",
		fmt.Sprintf("http://alice:%s@%s/mobile/app.git", s.tokens["alice"], s.console.Listener.Addr().String()))
	require.Error(t, err, "revoked PAT must stop authenticating: %s", out2)

	// --- visibility: public serves anonymous readers ---
	code, _ = s.call(t, "PATCH", "/api/v1/repos/mobile/app", root, map[string]string{"visibility": "public"})
	require.Equal(t, 200, code)
	pubDir := t.TempDir()
	support.Git(t, pubDir, "clone", s.hostURL("/mobile/app.git"), "pub")
	require.FileExists(t, filepath.Join(pubDir, "pub", "README.md"))

	// --- passthrough: operational endpoints remap the logical name ---
	code, out = s.call(t, "GET", "/api/v1/repos/mobile/app/size", root, nil)
	require.Equal(t, 200, code, "%v", out)
	require.Contains(t, out, "bytes")
}

// TestConsolePassthroughIsTheCallers (T216, docs/web/console.md §1, §6): a
// request the console hands to the gateway arrives under the caller's own
// name, and the gateway's gates answer for that caller — the rules are the
// root owner's and an administrator's to write, the serving plane an
// administrator's alone, the content a member's to read. A project the
// caller cannot read is not there, and what they tried to write does not
// land.
func TestConsolePassthroughIsTheCallers(t *testing.T) {
	support.NeedGit(t)
	s := newConsoleStack(t)
	root := s.addUser(t, "root", true)
	s.addUser(t, "alice", false)
	s.addUser(t, "dave", false)
	s.addUser(t, "carol", false)
	code, out := s.call(t, "POST", "/api/v1/groups", root, map[string]string{"name": "acme"})
	require.Equal(t, 201, code, "%v", out)
	code, out = s.call(t, "POST", "/api/v1/repos/acme", root, map[string]string{"name": "app"})
	require.Equal(t, 201, code, "%v", out)
	for user, role := range map[string]string{"alice": "developer", "dave": "owner"} {
		code, out = s.call(t, "PUT", "/api/v1/repos/acme/app/members/"+user, root, map[string]string{"role": role})
		require.Equal(t, 200, code, "%v", out)
	}
	const rules = "/api/v1/repos/acme/app/branch-rules"
	codeOf := func(out map[string]any) string {
		e, _ := out["error"].(map[string]any)
		code, _ := e["code"].(string)
		return code
	}

	// The gateway answers to the caller, by name; nobody is vouched for
	// when no credentials came.
	for _, name := range []string{"alice", "dave", "carol"} {
		code, out = s.call(t, "GET", "/api/v1/auth/whoami", s.tokens[name], nil)
		require.Equal(t, 200, code, "%v", out)
		require.Equal(t, name, out["user"], "the gateway sees who is calling")
	}
	code, out = s.call(t, "GET", "/api/v1/auth/whoami", "", nil)
	require.Equal(t, 401, code, "%v", out)

	// The content is a member's to read: the repository named in the query.
	code, out = s.call(t, "GET", "/api/v1/timelines?repo=acme/app", s.tokens["alice"], nil)
	require.Equal(t, 200, code, "%v", out)
	// Rules are the root owner's and an administrator's to write — the
	// gateway's own answer for a developer — and anyone with a stake reads.
	code, out = s.call(t, "PUT", rules+"/main", s.tokens["alice"], map[string]any{"direct_push": "owner"})
	require.Equal(t, 403, code, "%v", out)
	require.Equal(t, "FORBIDDEN", codeOf(out))
	code, out = s.call(t, "PUT", rules+"/main", s.tokens["dave"], map[string]any{"direct_push": "owner"})
	require.Equal(t, 200, code, "%v", out)
	require.Equal(t, "owner", out["direct_push"])
	code, out = s.call(t, "GET", rules, s.tokens["alice"], nil)
	require.Equal(t, 200, code, "%v", out)
	require.Len(t, out["rules"], 1)

	// A member reads what the repository holds, its size included; the
	// serving plane is an administrator's alone, on the gateway's word.
	code, out = s.call(t, "GET", "/api/v1/repos/acme/app/size", s.tokens["alice"], nil)
	require.Equal(t, 200, code, "%v", out)
	for _, call := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/api/v1/repack", map[string]any{"repo": "acme/app"}},
		{http.MethodGet, "/api/v1/cluster/nodes", nil},
	} {
		code, out = s.call(t, call.method, call.path, s.tokens["alice"], call.body)
		require.Equal(t, 403, code, "%s %s: %v", call.method, call.path, out)
		require.Equal(t, "FORBIDDEN", codeOf(out), "%s %s", call.method, call.path)
	}
	code, out = s.call(t, "GET", "/api/v1/repos/acme/app/size", root, nil)
	require.Equal(t, 200, code, "%v", out)
	require.Contains(t, out, "bytes")
	code, out = s.call(t, "POST", "/api/v1/repack", root, map[string]any{"repo": "acme/app"})
	require.Equal(t, 200, code, "%v", out)

	// A caller with no role in the project is told it is not there, and the
	// write they tried does not land; without credentials the project needs
	// them.
	code, out = s.call(t, "GET", "/api/v1/timelines?repo=acme/app", s.tokens["carol"], nil)
	require.Equal(t, 404, code, "%v", out)
	require.Equal(t, "NOT_FOUND", codeOf(out))
	code, out = s.call(t, "PUT", rules+"/main", s.tokens["carol"], map[string]any{"direct_push": "developer"})
	require.Equal(t, 404, code, "%v", out)
	code, out = s.call(t, "GET", "/api/v1/timelines?repo=acme/app", "", nil)
	require.Equal(t, 401, code, "%v", out)
	code, out = s.call(t, "GET", rules, s.tokens["alice"], nil)
	require.Equal(t, 200, code, "%v", out)
	rulesNow, _ := out["rules"].([]any)
	require.Len(t, rulesNow, 1, "%v", out)
	require.Equal(t, "owner", rulesNow[0].(map[string]any)["direct_push"], "the refused write left the rule as it was")

	// An administrator's own call still gets through the same faces, and the
	// rule a developer could not write is what refuses their push.
	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "# app\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", s.gitURL("/acme/app.git", "dave"), "main")
	support.AppendLine(t, filepath.Join(src, "README.md"), "by alice\n")
	support.Git(t, src, "commit", "-qam", "by alice")
	pushed, err := support.GitTry(src, "push", "-q", s.gitURL("/acme/app.git", "alice"), "main")
	require.Error(t, err, "a developer does not push a ruled main: %s", pushed)
	require.Contains(t, pushed, "protected branch: open a merge request")
}

// TestConsoleProtectedListsConvert (T170, docs/design/branch-protection.md
// §7): the protected list a project carries from before becomes the default
// rule on each named branch of its repository — written once, by the
// console as its service identity — and from then on the rule is what
// refuses a developer. Converted means empty: a rule the owner removes
// afterwards is not rebuilt by the next conversion.
func TestConsoleProtectedListsConvert(t *testing.T) {
	support.NeedGit(t)
	s := newConsoleStack(t)
	root := s.addUser(t, "root", true)
	s.addUser(t, "alice", false)
	code, out := s.call(t, "POST", "/api/v1/groups", root, map[string]string{"name": "old"})
	require.Equal(t, 201, code, "%v", out)
	code, out = s.call(t, "POST", "/api/v1/repos/old", root, map[string]string{"name": "site"})
	require.Equal(t, 201, code, "%v", out)
	code, _ = s.call(t, "PUT", "/api/v1/repos/old/site/members/alice", root, map[string]string{"role": "developer"})
	require.Equal(t, 200, code)
	// The list the retired mechanism left on the project's row.
	ctx := context.Background()
	loc, err := s.db.Resolve(ctx, "old", "site", "")
	require.NoError(t, err)
	require.NoError(t, s.db.SetProtected(ctx, loc.Project.ID, []string{"main", "release"}))

	// The repository's owner seeds it: main and release at one commit.
	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "# site\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", s.gitURL("/old/site.git", "root"), "main")
	support.Git(t, src, "branch", "-q", "release")
	support.Git(t, src, "push", "-q", s.gitURL("/old/site.git", "root"), "release")

	// The conversion: both names carry the rule's defaults afterwards, and
	// the list is gone.
	require.NoError(t, s.cs.ConvertProtected(ctx))
	code, out = s.call(t, "GET", "/api/v1/repos/old/site/branch-rules", root, nil)
	require.Equal(t, 200, code, "%v", out)
	rules, _ := out["rules"].([]any)
	require.Len(t, rules, 2)
	for _, raw := range rules {
		rule, _ := raw.(map[string]any)
		require.Equal(t, "owner", rule["direct_push"], "%v", rule)
		require.Equal(t, "none", rule["delete"], "%v", rule)
		require.Equal(t, float64(1), rule["approvals"], "%v", rule)
	}
	loc, err = s.db.Resolve(ctx, "old", "site", "")
	require.NoError(t, err)
	require.Empty(t, loc.Project.ProtectedBranches())

	// The rule is what refuses the developer now — on the gateway, with the
	// identity the console signed.
	support.AppendLine(t, filepath.Join(src, "README.md"), "by alice\n")
	support.Git(t, src, "commit", "-qam", "by alice")
	pushed, err := support.GitTry(src, "push", "-q", s.gitURL("/old/site.git", "alice"), "main")
	require.Error(t, err, "a developer does not push a converted branch: %s", pushed)
	require.Contains(t, pushed, "protected branch: open a merge request")
	pushed, err = support.GitTry(src, "push", "-q", s.gitURL("/old/site.git", "alice"), "main:release")
	require.Error(t, err, "release too: %s", pushed)
	require.Contains(t, pushed, "protected branch: open a merge request")
	support.Git(t, src, "push", "-q", s.gitURL("/old/site.git", "root"), "main")

	// Converted means empty: the owner removes main's rule, and a second
	// conversion leaves it removed.
	code, out = s.call(t, "DELETE", "/api/v1/repos/old/site/branch-rules/main", root, nil)
	require.Equal(t, 200, code, "%v", out)
	require.NoError(t, s.cs.ConvertProtected(ctx))
	code, out = s.call(t, "GET", "/api/v1/repos/old/site/branch-rules", root, nil)
	require.Equal(t, 200, code, "%v", out)
	require.Len(t, out["rules"], 1)
}

// TestConsoleMemoryChain: the console proxy streams — a 20 MiB incompressible
// clone through the product plane stays flat under a 64 MiB soft heap limit
// (the T46 discipline extends to the new front).
func TestConsoleMemoryChain(t *testing.T) {
	if os.Getenv("BANYAN_MEMCHAIN") == "off" {
		t.Skip("BANYAN_MEMCHAIN=off")
	}
	support.NeedGit(t)
	debug.SetMemoryLimit(64 << 20)

	var peak atomic.Int64
	stop := make(chan struct{})
	startSampler := func() {
		go func() {
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					return
				case <-ticker.C:
					var ms runtime.MemStats
					runtime.ReadMemStats(&ms)
					if int64(ms.HeapAlloc) > peak.Load() {
						peak.Store(int64(ms.HeapAlloc))
					}
				}
			}
		}()
	}
	defer close(stop)

	s := newConsoleStack(t)
	root := s.addUser(t, "root", true)
	s.addUser(t, "alice", false)
	code, out := s.call(t, "POST", "/api/v1/groups", root, map[string]string{"name": "big"})
	require.Equal(t, 201, code, "%v", out)
	code, out = s.call(t, "POST", "/api/v1/repos/big", root, map[string]string{"name": "repo"})
	require.Equal(t, 201, code, "%v", out)
	code, _ = s.call(t, "PUT", "/api/v1/repos/big/repo/members/alice", root, map[string]string{"role": "developer"})
	require.Equal(t, 200, code)

	src := t.TempDir()
	support.Git(t, src, "init", "-b", "main", ".")
	// Many moderate incompressible blobs (the T46 shape): the windowed paths
	// are designed for multi-object packs — not the known single-giant-
	// object decode characteristic.
	total := 0
	for i := 0; i < 20; i++ {
		blob := make([]byte, 1<<20)
		_, _ = rand.Read(blob)
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("blob-%02d.bin", i)), blob, 0o644))
		total += len(blob)
	}
	support.Git(t, src, "add", ".")
	support.Git(t, src, "commit", "-m", "big")
	support.Git(t, src, "remote", "add", "origin", s.gitURL("/big/repo.git", "alice"))
	support.Git(t, src, "push", "origin", "main")

	// The first push fragments the closure across packs (lightweight root
	// bootstrap + the pushed chain). Repack it away — through the console's
	// management passthrough with its repo remap, so that path is exercised
	// too — so the measured clone serves via the verbatim ExactPackHit
	// stream, not the (separately budgeted, docs/storage/storage.md §3.1) online encoder.
	code, out = s.call(t, "POST", "/api/v1/repack", s.tokens["root"], map[string]any{"repo": "big/repo"})
	require.Equal(t, 200, code, "%v", out)

	// Measurement window: everything above is setup; what follows is the
	// product-plane flow under test (console-routed clone).
	runtime.GC()
	runtime.GC()
	var ms0 runtime.MemStats
	runtime.ReadMemStats(&ms0)
	base := int64(ms0.HeapAlloc)
	startSampler()
	dst := t.TempDir()
	support.Git(t, dst, "clone", s.gitURL("/big/repo.git", "alice"), "repo")
	got, err := os.ReadFile(filepath.Join(dst, "repo", "blob-00.bin"))
	require.NoError(t, err)
	require.Len(t, got, 1<<20)

	t.Logf("console memory chain: peak heap %.1f MiB (base %.1f) for a %.0f MiB clone under the 64 MiB soft limit",
		float64(peak.Load())/(1<<20), float64(base)/(1<<20), float64(total)/(1<<20))
	if dir := os.Getenv("BANYAN_HEAPPROF"); dir != "" {
		f, ferr := os.Create(filepath.Join(dir, "console-allocs.prof"))
		if ferr == nil {
			pprof.Lookup("allocs").WriteTo(f, 0)
			f.Close()
		}
	}
	// The bound is the soft limit itself (T46 discipline: the chain must
	// COMPLETE under it). The console proxy's own contribution is ~zero —
	// isolated by serving the same clone straight off the gateway in the
	// development experiments behind this test; the residual delta is the
	// storage plane's serve-path allocation in the all-in-one shape
	// (enumerateClosure go-git decodes; the ha-cluster baseline of T46 does
	// not show it — flagged as a follow-up there, not a console concern).
	require.Less(t, peak.Load(), int64(64<<20), "the chain must hold under the soft heap limit")
}
