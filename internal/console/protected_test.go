package console

// T170 (docs/design/branch-protection.md §7): the project protected lists
// — the console's half of the retired mechanism — become the default rules
// on the gateway, once; a body that still names the list is refused; and a
// project created today starts with no protection at all.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/tokenid"
)

const convertSecret = "k-convert"

// fakeGateway is the gateway's branch-rule face as the conversion uses it:
// it records every rule written and as which identity, refuses the writes
// to one repository when asked, and knows no repository of another.
type fakeGateway struct {
	mu     sync.Mutex
	ruled  map[string]map[string]bool // repo uid → ruled root branches
	writes []string                   // "<uid>/<branch>", in order
	bodies []map[string]any
	as     []string // the identity each write was signed as
	deny   string   // a repo uid whose rule writes answer 503
	gone   string   // a repo uid the gateway holds no repository of
}

func (f *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/") // api v1 repos <uid> branch-rules [branch…]
	if len(parts) < 5 || parts[0] != "api" || parts[1] != "v1" || parts[2] != "repos" || parts[4] != "branch-rules" {
		http.NotFound(w, r)
		return
	}
	uid := parts[3]
	f.mu.Lock()
	defer f.mu.Unlock()
	user, ok := auth.ParseIdentity([]byte(convertSecret), r.Header.Get(auth.IdentityHeaderName), time.Now())
	if !ok || user != "console" {
		http.Error(w, "not the console", http.StatusUnauthorized)
		return
	}
	if uid == f.gone {
		http.Error(w, "no such repository", http.StatusNotFound)
		return
	}
	if r.Method == http.MethodGet && len(parts) == 5 {
		rules := []map[string]any{}
		for branch := range f.ruled[uid] {
			rules = append(rules, map[string]any{"branch": branch, "anchor": "/"})
		}
		writeJSON(w, http.StatusOK, map[string]any{"rules": rules})
		return
	}
	if r.Method == http.MethodPut && len(parts) > 5 {
		f.as = append(f.as, user)
		if uid == f.deny {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		branch := strings.Join(parts[5:], "/")
		if f.ruled[uid] == nil {
			f.ruled[uid] = map[string]bool{}
		}
		f.ruled[uid][branch] = true
		f.writes = append(f.writes, uid+"/"+branch)
		f.bodies = append(f.bodies, body)
		writeJSON(w, http.StatusOK, body)
		return
	}
	http.NotFound(w, r)
}

// conversionWorld is a console with three projects — one carrying the
// retired default, one two names, one created today — in front of a fake
// gateway.
type conversionWorld struct {
	db    *DB
	gw    *fakeGateway
	srv   *Server
	one   Node // list: main
	two   Node // list: main, release/v2
	fresh Node
}

func newConversionWorld(t *testing.T) *conversionWorld {
	t.Helper()
	db := openTestDB(t)
	ctx := context.Background()
	g, err := db.CreateGroup(ctx, "acme")
	require.NoError(t, err)
	w := &conversionWorld{db: db, gw: &fakeGateway{ruled: map[string]map[string]bool{}}}
	w.one, err = db.CreateProject(ctx, g.ID, "one", "p_one")
	require.NoError(t, err)
	w.two, err = db.CreateProject(ctx, g.ID, "two", "p_two")
	require.NoError(t, err)
	w.fresh, err = db.CreateProject(ctx, g.ID, "fresh", "p_fresh")
	require.NoError(t, err)
	// The lists the retired mechanism left behind.
	require.NoError(t, db.SetProtected(ctx, w.one.ID, []string{"main"}))
	require.NoError(t, db.SetProtected(ctx, w.two.ID, []string{"main", "release/v2"}))
	ts := httptest.NewServer(w.gw)
	t.Cleanup(ts.Close)
	w.srv = NewServer(db, ts.URL, []byte(convertSecret))
	return w
}

func (w *conversionWorld) list(t *testing.T, name string) []string {
	t.Helper()
	loc, err := w.db.Resolve(context.Background(), "acme", name, "")
	require.NoError(t, err)
	return loc.Project.ProtectedBranches()
}

var defaultRule = map[string]any{"direct_push": "owner", "delete": "none", "force_push": false, "approvals": float64(1)}

func TestConvertProtected(t *testing.T) {
	w := newConversionWorld(t)
	ctx := context.Background()
	require.Empty(t, w.fresh.ProtectedBranches(), "a project created today starts unprotected")

	require.NoError(t, w.srv.ConvertProtected(ctx))
	// Every name became the rule's defaults, written as the console.
	require.Equal(t, []string{"p_one/main", "p_two/main", "p_two/release/v2"}, w.gw.writes)
	for _, body := range w.gw.bodies {
		require.Equal(t, defaultRule, body)
	}
	require.Equal(t, []string{"console", "console", "console"}, w.gw.as)
	// Converted means empty.
	require.Empty(t, w.list(t, "one"))
	require.Empty(t, w.list(t, "two"))

	// A later run writes nothing: an owner's removal since is not rebuilt.
	w.gw.mu.Lock()
	delete(w.gw.ruled["p_one"], "main")
	w.gw.mu.Unlock()
	require.NoError(t, w.srv.ConvertProtected(ctx))
	require.Len(t, w.gw.writes, 3, "an empty list is left alone")
}

// A name that carries a rule already — one the conversion wrote before an
// interruption, or one an owner set since — is left as it is.
func TestConvertProtectedLeavesARuledBranchAlone(t *testing.T) {
	w := newConversionWorld(t)
	w.gw.ruled["p_one"] = map[string]bool{"main": true}
	require.NoError(t, w.srv.ConvertProtected(context.Background()))
	require.NotContains(t, w.gw.writes, "p_one/main")
	require.Contains(t, w.gw.writes, "p_two/main")
	require.Empty(t, w.list(t, "one"), "the list is converted all the same")
}

// A repository the gateway will not take rules for keeps its list, the
// others are converted, and the next run writes only what is missing.
func TestConvertProtectedWhenTheGatewayRefuses(t *testing.T) {
	w := newConversionWorld(t)
	ctx := context.Background()
	w.gw.deny = "p_two"
	err := w.srv.ConvertProtected(ctx)
	require.Error(t, err)
	require.Contains(t, err.Error(), "p_two", "the answer names the project")
	require.Empty(t, w.list(t, "one"), "the others are converted")
	require.Equal(t, []string{"main", "release/v2"}, w.list(t, "two"), "a refused project keeps its list")

	w.gw.deny = ""
	require.NoError(t, w.srv.ConvertProtected(ctx))
	// The first name landed before the refusal: the retry writes the rest.
	require.Equal(t, []string{"p_one/main", "p_two/main", "p_two/release/v2"}, w.gw.writes)
	require.Empty(t, w.list(t, "two"))
}

// A project whose repository the gateway no longer holds is no error: there
// is nothing left to protect, and no retry would change that. Its list
// stays, the others convert, and the caller is not sent round again.
func TestConvertProtectedLeavesAVanishedRepositoryAlone(t *testing.T) {
	w := newConversionWorld(t)
	w.gw.gone = "p_two"
	require.NoError(t, w.srv.ConvertProtected(context.Background()))
	require.Equal(t, []string{"p_one/main"}, w.gw.writes)
	require.Empty(t, w.list(t, "one"))
	require.Equal(t, []string{"main", "release/v2"}, w.list(t, "two"), "the list waits for the repository to come back")
}

// call hits the console's management API with a bearer PAT.
func call(t *testing.T, base, method, path, token string, body any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		rdr = strings.NewReader(string(raw))
	}
	req, err := http.NewRequest(method, base+path, rdr)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func message(out map[string]any) string {
	if e, ok := out["error"].(map[string]any); ok {
		if m, ok := e["message"].(string); ok {
			return m
		}
	}
	return fmt.Sprint(out)
}

// The retired list is refused by name on the project PATCH — not ignored,
// since a caller setting it would believe the branch protected — and the
// project detail no longer answers it.
func TestProjectPatchRefusesTheProtectedList(t *testing.T) {
	w := newConversionWorld(t)
	ctx := context.Background()
	root, err := w.db.CreateUser(ctx, "root", true)
	require.NoError(t, err)
	_, err = w.db.CreateToken(ctx, root.ID, "t", tokenid.Hash("pat-root"), 0)
	require.NoError(t, err)
	mux := http.NewServeMux()
	w.srv.Register(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	code, out := call(t, ts.URL, http.MethodPatch, "/api/v1/repos/acme/fresh", "pat-root",
		map[string]any{"protected_branches": []string{"main"}})
	require.Equal(t, http.StatusBadRequest, code, "%v", out)
	require.Contains(t, message(out), "protected_branches is retired")
	require.Contains(t, message(out), "/api/v1/repos/acme/fresh/branch-rules/")
	code, out = call(t, ts.URL, http.MethodGet, "/api/v1/repos/acme/fresh", "pat-root", nil)
	require.Equal(t, http.StatusOK, code, "%v", out)
	_, answered := out["protected_branches"]
	require.False(t, answered, "the detail does not answer the retired list")
	// The rest of the PATCH is as it was.
	code, out = call(t, ts.URL, http.MethodPatch, "/api/v1/repos/acme/fresh", "pat-root",
		map[string]any{"visibility": "public"})
	require.Equal(t, http.StatusOK, code, "%v", out)
	code, out = call(t, ts.URL, http.MethodGet, "/api/v1/repos/acme/fresh", "pat-root", nil)
	require.Equal(t, http.StatusOK, code, "%v", out)
	require.Equal(t, "public", out["visibility"])
}
