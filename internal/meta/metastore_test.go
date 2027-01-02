package meta

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/tokenid"
)

// The conformance suite runs identically against every MetaStore backend:
// behavioral parity is the contract that makes the backend swappable
// (docs/storage/storage.md §2.1). The concurrent-CAS case doubles as the SQLite
// busy/WAL serialization exercise.
//
// metaOpeners is the shared backend matrix — every store-level battery
// (conformance, the rename fence) runs it, so the cluster backends cannot
// drift behind the file backends. mysql/postgres join when their DSN is
// provided — locally via Docker (docs/storage/ha.md), in CI via service containers:
//
//	BANYAN_TEST_MYSQL_DSN="root:banyan@tcp(127.0.0.1:3306)/banyan?charset=utf8mb4"
//	BANYAN_TEST_POSTGRES_DSN="postgres://postgres:banyan@127.0.0.1:5432/banyan?sslmode=disable"
func metaOpeners() map[string]func(*testing.T) (MetaStore, func()) {
	open := map[string]func(*testing.T) (MetaStore, func()){
		"mem": func(*testing.T) (MetaStore, func()) {
			return NewMemoryMetaStore(), func() {}
		},
		"sqlite": func(t *testing.T) (MetaStore, func()) {
			s, err := NewSQLiteMetaStore(filepath.Join(t.TempDir(), "meta.db"))
			if err != nil {
				t.Fatalf("open sqlite: %v", err)
			}
			return s, func() { s.Close() }
		},
	}
	for backend, env := range map[string]string{
		"mysql":    "BANYAN_TEST_MYSQL_DSN",
		"postgres": "BANYAN_TEST_POSTGRES_DSN",
	} {
		dsn := os.Getenv(env)
		if dsn == "" {
			continue
		}
		open[backend] = func(t *testing.T) (MetaStore, func()) {
			// Service-container readiness hedge: mysql:8's init phase answers
			// mysqladmin ping from its TEMP server, so the job may start while
			// the final server is still taking over — the first connect's EOF
			// surfaces as 'ping: invalid connection'. Retry the open briefly
			// (test infrastructure; the product path stays fail-fast).
			var s *SQLMetaStore
			var err error
			for i := 0; i < 4; i++ {
				s, err = NewSQLMetaStore(backend, dsn)
				if err == nil {
					break
				}
				time.Sleep(2 * time.Second)
			}
			if err != nil {
				t.Fatalf("open %s: %v", backend, err)
			}
			dropAllTables(t, s)
			if err := s.applySchema(t.Context()); err != nil {
				t.Fatalf("reschema %s: %v", backend, err)
			}
			return s, func() { s.Close() }
		}
	}
	return open
}

func TestMetaStoreConformance(t *testing.T) {
	for name, o := range metaOpeners() {
		t.Run(name, func(t *testing.T) {
			m, done := o(t)
			defer done()
			runMetaConformance(t, m)
			runStagedPacks(t, m)
			tr, ok := m.(TokenRegistry)
			if !ok {
				t.Fatal("metadata-owning store must implement TokenRegistry")
			}
			runTokenRegistry(t, tr)
			runSubtreeRules(t, m)
		})
	}
}

// dropAllTables wipes the schema on a shared cluster database so each
// battery starts empty (the file backends get a fresh file). Every table
// applySchema creates must be listed here — a missed table survives runs
// and turns the shared-DB suites order-dependent (the users table did
// exactly that: an earlier battery's account leaked into the store
// conformance listing on the CI matrix).
func dropAllTables(t *testing.T, s *SQLMetaStore) {
	t.Helper()
	for _, table := range []string{
		"merge_request_comments", "merge_request_approvals", "merge_requests", "branch_rules",
		"rename_fence", "repo_pools", "repo_blobs", "hooks", "placement",
		"objects", "pack_nodes", "packs", "timelines", "repos", "tokens",
		"subtree_rules", "meta_migrations",
		"ssh_keys", "repo_group_members", "repo_members", "repo_group_labels", "repo_groups", "users",
		"identities", "notify_outbox",
	} {
		if _, err := s.db.Exec("DROP TABLE IF EXISTS " + table); err != nil {
			t.Fatalf("drop %s: %v", table, err)
		}
	}
}

// seedRepoRows writes one row into every table the optional stores keep by
// repository name, so a rename and a delete can be held to carrying and
// dropping all of them. The group eng must exist.
func seedRepoRows(t *testing.T, m MetaStore, repo string) {
	t.Helper()
	ctx := context.Background()
	if mr, ok := m.(MergeRequestStore); ok {
		if _, err := mr.CreateMergeRequest(ctx, MergeRequestInfo{Repo: repo, Title: "one", Source: "feat", Target: "main",
			State: MergeRequestStateOpen, Author: "alice", SourceHead: "a1", CreatedAt: 1, UpdatedAt: 1}); err != nil {
			t.Fatalf("seed merge request: %v", err)
		}
		if err := mr.AddApproval(ctx, repo, 1, "bob", 2); err != nil {
			t.Fatalf("seed approval: %v", err)
		}
	}
	if cs, ok := m.(MergeRequestCommentStore); ok {
		if _, err := cs.CreateMergeRequestComment(ctx, MergeRequestComment{Repo: repo, IID: 1, Author: "alice", Kind: CommentKindComment, Body: "first", CreatedAt: 1}); err != nil {
			t.Fatalf("seed comment: %v", err)
		}
	}
	if br, ok := m.(BranchRuleStore); ok {
		if err := br.PutBranchRule(ctx, BranchRule{Repo: repo, Branch: "main", Level: RuleProtected, Approvals: 1}); err != nil {
			t.Fatalf("seed branch rule: %v", err)
		}
		if err := br.PutBranchRule(ctx, BranchRule{Repo: repo, Anchor: "/lib", Branch: "main", DirectPush: RuleDeveloper}); err != nil {
			t.Fatalf("seed subtree branch rule: %v", err)
		}
	}
	if gs, ok := m.(GroupStore); ok {
		if err := gs.SetRepoGroup(ctx, repo, "eng"); err != nil {
			t.Fatalf("seed group label: %v", err)
		}
	}
	if ms, ok := m.(MemberStore); ok {
		if err := ms.SetRepoMember(ctx, repo, Member{User: "carol", Rank: RankDeveloper, AddedBy: "alice", AddedAt: 1}); err != nil {
			t.Fatalf("seed member: %v", err)
		}
	}
}

// checkRepoRows reads what seedRepoRows wrote back under repo: every table
// holds its row and the stored copies name repo — or nothing is left.
func checkRepoRows(t *testing.T, m MetaStore, repo string, want bool) {
	t.Helper()
	ctx := context.Background()
	wantCount := 0
	if want {
		wantCount = 1
	}
	// The approval and comment listings answer a missing merge request
	// with an error; that is how they say none.
	one := func(table string, n int, err error) {
		t.Helper()
		if errors.Is(err, ErrMergeRequestUnknown) {
			n, err = 0, nil
		}
		if err != nil {
			t.Fatalf("%s under %s: %v", table, repo, err)
		}
		if n != wantCount {
			t.Fatalf("%s under %s: %d rows, want %d", table, repo, n, wantCount)
		}
	}
	named := func(table, name string) {
		t.Helper()
		if want && name != repo {
			t.Fatalf("%s under %s names repository %q", table, repo, name)
		}
	}
	if mr, ok := m.(MergeRequestStore); ok {
		mrs, err := mr.ListMergeRequests(ctx, repo, "")
		one("merge requests", len(mrs), err)
		if len(mrs) == 1 {
			named("merge request", mrs[0].Repo)
		}
		users, err := mr.ListApprovals(ctx, repo, 1)
		one("approvals", len(users), err)
	}
	if cs, ok := m.(MergeRequestCommentStore); ok {
		comments, err := cs.ListMergeRequestComments(ctx, repo, 1)
		one("comments", len(comments), err)
		if len(comments) == 1 {
			named("comment", comments[0].Repo)
		}
	}
	if br, ok := m.(BranchRuleStore); ok {
		// Two rules are seeded, the root's and one under /lib: the key is
		// (repo, anchor, branch), so a rename has to carry both.
		rules, err := br.BranchRules(ctx, repo)
		one("branch rules", len(rules)/2, err)
		if len(rules)%2 != 0 {
			t.Fatalf("branch rules under %s: %d rows, half of a seeded pair is missing", repo, len(rules))
		}
		for _, rule := range rules {
			named("branch rule", rule.Repo)
		}
	}
	if gs, ok := m.(GroupStore); ok {
		labels, err := gs.RepoGroups(ctx)
		if err != nil {
			t.Fatalf("group labels: %v", err)
		}
		if _, labeled := labels[repo]; labeled != want {
			t.Fatalf("group label under %s: %v, want %v", repo, labeled, want)
		}
	}
	if ms, ok := m.(MemberStore); ok {
		members, err := ms.RepoMembers(ctx, repo)
		one("members", len(members), err)
	}
}

func runMetaConformance(t *testing.T, m MetaStore) {
	t.Helper()
	ctx := context.Background()

	// --- repo registry ---
	if err := m.CreateRepo(ctx, "r1", model.SHA1); err != nil {
		t.Fatalf("create repo: %v", err)
	}
	if err := m.CreateRepo(ctx, "r1", model.SHA1); err == nil {
		t.Fatal("duplicate CreateRepo must fail")
	}
	info, err := m.GetRepo(ctx, "r1")
	if err != nil || info.DefaultBranch != "main" {
		t.Fatalf("get repo = %+v, %v", info, err)
	}
	if _, err := m.GetRepo(ctx, "nope"); !errors.Is(err, ErrRepoNotFound) {
		t.Fatalf("missing repo error = %v, want ErrRepoNotFound", err)
	}
	// --- the repository owner (docs/design/branch-protection.md §6) ---
	if err := m.SetRepoOwner(ctx, "r1", "alice"); err != nil {
		t.Fatalf("set owner: %v", err)
	}
	if info, err = m.GetRepo(ctx, "r1"); err != nil || info.Owner != "alice" {
		t.Fatalf("owner = %q, err = %v", info.Owner, err)
	}
	if err := m.SetRepoOwner(ctx, "nope", "alice"); !errors.Is(err, ErrRepoNotFound) {
		t.Fatalf("owner on a missing repo = %v, want ErrRepoNotFound", err)
	}
	// A new repository records no owner until someone names one.
	if err := m.CreateRepo(ctx, "r-fork", model.SHA1); err != nil {
		t.Fatalf("create fork repo: %v", err)
	}
	if info, err = m.GetRepo(ctx, "r-fork"); err != nil || info.Owner != "" {
		t.Fatalf("a fresh repository has owner %q", info.Owner)
	}

	// --- central pack + object index ---
	oids := []model.OID{"a1", "a2", "a3"}
	if err := m.PutPack(ctx, "r1", "p1", oids, []string{"n1", "n2"}); err != nil {
		t.Fatalf("putpack: %v", err)
	}
	// Idempotent re-registration (immutable packs, first writer wins).
	if err := m.PutPack(ctx, "r1", "p1", oids, []string{"n1", "n2"}); err != nil {
		t.Fatalf("putpack idempotent: %v", err)
	}
	if err := m.PutPack(ctx, "nope", "p1", oids, []string{"n1"}); !errors.Is(err, ErrRepoNotFound) {
		t.Fatalf("putpack unknown repo = %v", err)
	}
	// A pack with no holder is refused, not recorded: it could never be
	// read back. The stores must agree on that — the memory store used to
	// index out of range on the first object instead.
	if err := m.PutPack(ctx, "r1", "p-no-nodes", []model.OID{"a9"}, nil); err == nil {
		t.Fatal("putpack without nodes must be refused")
	}
	if _, err := m.GetPack(ctx, "r1", "p-no-nodes"); !errors.Is(err, ErrPackNotFound) {
		t.Fatalf("a refused pack must not be recorded: %v", err)
	}
	loc, err := m.LocateObjects(ctx, "r1", []model.OID{"a2", "missing"})
	if err != nil {
		t.Fatalf("locate: %v", err)
	}
	if len(loc) != 1 || loc["a2"].PackOID != "p1" || loc["a2"].NodeID != "n1" {
		t.Fatalf("locate result = %+v", loc)
	}
	pi, err := m.GetPack(ctx, "r1", "p1")
	if err != nil || len(pi.Nodes) != 2 || pi.Nodes[0] != "n1" {
		t.Fatalf("getpack = %+v, %v", pi, err)
	}
	if _, err := m.GetPack(ctx, "r1", "pX"); !errors.Is(err, ErrPackNotFound) {
		t.Fatalf("missing pack error = %v, want ErrPackNotFound", err)
	}
	if err := m.PutPack(ctx, "r1", "p0", []model.OID{"a0"}, []string{"n1"}); err != nil {
		t.Fatalf("putpack p0: %v", err)
	}
	packs, err := m.ListPacks(ctx, "r1")
	if err != nil || len(packs) != 2 {
		t.Fatalf("listpacks = %v, %v", packs, err)
	}

	// --- block groups (docs/storage/distribution.md §4.2) ---
	// A pack names the larger pack it was cut from, its place in it and
	// what it copied in, on both reads; a pack that is not the repository's
	// has no row to carry it.
	copies := []byte{3, 0, 42, 7}
	if err := m.SetPackGroup(ctx, "r1", "p0", "g1", 0, copies); err != nil {
		t.Fatalf("set pack group: %v", err)
	}
	if err := m.SetPackGroup(ctx, "r1", "pX", "g1", 0, nil); !errors.Is(err, ErrPackNotFound) {
		t.Fatalf("pack group on a missing pack = %v, want ErrPackNotFound", err)
	}
	if pi, err = m.GetPack(ctx, "r1", "p0"); err != nil || pi.GroupOID != "g1" || pi.GroupSeq != 0 {
		t.Fatalf("getpack group = %+v, %v", pi, err)
	}
	if pi, err = m.GetPack(ctx, "r1", "p1"); err != nil || pi.GroupOID != "" || pi.GroupSeq != 0 {
		t.Fatalf("a pack stored whole has a group: %+v, %v", pi, err)
	}
	if packs, err = m.ListPacks(ctx, "r1"); err != nil {
		t.Fatalf("listpacks: %v", err)
	}
	for _, p := range packs {
		want := ""
		if p.PackOID == "p0" {
			want = "g1"
		}
		if p.GroupOID != model.OID(want) || p.GroupSeq != 0 {
			t.Fatalf("pack %s in group %q/%d, want %q/0", p.PackOID, p.GroupOID, p.GroupSeq, want)
		}
	}
	// PackGroup answers one group in order, each chunk with its holders and
	// its copy record; a group the repository does not know is empty.
	chunks, gerr := m.PackGroup(ctx, "r1", "g1")
	if gerr != nil || len(chunks) != 1 || chunks[0].PackOID != "p0" || chunks[0].Seq != 0 ||
		len(chunks[0].Nodes) != 1 || !bytes.Equal(chunks[0].Copies, copies) {
		t.Fatalf("pack group = %+v, %v", chunks, gerr)
	}
	if chunks, gerr = m.PackGroup(ctx, "r1", "nope"); gerr != nil || len(chunks) != 0 {
		t.Fatalf("an unknown group = %+v, %v", chunks, gerr)
	}

	// --- repack support: PackObjects / DropPack ---
	objs1, err := m.PackObjects(ctx, "r1", "p1")
	if err != nil || len(objs1) != 3 {
		t.Fatalf("packobjects = %v, %v", objs1, err)
	}
	if _, err := m.PackObjects(ctx, "r1", "pX"); !errors.Is(err, ErrPackNotFound) {
		t.Fatalf("packobjects missing = %v, want ErrPackNotFound", err)
	}
	if err := m.DropPack(ctx, "r1", "p0"); err != nil {
		t.Fatalf("droppack: %v", err)
	}
	if err := m.DropPack(ctx, "r1", "p0"); !errors.Is(err, ErrPackNotFound) {
		t.Fatalf("droppack twice = %v, want ErrPackNotFound", err)
	}
	if packs, _ := m.ListPacks(ctx, "r1"); len(packs) != 1 || packs[0].PackOID != "p1" {
		t.Fatalf("post-drop packs = %v", packs)
	}
	if loc, _ := m.LocateObjects(ctx, "r1", []model.OID{"a0"}); len(loc) != 0 {
		t.Fatalf("dropped objects still located: %v", loc)
	}
	if loc, _ := m.LocateObjects(ctx, "r1", []model.OID{"a2"}); len(loc) != 1 {
		t.Fatalf("surviving objects lost: %v", loc)
	}
	// The group left with the dropped pack: registered again, the same
	// pack is a pack of its own.
	if err := m.PutPack(ctx, "r1", "p0", []model.OID{"a0"}, []string{"n1"}); err != nil {
		t.Fatalf("putpack p0 again: %v", err)
	}
	if pi, err = m.GetPack(ctx, "r1", "p0"); err != nil || pi.GroupOID != "" {
		t.Fatalf("a re-registered pack kept its group: %+v, %v", pi, err)
	}
	if err := m.DropPack(ctx, "r1", "p0"); err != nil {
		t.Fatalf("droppack p0 again: %v", err)
	}

	// --- branch ref-map (timelines) ---
	root := model.Timeline{Repo: "r1", Anchor: model.RootAnchor, Name: "main"}
	if _, err := m.Timeline(ctx, root); !errors.Is(err, ErrTimelineUnknown) {
		t.Fatalf("unknown timeline = %v, want ErrTimelineUnknown", err)
	}
	if err := m.EnsureTimeline(ctx, root, "h1", ""); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	// Idempotent: second ensure must not overwrite the head.
	if err := m.EnsureTimeline(ctx, root, "hX", ""); err != nil {
		t.Fatalf("ensure again: %v", err)
	}
	if st, err := m.Timeline(ctx, root); err != nil || st.Head != "h1" {
		t.Fatalf("after re-ensure state = %+v, %v", st, err)
	}
	if err := m.CASHead(ctx, root, "stale", "h2"); !errors.Is(err, ErrNonFastForward) {
		t.Fatalf("cas stale = %v, want ErrNonFastForward", err)
	}
	if err := m.CASHead(ctx, root, "h1", "h2"); err != nil {
		t.Fatalf("cas: %v", err)
	}
	sub := model.Timeline{Repo: "r1", Anchor: "/lib", Name: "main"}
	if err := m.EnsureTimeline(ctx, sub, "s1", "h2"); err != nil {
		t.Fatalf("ensure subtree: %v", err)
	}
	roots, err := m.ListTimelines(ctx, "r1", model.RootAnchor)
	if err != nil || len(roots) != 1 || roots[0].Name != "main" {
		t.Fatalf("list root timelines = %+v, %v", roots, err)
	}
	subs, err := m.ListTimelines(ctx, "r1", "/lib")
	if err != nil || len(subs) != 1 || subs[0].Anchor != "/lib" {
		t.Fatalf("list subtree timelines = %+v, %v", subs, err)
	}
	// The tips listing is both listings with the states attached.
	tips, err := m.ListTimelineTips(ctx, "r1")
	if err != nil || len(tips) != 2 {
		t.Fatalf("list timeline tips = %+v, %v", tips, err)
	}
	for _, want := range []model.TimelineTip{
		{Timeline: root, Head: "h2"},
		{Timeline: sub, Head: "s1", Base: "h2"},
	} {
		found := false
		for _, got := range tips {
			found = found || got == want
		}
		if !found {
			t.Fatalf("timeline tips %+v: missing %+v", tips, want)
		}
	}
	if none, err := m.ListTimelineTips(ctx, "no-such-repo"); err != nil || len(none) != 0 {
		t.Fatalf("tips of an unknown repo = %+v, %v; want none", none, err)
	}
	// Deletion via zero next.
	if err := m.CASHead(ctx, sub, "s1", ""); err != nil {
		t.Fatalf("delete timeline: %v", err)
	}
	if _, err := m.Timeline(ctx, sub); !errors.Is(err, ErrTimelineUnknown) {
		t.Fatalf("deleted timeline = %v, want ErrTimelineUnknown", err)
	}
	// Delete of a missing timeline is a no-op (create with expected zero).
	if err := m.CASHead(ctx, sub, "", "s2"); err != nil {
		t.Fatalf("create via zero expected: %v", err)
	}
	// Fork-point advance (SetTimelineBase, docs/design/data-model.md §12 explicit rebase): the
	// base moves while the head stays, a later CAS preserves the new base,
	// and unknown timelines reject.
	if err := m.SetTimelineBase(ctx, sub, "h9"); err != nil {
		t.Fatalf("set base: %v", err)
	}
	if st, err := m.Timeline(ctx, sub); err != nil || st.Head != "s2" || st.Base != "h9" {
		t.Fatalf("after set base = %+v, %v", st, err)
	}
	if err := m.CASHead(ctx, sub, "s2", "s3"); err != nil {
		t.Fatalf("cas after set base: %v", err)
	}
	if st, err := m.Timeline(ctx, sub); err != nil || st.Head != "s3" || st.Base != "h9" {
		t.Fatalf("cas dropped base = %+v, %v", st, err)
	}
	if err := m.SetTimelineBase(ctx, model.Timeline{Repo: "r1", Anchor: "/lib", Name: "ghost"}, "h"); !errors.Is(err, ErrTimelineUnknown) {
		t.Fatalf("set base unknown = %v, want ErrTimelineUnknown", err)
	}

	// --- CAS race: N concurrent writers, exactly one wins ---
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			next := model.OID(fmt.Sprintf("%040d", i))
			if err := m.CASHead(ctx, root, "h2", next); err == nil {
				wins.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("concurrent CAS winners = %d, want 1", wins.Load())
	}

	// --- repo blobs round-trip and ride rename/delete ---
	if err := m.SetRepoBlob(ctx, "r1", "custom-hooks.tar", []byte("tarball")); err != nil {
		t.Fatalf("set blob: %v", err)
	}
	if err := m.SetRepoBlob(ctx, "r1", "custom-hooks.tar", []byte("tarball-v2")); err != nil {
		t.Fatalf("upsert blob: %v", err)
	}
	if b, ok, err := m.GetRepoBlob(ctx, "r1", "custom-hooks.tar"); err != nil || !ok || string(b) != "tarball-v2" {
		t.Fatalf("blob = %q %v %v, want tarball-v2 true", b, ok, err)
	}
	// A missing key is an answer, not a failure: the caller treats the
	// pair (false, nil) as "this repo has none" and reads on.
	if _, ok, err := m.GetRepoBlob(ctx, "r1", "missing"); ok || err != nil {
		t.Fatalf("missing blob = found %v, err %v; want false, nil", ok, err)
	}

	// --- pool registry: link, upsert, list, unlink, delete-repo side effects ---
	if err := m.LinkPool(ctx, "r1", "@pools/1/pool", true); err != nil {
		t.Fatalf("link pool: %v", err)
	}
	if err := m.LinkPool(ctx, "r-fork", "@pools/1/pool", false); err != nil {
		t.Fatalf("link fork: %v", err)
	}
	if err := m.LinkPool(ctx, "r1", "@pools/2/pool", true); err != nil { // upsert moves member
		t.Fatalf("relink pool: %v", err)
	}
	if p, ok, err := m.PoolOf(ctx, "r1"); err != nil || !ok || p != "@pools/2/pool" {
		t.Fatalf("pool of r1 = %q %v %v, want @pools/2/pool", p, ok, err)
	}
	if _, ok, _ := m.PoolOf(ctx, "unlinked"); ok {
		t.Fatal("unlinked repo must answer no pool")
	}
	if err := m.UnlinkPool(ctx, "r-fork"); err != nil {
		t.Fatalf("unlink: %v", err)
	}
	if _, ok, _ := m.PoolOf(ctx, "r-fork"); ok {
		t.Fatal("unlinked repo must stay unlinked")
	}
	if err := m.LinkPool(ctx, "r-fork", "@pools/2/pool", false); err != nil {
		t.Fatalf("relink fork: %v", err)
	}
	if err := m.DeletePoolRecords(ctx, "@pools/2/pool"); err != nil {
		t.Fatalf("delete pool records: %v", err)
	}
	if _, ok, _ := m.PoolOf(ctx, "r-fork"); ok {
		t.Fatal("member of deleted pool must be unlinked")
	}

	// --- rename carries hooks; delete drops every repo-keyed row ---
	if err := m.SetHook(ctx, "r1", HookInfo{ID: "notify", Events: []string{"pre-receive"}, URL: "http://h"}); err != nil {
		t.Fatalf("set hook: %v", err)
	}
	if rs, ok := m.(SubtreeRuleStore); ok {
		if err := rs.SetSubtreeRule(ctx, "r1", SubtreeRule{Path: "/secret", Users: []string{"admin"}}); err != nil {
			t.Fatalf("set subtree rule: %v", err)
		}
	}
	if err := m.LinkPool(ctx, "r1", "@pools/carry/pool", false); err != nil {
		t.Fatalf("link before rename: %v", err)
	}
	// What the optional stores keep by repository name rides along too.
	if gs, ok := m.(GroupStore); ok {
		if err := gs.CreateGroup(ctx, GroupInfo{Name: "eng", CreatedBy: "alice", CreatedAt: 1}); err != nil && !errors.Is(err, ErrGroupExists) {
			t.Fatalf("create group: %v", err)
		}
	}
	seedRepoRows(t, m, "r1")
	if err := m.RenameRepo(ctx, "r1", "r2"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if p, ok, err := m.PoolOf(ctx, "r2"); err != nil || !ok || p != "@pools/carry/pool" {
		t.Fatalf("pool lost across rename: %q %v %v", p, ok, err)
	}
	if hs, err := m.ListHooks(ctx, "r2"); err != nil || len(hs) != 1 || hs[0].ID != "notify" {
		t.Fatalf("hooks lost across rename: %v, %v", hs, err)
	}
	if rs, ok := m.(SubtreeRuleStore); ok {
		if rules, err := rs.SubtreeRules(ctx, "r2"); err != nil || len(rules) != 1 || rules[0].Path != "/secret" {
			t.Fatalf("subtree rules lost across rename: %v, %v", rules, err)
		}
	}
	checkRepoRows(t, m, "r2", true)
	checkRepoRows(t, m, "r1", false)
	// The owner rides along: it belongs to the repository, not its name.
	if info, err := m.GetRepo(ctx, "r2"); err != nil || info.Owner != "alice" {
		t.Fatalf("owner lost across rename: %q, err = %v", info.Owner, err)
	}
	// The ID counters moved with the rows: the next ones take the numbers
	// the old name left off at.
	if mr, ok := m.(MergeRequestStore); ok {
		next, err := mr.CreateMergeRequest(ctx, MergeRequestInfo{Repo: "r2", Title: "two", Source: "feat2", Target: "main",
			State: MergeRequestStateOpen, Author: "bob", SourceHead: "b1", CreatedAt: 2, UpdatedAt: 2})
		if err != nil || next.IID != 2 {
			t.Fatalf("merge request after the rename: iid=%d err=%v, want iid 2", next.IID, err)
		}
	}
	if cs, ok := m.(MergeRequestCommentStore); ok {
		next, err := cs.CreateMergeRequestComment(ctx, MergeRequestComment{Repo: "r2", IID: 1, Author: "bob", Kind: CommentKindComment, Body: "second", CreatedAt: 2})
		if err != nil || next.ID != 2 {
			t.Fatalf("comment after the rename: id=%d err=%v, want id 2", next.ID, err)
		}
	}
	if err := m.DeleteRepo(ctx, "r2"); err != nil {
		t.Fatalf("delete repo: %v", err)
	}
	if _, err := m.GetRepo(ctx, "r2"); !errors.Is(err, ErrRepoNotFound) {
		t.Fatalf("deleted repo get = %v, want ErrRepoNotFound", err)
	}
	if _, err := m.GetPack(ctx, "r2", "p1"); err == nil {
		t.Fatal("pack must be gone after repo deletion")
	}
	if tls, err := m.ListAllTimelines(ctx, "r2"); err != nil || len(tls) != 0 {
		t.Fatalf("deleted timelines = %v, %v", tls, err)
	}
	if hs, err := m.ListHooks(ctx, "r2"); err != nil || len(hs) != 0 {
		t.Fatalf("deleted hooks = %v, %v", hs, err)
	}
	if rs, ok := m.(SubtreeRuleStore); ok {
		if rules, err := rs.SubtreeRules(ctx, "r2"); err != nil || len(rules) != 0 {
			t.Fatalf("deleted subtree rules = %v, %v", rules, err)
		}
	}
	checkRepoRows(t, m, "r2", false)
	// A repository created under the recycled name inherits nothing: no
	// rows, and the ID counters start over.
	if err := m.CreateRepo(ctx, "r2", model.SHA1); err != nil {
		t.Fatalf("re-create under a deleted name: %v", err)
	}
	checkRepoRows(t, m, "r2", false)
	if info, err := m.GetRepo(ctx, "r2"); err != nil || info.Owner != "" {
		t.Fatalf("a recycled name inherits owner %q", info.Owner)
	}
	if mr, ok := m.(MergeRequestStore); ok {
		first, err := mr.CreateMergeRequest(ctx, MergeRequestInfo{Repo: "r2", Title: "fresh", Source: "feat", Target: "main",
			State: MergeRequestStateOpen, Author: "alice", SourceHead: "a1", CreatedAt: 1, UpdatedAt: 1})
		if err != nil || first.IID != 1 {
			t.Fatalf("merge request under a recycled name: iid=%d err=%v, want iid 1", first.IID, err)
		}
		if err := m.DeleteRepo(ctx, "r2"); err != nil {
			t.Fatalf("delete the re-created repo: %v", err)
		}
	}
	// Deletion is idempotent.
	if err := m.DeleteRepo(ctx, "r2"); err != nil {
		t.Fatalf("delete again: %v", err)
	}

}

// runTokenRegistry is the token battery (docs/gateway/authorization.md §6)
// over a store that owns its metadata. RemoteMeta is not one: tokens never
// cross the wire, so this battery stays with the backend matrix.
func runTokenRegistry(t *testing.T, tr TokenRegistry) {
	t.Helper()
	ctx := context.Background()
	plain, err := NewTokenPlaintext()
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if len(plain) <= len("banyan_") || plain[:7] != "banyan_" {
		t.Fatalf("plaintext shape = %q", plain)
	}
	tok := TokenInfo{Hash: tokenid.Hash(plain), User: "alice", Name: "ci", Scope: ScopeWrite, Created: 12345}
	if err := tr.PutToken(ctx, tok); err != nil {
		t.Fatalf("put token: %v", err)
	}
	if err := tr.PutToken(ctx, tok); err == nil {
		t.Fatal("duplicate token hash must fail")
	}
	bad := tok
	bad.Scope = "root"
	if tr.PutToken(ctx, bad) == nil {
		t.Fatal("invalid scope must fail")
	}
	got, err := tr.TokenByHash(ctx, tokenid.Hash(plain))
	if err != nil || got.User != "alice" || got.Scope != ScopeWrite || got.Revoked {
		t.Fatalf("by-hash = %+v, %v", got, err)
	}
	if _, err := tr.TokenByHash(ctx, tokenid.Hash("banyan_nope")); !errors.Is(err, ErrTokenUnknown) {
		t.Fatalf("unknown token error = %v, want ErrTokenUnknown", err)
	}
	if err := tr.PutToken(ctx, TokenInfo{Hash: tokenid.Hash("banyan_second"), User: "bob", Scope: ScopeRead, Created: 12346}); err != nil {
		t.Fatalf("put second: %v", err)
	}
	all, err := tr.ListTokens(ctx, "")
	if err != nil || len(all) != 2 {
		t.Fatalf("list all = %v, %v", all, err)
	}
	mine, err := tr.ListTokens(ctx, "alice")
	if err != nil || len(mine) != 1 || mine[0].User != "alice" {
		t.Fatalf("list alice = %v, %v", mine, err)
	}
	if err := tr.RevokeToken(ctx, tokenid.Hash(plain)); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if err := tr.RevokeToken(ctx, tokenid.Hash(plain)); err != nil {
		t.Fatalf("revoke idempotent: %v", err)
	}
	if got, _ := tr.TokenByHash(ctx, tokenid.Hash(plain)); !got.Revoked {
		t.Fatal("revoked flag must persist")
	}

	// Expired rows sweep away; permanent (Expires=0) and still-live rows stay.
	if err := tr.PutToken(ctx, TokenInfo{Hash: tokenid.Hash("banyan_dead"), User: "alice", Scope: ScopeRead, Expires: 100, Created: 1}); err != nil {
		t.Fatalf("put expired: %v", err)
	}
	n, err := tr.DeleteExpiredTokens(ctx, 200)
	if err != nil || n != 1 {
		t.Fatalf("sweep = %d, %v (want 1)", n, err)
	}
	if _, err := tr.TokenByHash(ctx, tokenid.Hash("banyan_dead")); !errors.Is(err, ErrTokenUnknown) {
		t.Fatalf("expired token must be gone, got %v", err)
	}
	if n, err = tr.DeleteExpiredTokens(ctx, 200); err != nil || n != 0 {
		t.Fatalf("re-sweep = %d, %v (want 0)", n, err)
	}
	if got, _ := tr.TokenByHash(ctx, tokenid.Hash("banyan_second")); got.User != "bob" {
		t.Fatal("the still-live token must survive the sweep")
	}

}

// runSubtreeRules is the subtree-rule battery (docs/gateway/authorization.md
// §8) over a store that owns its metadata; like the tokens, the rules stay
// off the wire.
func runSubtreeRules(t *testing.T, m MetaStore) {
	t.Helper()
	ctx := context.Background()
	rs, ok := m.(SubtreeRuleStore)
	if !ok {
		t.Fatal("metadata-owning store must implement SubtreeRuleStore")
	}
	if err := m.CreateRepo(ctx, "r3", model.SHA1); err != nil {
		t.Fatalf("create r3: %v", err)
	}
	if err := rs.SetSubtreeRule(ctx, "nope", SubtreeRule{Path: "/a", Users: []string{"u"}}); !errors.Is(err, ErrRepoNotFound) {
		t.Fatalf("rule on unknown repo = %v, want ErrRepoNotFound", err)
	}
	if err := rs.SetSubtreeRule(ctx, "r3", SubtreeRule{Path: "a", Users: []string{"u"}}); err == nil {
		t.Fatal("relative path must fail")
	}
	if err := rs.SetSubtreeRule(ctx, "r3", SubtreeRule{Path: "/a/", Users: []string{"u"}}); err == nil {
		t.Fatal("trailing slash must fail")
	}
	if err := rs.SetSubtreeRule(ctx, "r3", SubtreeRule{Path: "/a/..", Users: []string{"u"}}); err == nil {
		t.Fatal("dot-dot segment must fail")
	}
	if err := rs.SetSubtreeRule(ctx, "r3", SubtreeRule{Path: "/a", Users: nil}); err == nil {
		t.Fatal("empty allowlist must fail")
	}
	if err := rs.SetSubtreeRule(ctx, "r3", SubtreeRule{Path: "/lib/deep", Users: []string{"bob", "alice"}}); err != nil {
		t.Fatalf("set rule: %v", err)
	}
	if err := rs.SetSubtreeRule(ctx, "r3", SubtreeRule{Path: "/lib", Users: []string{"alice"}}); err != nil {
		t.Fatalf("set rule 2: %v", err)
	}
	rules, err := rs.SubtreeRules(ctx, "r3")
	if err != nil || len(rules) != 2 {
		t.Fatalf("rules = %v, %v", rules, err)
	}
	if rules[0].Path != "/lib" || rules[1].Path != "/lib/deep" {
		t.Fatalf("rules must be path-sorted: %+v", rules)
	}
	// Users are stored sorted (stable answers across backends).
	if got := rules[1].Users; len(got) != 2 || got[0] != "alice" || got[1] != "bob" {
		t.Fatalf("users must round-trip sorted: %v", got)
	}
	// Upsert replaces one path without touching others.
	if err := rs.SetSubtreeRule(ctx, "r3", SubtreeRule{Path: "/lib", Users: []string{"carol"}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if rules, _ = rs.SubtreeRules(ctx, "r3"); len(rules) != 2 {
		t.Fatalf("upsert must not duplicate: %+v", rules)
	} else if rules[0].Users[0] != "carol" || rules[1].Users[0] != "alice" {
		t.Fatalf("upsert result = %+v", rules)
	}
	// Delete is idempotent; the sibling rule survives.
	if err := rs.DeleteSubtreeRule(ctx, "r3", "/lib"); err != nil {
		t.Fatalf("delete rule: %v", err)
	}
	if err := rs.DeleteSubtreeRule(ctx, "r3", "/lib"); err != nil {
		t.Fatalf("delete idempotent: %v", err)
	}
	if rules, _ = rs.SubtreeRules(ctx, "r3"); len(rules) != 1 || rules[0].Path != "/lib/deep" {
		t.Fatalf("post-delete rules = %+v", rules)
	}
}

// TestSQLiteBackupRestore pins the online backup contract: VACUUM INTO
// while the store keeps working, then reopen the snapshot and every piece
// of state survives (the ops path for single-binary deployments, docs/storage/ha.md).
func TestSQLiteBackupRestore(t *testing.T) {
	dir := t.TempDir()
	s, err := NewSQLiteMetaStore(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	ctx := t.Context()
	root := model.Timeline{Repo: "bk", Anchor: "/", Name: "main"}
	if err := s.CreateRepo(ctx, "bk", model.SHA1); err != nil {
		t.Fatal(err)
	}
	if err := s.PutPack(ctx, "bk", model.OID(strings.Repeat("a", 40)), []model.OID{model.OID(strings.Repeat("b", 40))}, []string{"n1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CASHead(ctx, root, "", model.OID(strings.Repeat("c", 40))); err != nil {
		t.Fatal(err)
	}

	bakPath := filepath.Join(dir, "backup.db")
	if err := s.Backup(bakPath); err != nil {
		t.Fatalf("backup: %v", err)
	}
	if err := s.Backup(bakPath); err == nil {
		t.Fatal("backup onto an existing file must refuse")
	}

	r, err := NewSQLiteMetaStore(bakPath)
	if err != nil {
		t.Fatalf("reopen backup: %v", err)
	}
	defer r.Close()
	if _, err := r.GetRepo(ctx, "bk"); err != nil {
		t.Fatalf("repo lost: %v", err)
	}
	if _, err := r.GetPack(ctx, "bk", model.OID(strings.Repeat("a", 40))); err != nil {
		t.Fatalf("pack lost: %v", err)
	}
	st, err := r.Timeline(ctx, root)
	if err != nil || st.Head != model.OID(strings.Repeat("c", 40)) {
		t.Fatalf("timeline lost: %v %+v", err, st)
	}
	// The source keeps serving after the snapshot.
	if err := s.CASHead(ctx, root, model.OID(strings.Repeat("c", 40)), model.OID(strings.Repeat("d", 40))); err != nil {
		t.Fatal(err)
	}
}

// TestRepoHierarchyConformance: the project-hierarchy link (docs/design/data-model.md §14)
// across every backend — the validation matrix (missing repo, missing
// parent, self, cycle, depth ceiling), the link riding on List/Get, and the
// two structural invariants: a rename retargets children, a delete re-homes
// orphans one level up.
func TestRepoHierarchyConformance(t *testing.T) {
	for name, o := range metaOpeners() {
		t.Run(name, func(t *testing.T) {
			m, done := o(t)
			defer done()
			runRepoHierarchy(t, m)
		})
	}
}

// runRepoHierarchy is TestRepoHierarchyConformance's battery over any
// MetaStore — the backend matrix, and the refs RPC through RemoteMeta
// (wire_conformance_test.go).
func runRepoHierarchy(t *testing.T, m MetaStore) {
	t.Helper()
	ctx := context.Background()

	// A three-level chain plus a detachable sibling.
	for _, r := range []string{"root", "mid", "leaf", "solo"} {
		if err := m.CreateRepo(ctx, r, model.SHA1); err != nil {
			t.Fatalf("create %s: %v", r, err)
		}
	}
	mustLink := func(repo, parent string) {
		t.Helper()
		if err := m.SetRepoParent(ctx, repo, parent); err != nil {
			t.Fatalf("link %s under %s: %v", repo, parent, err)
		}
	}
	mustLink("mid", "root")
	mustLink("leaf", "mid")
	if info, err := m.GetRepo(ctx, "leaf"); err != nil || info.Parent != "mid" {
		t.Fatalf("get leaf = %+v, %v", info, err)
	}

	// Validation: the four refused links and a legal detach.
	if err := m.SetRepoParent(ctx, "nope", "root"); !errors.Is(err, ErrRepoNotFound) {
		t.Fatalf("missing repo = %v, want ErrRepoNotFound", err)
	}
	if err := m.SetRepoParent(ctx, "solo", "nope"); !errors.Is(err, ErrRepoNotFound) {
		t.Fatalf("missing parent = %v, want ErrRepoNotFound", err)
	}
	err := m.SetRepoParent(ctx, "solo", "solo")
	if !errors.Is(err, ErrRepoCycle) {
		t.Fatalf("self link = %v, want ErrRepoCycle", err)
	}
	if err := m.SetRepoParent(ctx, "root", "leaf"); !errors.Is(err, ErrRepoCycle) {
		t.Fatalf("ancestor under descendant = %v, want ErrRepoCycle", err)
	}
	mustLink("solo", "root") // a legal second child
	mustLink("solo", "")     // detach back to a root

	// Listing carries the link for every backend.
	repos, err := m.ListRepos(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	parents := map[string]string{}
	for _, r := range repos {
		parents[r.ID] = r.Parent
	}
	if parents["root"] != "" || parents["mid"] != "root" || parents["leaf"] != "mid" || parents["solo"] != "" {
		t.Fatalf("listed parents = %v", parents)
	}

	// Depth ceiling: a chain of MaxRepoDepth repos stacks; one more
	// is refused (d00 is the root, d%02d under d%02d…).
	for i := 0; i <= MaxRepoDepth; i++ {
		name := fmt.Sprintf("d%02d", i)
		if err := m.CreateRepo(ctx, name, model.SHA1); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if i == 0 {
			continue
		}
		err := m.SetRepoParent(ctx, name, fmt.Sprintf("d%02d", i-1))
		if i == MaxRepoDepth && !errors.Is(err, ErrRepoDepth) {
			t.Fatalf("chain of %d must be refused, got %v", MaxRepoDepth+1, err)
		} else if i < MaxRepoDepth && err != nil {
			t.Fatalf("link d%02d: %v", i, err)
		}
	}

	// Rename retargets children (the link is name-keyed).
	if err := m.RenameRepo(ctx, "mid", "middle"); err != nil {
		t.Fatalf("rename mid: %v", err)
	}
	if info, err := m.GetRepo(ctx, "leaf"); err != nil || info.Parent != "middle" {
		t.Fatalf("child after rename = %+v, %v", info, err)
	}

	// Delete re-homes orphans one level up.
	if err := m.DeleteRepo(ctx, "middle"); err != nil {
		t.Fatalf("delete middle: %v", err)
	}
	if info, err := m.GetRepo(ctx, "leaf"); err != nil || info.Parent != "root" {
		t.Fatalf("orphan after delete = %+v, %v", info, err)
	}
}

// TestBackupRefusals: Backup's two refusals are the sentinel errors the
// gateway translates to 409 — ErrBackupUnsupported on a backend other than
// SQLite (mysql and postgres join when their DSN is given), ErrBackupExists
// on a path that is there already.
func TestBackupRefusals(t *testing.T) {
	for name, open := range metaOpeners() {
		t.Run(name, func(t *testing.T) {
			m, done := open(t)
			defer done()
			sql, ok := m.(*SQLMetaStore)
			if !ok {
				t.Skip("not a SQL store")
			}
			path := filepath.Join(t.TempDir(), "snap.db")
			err := sql.Backup(path)
			if name != "sqlite" {
				if !errors.Is(err, ErrBackupUnsupported) {
					t.Fatalf("%s: want ErrBackupUnsupported, got %v", name, err)
				}
				if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
					t.Fatalf("%s: a refused backup left a file", name)
				}
				return
			}
			if err != nil {
				t.Fatalf("first backup: %v", err)
			}
			if err := sql.Backup(path); !errors.Is(err, ErrBackupExists) {
				t.Fatalf("second backup: want ErrBackupExists, got %v", err)
			}
		})
	}
}
