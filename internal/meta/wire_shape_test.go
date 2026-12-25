package meta_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// TestWireEnvelopes pins what each meta endpoint puts on the wire: the
// status, the top-level keys, whether a list answers [] or null, and the
// error code. A gateway of an older or newer release decodes these shapes,
// so the two ends of the RPC may be reorganized but not reworded — and the
// shape is the endpoint's, not the backend's: every store of the matrix
// answers alike (mysql and postgres included where their DSNs are set).
func TestWireEnvelopes(t *testing.T) {
	for name, open := range meta.OpenersForTest() {
		t.Run(name, func(t *testing.T) {
			store, done := open(t)
			defer done()
			probeEnvelopes(t, store)
		})
	}
}

func probeEnvelopes(t *testing.T, ms meta.MetaStore) {
	t.Helper()
	ctx := t.Context()
	must(t, ms.CreateRepo(ctx, "r", model.SHA1))
	must(t, ms.PutPack(ctx, "r", "p1", []model.OID{"a1"}, []string{"n1"}))
	must(t, ms.EnsureTimeline(ctx, model.Timeline{Repo: "r", Anchor: model.RootAnchor, Name: "main"}, "h1", ""))
	must(t, ms.SetRepoBlob(ctx, "r", "k", []byte("hi")))
	srv := httptest.NewServer(refsMux(ms))
	t.Cleanup(srv.Close)

	// bare drops the optional rule store: its endpoints answer NO_STORE.
	bare := httptest.NewServer(refsMux(struct{ meta.MetaStore }{ms}))
	t.Cleanup(bare.Close)

	cases := []struct{ name, path, body string }{
		{"put-pack", "/internal/meta/put-pack", `{"repo":"r","pack_oid":"p2","objects":["b1"],"nodes":["n1"]}`},
		{"get-pack", "/internal/meta/get-pack", `{"repo":"r","pack_oid":"p1"}`},
		{"get-pack missing", "/internal/meta/get-pack", `{"repo":"r","pack_oid":"pX"}`},
		{"list-packs", "/internal/meta/list-packs", `{"repo":"r"}`},
		{"list-packs empty", "/internal/meta/list-packs", `{"repo":"none"}`},
		{"pack-objects", "/internal/meta/pack-objects", `{"repo":"r","pack_oid":"p1"}`},
		{"drop-pack", "/internal/meta/drop-pack", `{"repo":"r","pack_oid":"p2"}`},
		{"set-pack-nodes", "/internal/meta/set-pack-nodes", `{"repo":"r","pack_oid":"p1","nodes":["n1","n2"]}`},
		{"set-pack-group", "/internal/meta/set-pack-group", `{"repo":"r","pack_oid":"p1","group":"g1","seq":0,"copies":"AwAqBw=="}`},
		{"pack-group", "/internal/meta/pack-group", `{"repo":"r","group":"g1"}`},
		{"pack-group unknown", "/internal/meta/pack-group", `{"repo":"r","group":"nope"}`},
		{"locate", "/internal/meta/locate", `{"repo":"r","oids":["a1","zz"]}`},
		{"locate nothing", "/internal/meta/locate", `{"repo":"r","oids":["zz"]}`},
		{"create-repo", "/internal/meta/create-repo", `{"repo":"r2","algo":0}`},
		{"create-repo taken", "/internal/meta/create-repo", `{"repo":"r2","algo":0}`},
		{"get-repo", "/internal/meta/get-repo", `{"repo":"r"}`},
		{"get-repo missing", "/internal/meta/get-repo", `{"repo":"nope"}`},
		{"list-repos", "/internal/meta/list-repos", `{}`},
		{"list-repos no body", "/internal/meta/list-repos", ``},
		{"rename-repo", "/internal/meta/rename-repo", `{"from":"r2","to":"r3"}`},
		{"begin-rename", "/internal/meta/begin-rename", `{"from":"r3","to":"r4"}`},
		{"fenced write", "/internal/meta/set-placement", `{"repo":"r3","replicas":2}`},
		{"self link", "/internal/meta/set-repo-parent", `{"repo":"r","parent":"r"}`},
		{"abort-rename", "/internal/meta/abort-rename", `{"from":"r3","to":"r4"}`},
		{"delete-repo", "/internal/meta/delete-repo", `{"repo":"r3"}`},
		{"set-force-push", "/internal/meta/set-force-push", `{"repo":"r","enabled":true}`},
		{"set-repo-parent", "/internal/meta/set-repo-parent", `{"repo":"r","parent":""}`},
		{"set-repo-description", "/internal/meta/set-repo-description", `{"repo":"r","description":"d"}`},
		{"set-repo-owner", "/internal/meta/set-repo-owner", `{"repo":"r","owner":"alice"}`},
		{"set-default-branch", "/internal/meta/set-default-branch", `{"repo":"r","branch":"main"}`},
		{"hooks list", "/internal/meta/hooks", `{"repo":"r"}`},
		{"hooks set", "/internal/meta/hooks", `{"repo":"r","hook":{"id":"notify","events":["pre-receive"],"url":"http://h"}}`},
		{"hooks delete", "/internal/meta/hooks/delete", `{"repo":"r","id":"notify"}`},
		{"branch-rules", "/internal/meta/branch-rules", `{"repo":"r"}`},
		{"branch-rule", "/internal/meta/branch-rule", `{"repo":"r","anchor":"","branch":"main"}`},
		{"put-branch-rule", "/internal/meta/put-branch-rule", `{"rule":{"repo":"r","branch":"main"}}`},
		{"put-branch-rule refused", "/internal/meta/put-branch-rule", `{"rule":{"repo":"r","branch":"bad name"}}`},
		{"delete-branch-rule", "/internal/meta/delete-branch-rule", `{"repo":"r","anchor":"","branch":"nope"}`},
		{"branch-rules no store", bare.URL + "/internal/meta/branch-rules", `{"repo":"r"}`},
		{"branch-rule no store", bare.URL + "/internal/meta/branch-rule", `{"repo":"r","anchor":"","branch":"main"}`},
		{"put-branch-rule no store", bare.URL + "/internal/meta/put-branch-rule", `{"rule":{"repo":"r","branch":"x"}}`},
		{"delete-branch-rule no store", bare.URL + "/internal/meta/delete-branch-rule", `{"repo":"r","anchor":"","branch":"main"}`},
		{"repo-blob set", "/internal/meta/repo-blob", `{"repo":"r","key":"k2","data":"aGk="}`},
		{"repo-blob get", "/internal/meta/repo-blob/get", `{"repo":"r","key":"k"}`},
		{"repo-blob get missing", "/internal/meta/repo-blob/get", `{"repo":"r","key":"nope"}`},
		{"pool/link", "/internal/meta/pool/link", `{"member":"r","pool":"@pools/p","upstream":false}`},
		{"pool/unlink", "/internal/meta/pool/unlink", `{"member":"r"}`},
		{"pool/of", "/internal/meta/pool/of", `{"member":"r"}`},
		{"pool/list", "/internal/meta/pool/list", `{}`},
		{"pool/list no body", "/internal/meta/pool/list", ``},
		{"pool/delete", "/internal/meta/pool/delete", `{"pool":"@pools/p"}`},
		{"timeline", "/internal/meta/timeline", `{"repo":"r","anchor":"/","name":"main"}`},
		{"timeline unknown", "/internal/meta/timeline", `{"repo":"r","anchor":"/","name":"dev"}`},
		{"cas-head", "/internal/meta/cas-head", `{"repo":"r","anchor":"/","name":"main","expected":"h1","next":"h2"}`},
		{"cas-head stale", "/internal/meta/cas-head", `{"repo":"r","anchor":"/","name":"main","expected":"stale","next":"h3"}`},
		{"ensure-timeline", "/internal/meta/ensure-timeline", `{"repo":"r","anchor":"/","name":"dev","head":"","base":""}`},
		{"timeline-base", "/internal/meta/timeline-base", `{"repo":"r","anchor":"/","name":"main","base":"h0"}`},
		{"list-timelines", "/internal/meta/list-timelines", `{"repo":"r","anchor":"/"}`},
		{"list-timelines empty", "/internal/meta/list-timelines", `{"repo":"none","anchor":"/"}`},
		{"list-all-timelines", "/internal/meta/list-all-timelines", `{"repo":"r"}`},
		{"list-all-timelines empty", "/internal/meta/list-all-timelines", `{"repo":"none"}`},
		{"list-timeline-tips", "/internal/meta/list-timeline-tips", `{"repo":"r"}`},
		{"list-timeline-tips empty", "/internal/meta/list-timeline-tips", `{"repo":"none"}`},
		{"set-placement", "/internal/meta/set-placement", `{"repo":"r","replicas":2}`},
		{"get-placement", "/internal/meta/get-placement", `{"repo":"r"}`},
		{"stage-pack", "/internal/meta/stage-pack", `{"repo":"r","pack_oid":"sp","objects":["o9"],"nodes":["n1"]}`},
		{"commit-pack", "/internal/meta/commit-pack", `{"repo":"r","pack_oid":"sp","objects":["o9"]}`},
		{"drop-staged-pack", "/internal/meta/drop-staged-pack", `{"repo":"r","pack_oid":"sp"}`},
		{"staged-packs", "/internal/meta/staged-packs", `{"repo":"r"}`},
		{"undecodable body", "/internal/meta/get-repo", `{repo`},
	}
	// Baseline taken from the hand-written handlers before the endpoint
	// table replaced them; every list answers an array whatever the backend.
	want := map[string]string{
		"put-pack":                    "200 ok",
		"get-pack":                    "200 pack",
		"get-pack missing":            "404 PACK_NOT_FOUND",
		"list-packs":                  "200 packs",
		"list-packs empty":            "200 packs",
		"pack-objects":                "200 objects",
		"drop-pack":                   "200 ok",
		"set-pack-nodes":              "200 ok",
		"set-pack-group":              "200 ok",
		"pack-group":                  "200 chunks",
		"pack-group unknown":          "200 chunks",
		"locate":                      "200 found",
		"locate nothing":              "200 found",
		"create-repo":                 "200 ok",
		"create-repo taken":           "409 REPO_EXISTS",
		"get-repo":                    "200 repo",
		"get-repo missing":            "404 REPO_NOT_FOUND",
		"list-repos":                  "200 repos",
		"list-repos no body":          "200 repos",
		"rename-repo":                 "200 ok",
		"begin-rename":                "200 ok",
		"fenced write":                "409 REPO_RENAMING",
		"self link":                   "400 REPO_PARENT_CYCLE",
		"abort-rename":                "200 ok",
		"delete-repo":                 "200 ok",
		"set-force-push":              "200 ok",
		"set-repo-parent":             "200 ok",
		"set-repo-description":        "200 ok",
		"set-repo-owner":              "200 ok",
		"set-default-branch":          "200 ok",
		"hooks list":                  "200 hooks",
		"hooks set":                   "200 ok",
		"hooks delete":                "200 ok",
		"branch-rules":                "200 rules",
		"branch-rule":                 "200 has,rule",
		"put-branch-rule":             "200 ok",
		"put-branch-rule refused":     "400 BRANCH_RULE_INVALID",
		"delete-branch-rule":          "200 ok",
		"branch-rules no store":       "501 NO_STORE",
		"branch-rule no store":        "501 NO_STORE",
		"put-branch-rule no store":    "501 NO_STORE",
		"delete-branch-rule no store": "501 NO_STORE",
		"repo-blob set":               "200 ok",
		"repo-blob get":               "200 data",
		"repo-blob get missing":       "404 BLOB_NOT_FOUND",
		"pool/link":                   "200 ok",
		"pool/unlink":                 "200 ok",
		"pool/of":                     "200 linked,pool",
		"pool/list":                   "200 members",
		"pool/list no body":           "200 members",
		"pool/delete":                 "200 ok",
		"timeline":                    "200 base,head",
		"timeline unknown":            "404 TIMELINE_UNKNOWN",
		"cas-head":                    "200 ok",
		"cas-head stale":              "409 NON_FAST_FORWARD",
		"ensure-timeline":             "200 ok",
		"timeline-base":               "200 ok",
		"list-timelines":              "200 timelines",
		"list-timelines empty":        "200 timelines",
		"list-all-timelines":          "200 timelines",
		"list-all-timelines empty":    "200 timelines",
		"list-timeline-tips":          "200 timelines",
		"list-timeline-tips empty":    "200 timelines",
		"set-placement":               "200 ok",
		"get-placement":               "200 replicas",
		"stage-pack":                  "200 ok",
		"commit-pack":                 "200 owned",
		"drop-staged-pack":            "409 PACK_NOT_STAGED",
		"staged-packs":                "200 objects",
		"undecodable body":            "500 INTERNAL",
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := c.path
			if !strings.HasPrefix(path, "http") {
				path = srv.URL + path
			}
			shape := probe(t, path, c.body)
			if got := want[c.name]; got != shape {
				t.Errorf("envelope = %q, want %q\n\t(%q: %q,)", shape, got, c.name, shape)
			}
		})
	}
}

// The requests are part of the contract as much as the answers: the hooks
// endpoint answers a list or an ack by what the request carries, so a
// listing carries its repository and nothing else — a "hook":null is the
// table's to drop, not the wire's to carry. And a code the client knows
// comes back as the error it names: the service words an error as its own
// text, so a message that begins with the sentinel's is not prefixed with
// it again, and any other wording keeps the sentinel in front of it.
func TestWireRequestsAndCodes(t *testing.T) {
	var sent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		sent = r.URL.Path + " " + string(raw)
		_, _ = w.Write([]byte(`{"hooks":[]}`))
	}))
	t.Cleanup(srv.Close)

	m := &meta.RemoteMeta{Refs: meta.NewRefsClient(srv.URL)}
	if _, err := m.ListHooks(t.Context(), "r"); err != nil {
		t.Fatal(err)
	}
	if got := sent; got != `/internal/meta/hooks {"repo":"r"}` {
		t.Errorf("hook listing request = %s", got)
	}

	for _, tc := range []struct{ code, message, want string }{
		{"NO_STORE", "branch rules not available", "branch rules not available"},
		{"REPO_RENAMING", "repo rename in progress: r3", "repo rename in progress: r3"},
		{"REPO_RENAMING", "r3 is being renamed", "repo rename in progress: r3 is being renamed"},
	} {
		coded := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"` + tc.code + `","message":` + strconv.Quote(tc.message) + `}}`))
		}))
		m := &meta.RemoteMeta{Refs: meta.NewRefsClient(coded.URL)}
		_, err := m.BranchRules(t.Context(), "r")
		coded.Close()
		if err == nil || err.Error() != tc.want {
			t.Errorf("%s %q read back as %v, want %q", tc.code, tc.message, err, tc.want)
		}
	}
}

// probe posts one request and summarizes the answer.
func probe(t *testing.T, path, body string) string {
	t.Helper()
	resp, err := http.Post(path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		var we struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &we) == nil && we.Error.Code != "" {
			return fmt.Sprintf("%d %s", resp.StatusCode, we.Error.Code)
		}
		return fmt.Sprintf("%d plain %q", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("not a JSON object: %v: %.80q", err, raw)
	}
	keys := make([]string, 0, len(top))
	for k, v := range top {
		if bytes.Equal(v, []byte("null")) {
			k += ":null"
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return fmt.Sprintf("200 %s", strings.Join(keys, ","))
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
