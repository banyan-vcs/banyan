package rpc

// The JSON face's read gate (T213): reads take fetch permission, and what
// the identity's view drops is not there to be read.
import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/service"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// readWorld is a private repository the way the member ledger makes one:
// alice owns it, carol may only fetch, bob and dana are nothing to it. It
// holds a main line and alice's personal branch, and beside it an open
// repository anyone may read, one alice owns by the record alone, and a
// merge request on the private one. It answers the private commit ids.
func readWorld(t *testing.T, s *Server, hsURL string) (mainHead, wipHead model.OID, readmeBlob model.OID) {
	t.Helper()
	ok := func(method, path, user string, body any) {
		t.Helper()
		resp := apiAs(t, hsURL, method, path, user, body)
		require.Equal(t, http.StatusOK, resp.StatusCode, "%s %s as %s", method, path, user)
		resp.Body.Close()
	}
	ok(http.MethodPost, "/api/v1/repos", "alice", map[string]string{"name": "priv"})
	ok(http.MethodPut, "/api/v1/repos/priv/members", "alice", map[string]string{"user": "alice", "rank": "owner"})
	ok(http.MethodPut, "/api/v1/repos/priv/members", "alice", map[string]string{"user": "carol", "rank": "viewer"})
	ok(http.MethodPost, "/api/v1/groups", "dana", map[string]string{"name": "eng"})
	ok(http.MethodPut, "/api/v1/repos/priv/group", "alice", map[string]string{"group": "eng"})
	ok(http.MethodPost, "/api/v1/repos", "dana", map[string]string{"name": "open"})
	ok(http.MethodPost, "/api/v1/repos", "alice", map[string]string{"name": "rec"})
	ok(http.MethodPut, "/api/v1/repos/rec/members", "alice", map[string]string{"user": "bob", "rank": "developer"})

	ctx := context.Background()
	mk := func(repo, branch string, base model.OID, path, content string) model.OID {
		t.Helper()
		if !base.IsZero() {
			require.NoError(t, s.Svc.Meta.EnsureTimeline(ctx, model.Timeline{Repo: repo, Anchor: model.RootAnchor, Name: branch}, base, ""))
		}
		blob := model.ObjectOID(model.BlobType, []byte(content), model.SHA1)
		require.NoError(t, s.Svc.PutObjects(ctx, repo, []service.PutObject{{OID: blob, Type: "blob", Data: []byte(content)}}))
		res, err := s.Svc.CreateCommit(ctx, service.CommitRequest{
			Repo: repo, Branch: branch, Base: base, Message: "seed " + path,
			Changes: []service.Change{{Path: path, Blob: blob}},
		})
		require.NoError(t, err)
		return res.Head
	}
	readmeBlob = model.ObjectOID(model.BlobType, []byte("private line\n"), model.SHA1)
	mainHead = mk("priv", "main", model.OID(""), "README.md", "private line\n")
	wipHead = mk("priv", "alice/wip", mainHead, "wip.txt", "alice only wip\n")
	mk("priv", "feat", mainHead, "feat.txt", "feature\n")
	mk("open", "main", model.OID(""), "README.md", "open line\n")
	mk("rec", "main", model.OID(""), "README.md", "record owner line\n")

	resp := apiAs(t, hsURL, http.MethodPost, "/api/v1/repos/priv/merge-requests", "alice",
		map[string]string{"source": "feat", "target": "main", "title": "feat into main"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	resp.Body.Close()
	return mainHead, wipHead, readmeBlob
}

// callStatus answers one call's status code and nothing else.
func callStatus(t *testing.T, hs *httptest.Server, method, path, user string, body any) int {
	t.Helper()
	if raw, ok := body.(string); ok { // a JSON string goes as it is
		return statusAs(t, hs, method, path, user, "pw", raw)
	}
	resp := apiAs(t, hs.URL, method, path, user, body)
	resp.Body.Close()
	return resp.StatusCode
}

// TestJSONReadsTakeFetchPermission: a repository the ledger keeps private
// answers nothing over the API to whoever may not fetch it — the same
// question the git wire asks — and a viewer, who may fetch and no more,
// reads everything.
func TestJSONReadsTakeFetchPermission(t *testing.T) {
	s, _, hs := ledgerStack(t)
	mainHead, _, readmeBlob := readWorld(t, s, hs.URL)
	oid := string(readmeBlob)

	reads := []struct {
		label      string
		method     string
		path, body string
	}{
		{"refs", http.MethodGet, "/api/v1/refs?repo=priv", ""},
		{"log", http.MethodGet, "/api/v1/log?repo=priv", ""},
		{"log by commit id", http.MethodGet, "/api/v1/log?repo=priv&rev=" + string(mainHead), ""},
		{"tree", http.MethodGet, "/api/v1/tree?repo=priv", ""},
		{"raw", http.MethodGet, "/api/v1/repos/priv/raw/README.md", ""},
		{"object", http.MethodGet, "/api/v1/objects?repo=priv&oid=" + oid, ""},
		{"objects locate", http.MethodPost, "/api/v1/objects", `{"repo":"priv","oids":["` + oid + `"]}`},
		{"objects batch", http.MethodPost, "/api/v1/objects/batch", `{"repo":"priv","oids":["` + oid + `"]}`},
		{"fetch-trees", http.MethodPost, "/api/v1/fetch-trees", `{"repo":"priv"}`},
		{"timelines", http.MethodGet, "/api/v1/timelines?repo=priv", ""},
		{"subtrees", http.MethodGet, "/api/v1/subtrees?repo=priv", ""},
		{"resolve", http.MethodPost, "/api/v1/resolve", `{"repo":"priv","rev":"main","path":"README.md"}`},
		{"diff", http.MethodGet, "/api/v1/diff?repo=priv&from=main&to=feat", ""},
		{"blame", http.MethodGet, "/api/v1/blame?repo=priv&rev=main&path=README.md", ""},
		{"merge requests", http.MethodGet, "/api/v1/repos/priv/merge-requests", ""},
		{"members", http.MethodGet, "/api/v1/repos/priv/members", ""},
		{"owner", http.MethodGet, "/api/v1/repos/priv/owner", ""},
		{"branch rules", http.MethodGet, "/api/v1/repos/priv/branch-rules", ""},
		{"group", http.MethodGet, "/api/v1/repos/priv/group", ""},
		{"description", http.MethodGet, "/api/v1/repos/priv/description", ""},
		{"size", http.MethodGet, "/api/v1/repos/priv/size", ""},
	}
	for _, rd := range reads {
		for _, outsider := range []string{"bob", "dana"} {
			assert.Equal(t, http.StatusForbidden, callStatus(t, hs, rd.method, rd.path, outsider, rd.body), "%s: %s is nothing to the repository", rd.label, outsider)
		}
		assert.NotEqual(t, http.StatusForbidden, callStatus(t, hs, rd.method, rd.path, "carol", rd.body), "%s: a viewer reads", rd.label)
		assert.NotEqual(t, http.StatusForbidden, callStatus(t, hs, rd.method, rd.path, "alice", rd.body), "%s: the owner reads", rd.label)
	}
	// An anonymous caller never gets past authentication.
	req, err := http.NewRequest(http.MethodGet, hs.URL+"/api/v1/log?repo=priv", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	// The open repository answers everybody, as before.
	for _, user := range []string{"bob", "dana"} {
		assert.Equal(t, http.StatusOK, callStatus(t, hs, http.MethodGet, "/api/v1/log?repo=open", user, ""), "an ungoverned repository stays open")
	}

	// Writes into a repository the caller cannot fetch: the metadata one
	// that took the write rank alone, and the object upload that took
	// authentication alone, now take access. A viewer may read and not
	// upload; a developer of the repository may.
	upload := `{"repo":"priv","objects":[{"oid":"` + oid + `","type":"blob","data":"cHJpdmF0ZSBsaW5lCg=="}]}`
	assert.Equal(t, http.StatusForbidden, callStatus(t, hs, http.MethodPut, "/api/v1/repos/priv/description", "bob", `{"description":"mine now"}`), "no access: no rewriting the label")
	assert.Equal(t, http.StatusForbidden, callStatus(t, hs, http.MethodPost, "/api/v1/objects/content", "bob", upload), "no access: no object upload")
	assert.Equal(t, http.StatusForbidden, callStatus(t, hs, http.MethodPost, "/api/v1/objects/content", "carol", upload), "a viewer uploads nothing")
	assert.Equal(t, http.StatusOK, callStatus(t, hs, http.MethodPost, "/api/v1/objects/content", "alice", upload))
}

// TestJSONListsKeepToTheCallersStake: the repository list, the group
// assignment table and the workspace-wide merge request list carry what the
// caller has a stake in, and nothing else. The owner on the record holds a
// stake without access: such an owner sees the repository and reads its
// management faces, and still may not read its content — as on the wire.
func TestJSONListsKeepToTheCallersStake(t *testing.T) {
	s, _, hs := ledgerStack(t)
	readWorld(t, s, hs.URL)
	getJSON := func(path, user string, out any) {
		t.Helper()
		resp := apiAs(t, hs.URL, http.MethodGet, path, user, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NoError(t, json.NewDecoder(resp.Body).Decode(out))
		resp.Body.Close()
	}
	repoIDs := func(user string) []string {
		var out struct {
			Repos []service.RepoSummary `json:"repos"`
		}
		getJSON("/api/v1/repos", user, &out)
		ids := make([]string, 0, len(out.Repos))
		for _, r := range out.Repos {
			ids = append(ids, r.ID)
		}
		return ids
	}
	assert.ElementsMatch(t, []string{"open"}, repoIDs("dana"), "an outsider sees the open repositories alone")
	assert.ElementsMatch(t, []string{"open", "rec"}, repoIDs("bob"), "where bob is a developer")
	assert.ElementsMatch(t, []string{"open", "priv"}, repoIDs("carol"), "a viewer of priv, and nothing to rec")
	assert.ElementsMatch(t, []string{"open", "priv", "rec"}, repoIDs("alice"), "the owner on the record of rec, with no access there")
	assert.ElementsMatch(t, []string{"open", "priv", "rec"}, repoIDs("boss"), "the administrator")

	assignments := func(user string) map[string]string {
		var out struct {
			RepoGroups map[string]string `json:"repoGroups"`
		}
		getJSON("/api/v1/groups", user, &out)
		return out.RepoGroups
	}
	assert.Empty(t, assignments("dana"), "an outsider's table names no private repository")
	assert.Equal(t, map[string]string{"priv": "eng"}, assignments("carol"))

	requests := func(user string) []string {
		var out struct {
			MergeRequests []meta.MergeRequestInfo `json:"merge_requests"`
		}
		getJSON("/api/v1/merge-requests", user, &out)
		repos := make([]string, 0, len(out.MergeRequests))
		for _, mr := range out.MergeRequests {
			repos = append(repos, mr.Repo)
		}
		return repos
	}
	assert.Empty(t, requests("dana"), "an outsider's list carries no private request")
	assert.Equal(t, []string{"priv"}, requests("carol"))

	// rec: alice on the record, bob the only member.
	assert.Equal(t, http.StatusOK, callStatus(t, hs, http.MethodGet, "/api/v1/repos/rec/owner", "alice", nil), "the owner reads who owns it")
	assert.Equal(t, http.StatusOK, callStatus(t, hs, http.MethodGet, "/api/v1/repos/rec/branch-rules", "alice", nil), "and the rules")
	assert.Equal(t, http.StatusOK, callStatus(t, hs, http.MethodPut, "/api/v1/repos/rec/branch-rules/main", "alice", map[string]string{"level": "protected"}), "and still sets one")
	assert.Equal(t, http.StatusForbidden, callStatus(t, hs, http.MethodGet, "/api/v1/log?repo=rec", "alice", nil), "but holds no access, as on the wire")
	assert.Equal(t, http.StatusOK, callStatus(t, hs, http.MethodGet, "/api/v1/log?repo=rec", "bob", nil), "the developer does")
}

// countingLedger is the member ledger behind two counters: singles counts
// the per-repository reads, batches the list reads.
type countingLedger struct {
	*meta.MemoryMetaStore
	singles, batches int
}

func (c *countingLedger) MemberRank(ctx context.Context, user, repo string) (string, bool, error) {
	c.singles++
	return c.MemoryMetaStore.MemberRank(ctx, user, repo)
}

func (c *countingLedger) MemberRanks(ctx context.Context, user string, repos []string) (map[string]string, error) {
	c.batches++
	return c.MemoryMetaStore.MemberRanks(ctx, user, repos)
}

// countingStack is ledgerStack with the policy's ledger behind counters,
// and directory rules decorated in as banyand does.
func countingStack(t *testing.T) (*Server, *countingLedger, *httptest.Server) {
	t.Helper()
	ms := meta.NewMemoryMetaStore()
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	s := NewServer(ms, objects, model.SHA1)
	ledger := &countingLedger{MemoryMetaStore: ms}
	tokens := &auth.TokenPolicy{Inner: &auth.StaticPolicy{
		Users:     map[string]string{"alice": "pw", "bob": "pw", "carol": "pw", "dana": "pw", "boss": "pw"},
		Admins:    []string{"boss"},
		RepoState: ms,
	}, Tokens: ms}
	s.Auth = &auth.MemberPolicy{Inner: &auth.SubtreeRulePolicy{Inner: tokens, Rules: ms}, Members: ledger}
	mux := http.NewServeMux()
	s.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	return s, ledger, hs
}

// TestListingsReadTheLedgerOnce: the three listings ask the member ledger
// once for the whole list, not once per repository — the repository list
// was two to five store reads per row, on the console sidebar's way.
func TestListingsReadTheLedgerOnce(t *testing.T) {
	s, ledger, hs := countingStack(t)
	readWorld(t, s, hs.URL)
	for _, tc := range []struct {
		label, path string
	}{
		{"the repository list", "/api/v1/repos"},
		{"the merge request list", "/api/v1/merge-requests"},
		{"the group assignments", "/api/v1/groups"},
	} {
		for _, user := range []string{"carol", "alice", "boss"} {
			ledger.singles, ledger.batches = 0, 0
			resp := apiAs(t, hs.URL, http.MethodGet, tc.path, user, nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, "%s as %s", tc.label, user)
			resp.Body.Close()
			assert.Equal(t, 1, ledger.batches, "%s as %s: one list read", tc.label, user)
			assert.Zero(t, ledger.singles, "%s as %s: no read per repository", tc.label, user)
		}
	}

	// And the list is the same one: what the caller has a stake in.
	var out struct {
		Repos []service.RepoSummary `json:"repos"`
	}
	resp := apiAs(t, hs.URL, http.MethodGet, "/api/v1/repos", "carol", nil)
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	resp.Body.Close()
	ids := make([]string, 0, len(out.Repos))
	for _, repo := range out.Repos {
		ids = append(ids, repo.ID)
	}
	assert.ElementsMatch(t, []string{"open", "priv"}, ids, "a viewer sees the open repositories and her own")
}

// TestAListingTakesTheOwnerFromItsRecord: a listing takes the owner from
// its own record, where a management read asks the policy. The two part
// for one owner — the ledger ranks him owner, and a rule at the root keeps
// him from fetching: he reads the repository's management faces by name,
// and does not meet it in a list.
func TestAListingTakesTheOwnerFromItsRecord(t *testing.T) {
	s, _, hs := countingStack(t)
	readWorld(t, s, hs.URL)
	assert.Equal(t, http.StatusOK, callStatus(t, hs, http.MethodPost, "/api/v1/repos", "alice", map[string]string{"name": "locked"}))
	assert.Equal(t, http.StatusOK, callStatus(t, hs, http.MethodPut, "/api/v1/repos/locked/members", "alice", map[string]string{"user": "bob", "rank": "owner"}))
	require.NoError(t, s.Meta.(meta.SubtreeRuleStore).SetSubtreeRule(context.Background(), "locked", meta.SubtreeRule{Path: "/", Users: []string{"alice"}}))

	assert.Equal(t, http.StatusForbidden, callStatus(t, hs, http.MethodGet, "/api/v1/log?repo=locked", "bob", ""), "the rule keeps the owner from fetching")
	assert.Equal(t, http.StatusOK, callStatus(t, hs, http.MethodGet, "/api/v1/repos/locked/owner", "bob", ""), "the ledger ranks him owner still: the management face reads")
	resp := apiAs(t, hs.URL, http.MethodGet, "/api/v1/repos", "bob", nil)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	assert.Contains(t, string(body), `"rec"`, "the listing carries what he may fetch")
	assert.NotContains(t, string(body), `"locked"`, "and takes the owner from its record, which names alice")
}

// TestJSONReadsKeepToTheVisibleView: within a repository the caller may
// fetch, another user's personal branch is not there — not in the ref and
// timeline listings, not by name, not by commit id — for everyone but its
// owner and the administrators.
func TestJSONReadsKeepToTheVisibleView(t *testing.T) {
	s, _, hs := ledgerStack(t)
	_, wipHead, _ := readWorld(t, s, hs.URL)
	hidden := []struct {
		label, path string
	}{
		{"log by name", "/api/v1/log?repo=priv&rev=alice/wip"},
		{"log by commit id", "/api/v1/log?repo=priv&rev=" + string(wipHead)},
		{"log from a commit id", "/api/v1/log?repo=priv&from=" + string(wipHead)},
		{"tree by name", "/api/v1/tree?repo=priv&rev=alice/wip"},
		{"tree by commit id", "/api/v1/tree?repo=priv&rev=" + string(wipHead)},
		{"raw by name", "/api/v1/repos/priv/raw/wip.txt?rev=alice/wip"},
		{"raw by commit id", "/api/v1/repos/priv/raw/wip.txt?rev=" + string(wipHead)},
		{"blame by name", "/api/v1/blame?repo=priv&rev=alice/wip&path=wip.txt"},
	}
	for _, rd := range hidden {
		assert.Equal(t, http.StatusNotFound, callStatus(t, hs, http.MethodGet, rd.path, "carol", nil), "%s: a viewer of the repository", rd.label)
		assert.Equal(t, http.StatusForbidden, callStatus(t, hs, http.MethodGet, rd.path, "dana", nil), "%s: an outsider has no fetch at all", rd.label)
		assert.NotEqual(t, http.StatusNotFound, callStatus(t, hs, http.MethodGet, rd.path, "alice", nil), "%s: its owner", rd.label)
		assert.NotEqual(t, http.StatusNotFound, callStatus(t, hs, http.MethodGet, rd.path, "boss", nil), "%s: an administrator", rd.label)
	}
	assert.Equal(t, http.StatusNotFound, callStatus(t, hs, http.MethodPost, "/api/v1/resolve", "carol", map[string]string{"repo": "priv", "rev": "alice/wip", "path": "wip.txt"}))
	assert.Equal(t, http.StatusNotFound, callStatus(t, hs, http.MethodPost, "/api/v1/resolve", "carol", map[string]string{"repo": "priv", "rev": string(wipHead), "path": "wip.txt"}))
	assert.Equal(t, http.StatusNotFound, callStatus(t, hs, http.MethodPost, "/api/v1/fetch-trees", "carol", map[string]string{"repo": "priv", "rev": "alice/wip"}))
	assert.Equal(t, http.StatusNotFound, callStatus(t, hs, http.MethodPost, "/api/v1/fetch-trees", "carol", map[string]string{"repo": "priv", "rev": string(wipHead)}))
	// The diff engine takes an ancestry tail; the ref under it is still judged.
	assert.NotEqual(t, http.StatusOK, callStatus(t, hs, http.MethodGet, "/api/v1/diff?repo=priv&from=main&to=alice/wip~1", "carol", nil), "a tail does not unhide the ref")

	// The listings.
	for _, tc := range []struct {
		user   string
		hidden bool
	}{{"carol", true}, {"dana", false}, {"alice", false}, {"boss", false}} {
		resp := apiAs(t, hs.URL, http.MethodGet, "/api/v1/refs?repo=priv", tc.user, nil)
		if tc.user == "dana" {
			assert.Equal(t, http.StatusForbidden, resp.StatusCode, "an outsider lists nothing")
			resp.Body.Close()
			continue
		}
		require.Equal(t, http.StatusOK, resp.StatusCode)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		if tc.hidden {
			assert.NotContains(t, string(body), "alice/wip", "%s: the ref listing", tc.user)
			assert.NotContains(t, string(body), string(wipHead), "%s: nor the hidden tip's id", tc.user)
			assert.Contains(t, string(body), "refs/heads/main", "%s: the rest is listed", tc.user)
		} else {
			assert.Contains(t, string(body), "refs/heads/alice/wip", "%s: sees the personal branch", tc.user)
		}
		resp = apiAs(t, hs.URL, http.MethodGet, "/api/v1/timelines?repo=priv", tc.user, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		body, err = io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		if tc.hidden {
			assert.NotContains(t, string(body), "alice/wip", "%s: the timeline listing", tc.user)
			assert.Contains(t, string(body), `"name":"main"`, "%s: the rest is listed", tc.user)
		} else {
			assert.Contains(t, string(body), "alice/wip", "%s: the timeline listing", tc.user)
		}
	}
}

// proofWorld is readWorld over the member ledger, with the helpers the
// commit-id proofs share. commit lands a commit on a branch the way the
// API's commit handler does, dropping the tips cache as it does;
// pushedQuietly lands one the way a push over the git wire looks to this
// process, which drops nothing.
type proofWorld struct {
	t                 *testing.T
	s                 *Server
	hs                *httptest.Server
	mainHead, wipHead model.OID
}

func newProofWorld(t *testing.T) *proofWorld {
	t.Helper()
	s, _, hs := ledgerStack(t)
	mainHead, wipHead, _ := readWorld(t, s, hs.URL)
	return &proofWorld{t: t, s: s, hs: hs, mainHead: mainHead, wipHead: wipHead}
}

// read answers one log read's status: rev is a branch name or a commit id.
func (w *proofWorld) read(rev, user string) int {
	w.t.Helper()
	return callStatus(w.t, w.hs, http.MethodGet, "/api/v1/log?repo=priv&rev="+rev, user, "")
}

func (w *proofWorld) commit(branch string, base model.OID, path, content string) model.OID {
	w.t.Helper()
	return w.put(branch, base, path, content, true)
}

func (w *proofWorld) pushedQuietly(branch string, base model.OID, path, content string) model.OID {
	w.t.Helper()
	return w.put(branch, base, path, content, false)
}

func (w *proofWorld) put(branch string, base model.OID, path, content string, told bool) model.OID {
	w.t.Helper()
	ctx := context.Background()
	blob := model.ObjectOID(model.BlobType, []byte(content), model.SHA1)
	require.NoError(w.t, w.s.Svc.PutObjects(ctx, "priv", []service.PutObject{{OID: blob, Type: "blob", Data: []byte(content)}}))
	require.NoError(w.t, w.s.Svc.Meta.EnsureTimeline(ctx, model.Timeline{Repo: "priv", Anchor: model.RootAnchor, Name: branch}, base, ""))
	res, err := w.s.Svc.CreateCommit(ctx, service.CommitRequest{
		Repo: "priv", Branch: branch, Base: base, Message: "seed " + path,
		Changes: []service.Change{{Path: path, Blob: blob}},
	})
	require.NoError(w.t, err)
	if told {
		w.s.tips.drop("priv")
	}
	return res.Head
}

// rawHead answers a branch's own timeline head.
func (w *proofWorld) rawHead(branch string) model.OID {
	w.t.Helper()
	st, err := w.s.Meta.Timeline(context.Background(), model.Timeline{Repo: "priv", Anchor: model.RootAnchor, Name: branch})
	require.NoError(w.t, err)
	return st.Head
}

// land opens a merge request from source into target and merges it, as alice.
func (w *proofWorld) land(source, target string) {
	w.t.Helper()
	resp := apiAs(w.t, w.hs.URL, http.MethodPost, "/api/v1/repos/priv/merge-requests", "alice",
		map[string]string{"source": source, "target": target, "title": source + " into " + target})
	require.Equal(w.t, http.StatusCreated, resp.StatusCode)
	var mr struct {
		IID int `json:"iid"`
	}
	require.NoError(w.t, json.NewDecoder(resp.Body).Decode(&mr))
	resp.Body.Close()
	resp = apiAs(w.t, w.hs.URL, http.MethodPost, "/api/v1/repos/priv/merge-requests/"+strconv.Itoa(mr.IID)+"/merge", "alice", nil)
	require.Equal(w.t, http.StatusOK, resp.StatusCode)
	resp.Body.Close()
}

// TestJSONCommitIdsAreJudgedByProof: a commit id is refused when it is
// proven to sit below a withheld ref alone, and read in every case the proof
// cannot make. A personal branch's commits become main's once a merge
// request lands them — its merge commits too, which sit below main's own
// head, the one the timelines listing names — and a deleted branch's
// commits sit below no ref at all. An annotated tag holds out the commit it
// names: with the tag on main the walk over what is shown runs to its end,
// and the personal branch's commit is proven out.
func TestJSONCommitIdsAreJudgedByProof(t *testing.T) {
	w := newProofWorld(t)
	s, mainHead, wipHead := w.s, w.mainHead, w.wipHead

	// An annotated tag on main.
	tagRaw := []byte("object " + string(mainHead) + "\ntype commit\ntag v1\n" +
		"tagger alice <alice@x> 1700000000 +0000\n\nrelease\n")
	tagOID := model.ObjectOID(model.TagType, tagRaw, model.SHA1)
	require.NoError(t, s.Svc.PutObjects(context.Background(), "priv", []service.PutObject{{OID: tagOID, Type: "tag", Data: tagRaw}}))
	assert.Equal(t, http.StatusOK, callStatus(t, w.hs, http.MethodPost, "/api/v1/refs", "alice",
		map[string]string{"repo": "priv", "name": "refs/tags/v1", "new": string(tagOID)}))
	assert.Equal(t, http.StatusOK, w.read(string(mainHead), "carol"), "the tagged commit, held out by the tag")
	assert.Equal(t, http.StatusNotFound, w.read(string(wipHead), "carol"), "the personal branch's commit stays out")

	// A second personal branch, then deleted: its commits are below no ref.
	goneHead := w.commit("alice/gone", mainHead, "gone.txt", "gone\n")
	assert.Equal(t, http.StatusNotFound, w.read(string(goneHead), "carol"), "a personal branch's commit")
	tl := model.Timeline{Repo: "priv", Anchor: model.RootAnchor, Name: "alice/gone"}
	require.NoError(t, s.Meta.CASHead(context.Background(), tl, goneHead, ""), "the owner deletes it")
	s.tips.drop("priv")
	assert.Equal(t, http.StatusOK, w.read(string(goneHead), "carol"), "below no ref: read, as a landed request's history is")

	// The branch takes another of alice's branches: its merge commit is the
	// branch's alone.
	w.commit("alice/wip2", wipHead, "wip2.txt", "more wip\n")
	w.land("alice/wip2", "alice/wip")
	mergeOnBranch := w.rawHead("alice/wip")
	assert.NotEqual(t, wipHead, mergeOnBranch, "the branch's head is now a merge commit")
	assert.Equal(t, http.StatusNotFound, w.read(string(mergeOnBranch), "carol"), "the merge commit on the personal branch")

	// Then it lands on main.
	w.land("alice/wip", "main")
	assert.Equal(t, http.StatusOK, w.read(string(mergeOnBranch), "carol"), "landed on main: the branch's merge commit is the target's")
	assert.Equal(t, http.StatusOK, w.read(string(wipHead), "carol"), "and so is its first commit")
	assert.Equal(t, http.StatusNotFound, w.read("alice/wip", "carol"), "the branch itself is back behind the policy")
}

// TestCommitIdReadsTakeFreshTips: the tips a commit id is judged against
// are kept for a while, and a commit they do not show is judged again
// against tips read at that moment. A commit a withheld branch takes in
// behind this process's back — a push over the git wire — is refused as
// soon as the second reading is due; a commit a shown branch takes in reads
// through either reading.
func TestCommitIdReadsTakeFreshTips(t *testing.T) {
	w := newProofWorld(t)
	assert.Equal(t, http.StatusNotFound, w.read(string(w.wipHead), "carol"), "the reading is taken")

	fresh := tipsFresh
	t.Cleanup(func() { tipsFresh = fresh })
	tipsFresh = 0 // the second judgement reads the tips every time

	more := w.pushedQuietly("alice/wip", w.wipHead, "more.txt", "more\n")
	assert.Equal(t, http.StatusNotFound, w.read(string(more), "carol"), "a commit the withheld branch just took in")
	assert.Equal(t, http.StatusNotFound, w.read(string(w.wipHead), "carol"), "and the one under it still")

	newMain := w.pushedQuietly("main", w.mainHead, "next.txt", "next\n")
	assert.Equal(t, http.StatusOK, w.read(string(newMain), "carol"), "a commit the shown branch just took in")
}

// TestAnOpenMergeRequestPublishesItsBranches: a merge request is every
// fetcher's to read, and its page reads both of its branches — the diff and
// the commits, by name and by id — so for as long as it is open the branches
// are readable whatever the policy hides of them. The listings keep to the
// policy's view, an outsider still has no fetch, and a closed request
// publishes nothing.
func TestAnOpenMergeRequestPublishesItsBranches(t *testing.T) {
	s, _, hs := ledgerStack(t)
	_, wipHead, _ := readWorld(t, s, hs.URL)
	reads := []struct {
		label, path string
	}{
		{"log by name", "/api/v1/log?repo=priv&rev=alice/wip"},
		{"log by commit id", "/api/v1/log?repo=priv&rev=" + string(wipHead)},
		{"tree by name", "/api/v1/tree?repo=priv&rev=alice/wip"},
		{"raw by name", "/api/v1/repos/priv/raw/wip.txt?rev=alice/wip"},
		{"resolve by id", "/api/v1/resolve"},
	}
	status := func(path, user string) int {
		if path == "/api/v1/resolve" {
			return callStatus(t, hs, http.MethodPost, path, user, map[string]string{"repo": "priv", "rev": string(wipHead), "path": "wip.txt"})
		}
		return callStatus(t, hs, http.MethodGet, path, user, "")
	}
	open := func(source, target string) int {
		resp := apiAs(t, hs.URL, http.MethodPost, "/api/v1/repos/priv/merge-requests", "alice",
			map[string]string{"source": source, "target": target, "title": source + " into " + target})
		resp.Body.Close()
		return resp.StatusCode
	}
	transition := func(iid, action string) {
		assert.Equal(t, http.StatusOK, callStatus(t, hs, http.MethodPost, "/api/v1/repos/priv/merge-requests/"+iid+"/"+action, "alice", nil))
	}
	listed := func() string {
		resp := apiAs(t, hs.URL, http.MethodGet, "/api/v1/refs?repo=priv", "carol", nil)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		return string(body)
	}
	for _, rd := range reads {
		assert.Equal(t, http.StatusNotFound, status(rd.path, "carol"), "before: %s", rd.label)
	}

	assert.Equal(t, http.StatusCreated, open("alice/wip", "main"))
	for _, rd := range reads {
		assert.NotEqual(t, http.StatusNotFound, status(rd.path, "carol"), "open from the personal branch: %s", rd.label)
		assert.Equal(t, http.StatusForbidden, status(rd.path, "dana"), "an outsider has no fetch: %s", rd.label)
	}
	assert.NotContains(t, listed(), "alice/wip", "the ref listing keeps to the policy's view")

	transition("2", "close")
	for _, rd := range reads {
		assert.Equal(t, http.StatusNotFound, status(rd.path, "carol"), "closed: %s", rd.label)
	}
	transition("2", "reopen")
	for _, rd := range reads {
		assert.NotEqual(t, http.StatusNotFound, status(rd.path, "carol"), "reopened: %s", rd.label)
	}

	// The request's target is a personal branch too.
	transition("2", "close")
	assert.Equal(t, http.StatusCreated, open("feat", "alice/wip"))
	for _, rd := range reads {
		assert.NotEqual(t, http.StatusNotFound, status(rd.path, "carol"), "the request's target: %s", rd.label)
	}
}
