package model

import (
	"strings"
	"testing"
	"time"
)

func ident(name string) Identity {
	return Identity{Name: name, Email: name + "@banyan.dev", When: time.Unix(1760000000, 0).UTC()}
}

func mkTree(t *testing.T, lookup *MemoryLookup, entries ...TreeEntry) OID {
	t.Helper()
	return lookup.PutTree(&Tree{Entries: entries})
}

func file(t *testing.T, lookup *MemoryLookup, name, content string) TreeEntry {
	t.Helper()
	return TreeEntry{Name: name, Mode: "100644", Target: lookup.PutBlob([]byte(content))}
}

func TestRootAnchorCommitIsByteIdenticalToGit(t *testing.T) {
	// A commit with anchor="/" must carry no banyan headers — the foundation of zero-translation git compatibility.
	c := &AnchoredCommit{
		Anchor:    RootAnchor,
		TreeOID:   "0123456789012345678901234567890123456789",
		Parents:   []OID{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		Author:    ident("han"),
		Committer: ident("han"),
		Message:   "initial\n",
	}
	raw := string(c.Encode())
	if strings.Contains(raw, "banyan-") {
		t.Fatalf("root-anchor commit leaked banyan headers:\n%s", raw)
	}
	for _, want := range []string{"tree 012345", "parent aaaaaaaa", "author han <han@banyan.dev>"} {
		if !strings.Contains(raw, want) {
			t.Fatalf("missing %q in:\n%s", want, raw)
		}
	}
}

func TestAnchoredCommitRoundTrip(t *testing.T) {
	c := &AnchoredCommit{
		Anchor:        "/src/lib",
		TreeOID:       "0123456789012345678901234567890123456789",
		Parents:       []OID{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		Author:        ident("han"),
		Committer:     ident("han"),
		Message:       "subdir commit\n",
		ProjectedFrom: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		WovenFrom:     "cccccccccccccccccccccccccccccccccccccccc",
		Synthetic:     true,
	}
	got, err := DecodeCommit(c.Encode())
	if err != nil {
		t.Fatal(err)
	}
	if got.Anchor != c.Anchor || got.TreeOID != c.TreeOID || got.Synthetic != true ||
		got.ProjectedFrom != c.ProjectedFrom || got.WovenFrom != c.WovenFrom ||
		len(got.Parents) != 1 || got.Parents[0] != c.Parents[0] {
		t.Fatalf("round-trip mismatch: %+v", got)
	}
	raw := string(c.Encode())
	if !strings.Contains(raw, "banyan-woven-from cccccccc") {
		t.Fatalf("missing woven-from header:\n%s", raw)
	}
	// Zero provenance must not leak a header — client commits stay byte-identical to git.
	plain := &AnchoredCommit{Anchor: RootAnchor, TreeOID: c.TreeOID, Author: ident("han"), Committer: ident("han"), Message: "m\n"}
	if strings.Contains(string(plain.Encode()), "banyan-") {
		t.Fatalf("plain commit leaked banyan headers:\n%s", plain.Encode())
	}
}

func TestAnchorPath(t *testing.T) {
	if _, err := ParseAnchorPath("/a/b/"); err == nil {
		t.Fatal("trailing slash should fail")
	}
	if _, err := ParseAnchorPath("/a/../b"); err == nil {
		t.Fatal(".. should fail")
	}
	p, err := ParseAnchorPath("/src/lib")
	if err != nil {
		t.Fatal(err)
	}
	if p.Parent() != AnchorPath("/src") || AnchorPath("/src").Parent() != RootAnchor {
		t.Fatalf("parent chain wrong: %s", p.Parent())
	}
}

func TestReplaceSubtreeAssemblesRoot(t *testing.T) {
	lookup := NewMemoryLookup(SHA1)
	// Root tree: old lib content + docs.
	oldLib := mkTree(t, lookup, file(t, lookup, "a.go", "old"))
	docs := mkTree(t, lookup, file(t, lookup, "readme.md", "hi"))
	root := mkTree(t, lookup,
		TreeEntry{Name: "lib", Mode: "40000", Target: oldLib, IsDir: true},
		TreeEntry{Name: "docs", Mode: "40000", Target: docs, IsDir: true},
	)
	// The subdirectory's new tree: one commit on the src/lib axis.
	newLib := mkTree(t, lookup, file(t, lookup, "a.go", "new"), file(t, lookup, "b.go", "added"))

	got, err := ReplaceSubtree(lookup, SHA1, root, "/lib", newLib)
	if err != nil {
		t.Fatal(err)
	}
	// docs must be preserved untouched.
	sub := SubtreeAt(lookup, got, "/docs")
	if err != nil || sub != docs {
		t.Fatalf("docs disturbed: %v %v", sub, err)
	}
	sub = SubtreeAt(lookup, got, "/lib")
	if err != nil || sub != newLib {
		t.Fatalf("lib not replaced: %v %v", sub, err)
	}
	// Idempotence: replacing the same subtree again leaves the root OID unchanged.
	again, err := ReplaceSubtree(lookup, SHA1, got, "/lib", newLib)
	if err != nil || again != got {
		t.Fatalf("not idempotent: %v vs %v (%v)", again, got, err)
	}
}

func TestSplitHistoryProjectsSubtree(t *testing.T) {
	lookup := NewMemoryLookup(SHA1)
	v1 := mkTree(t, lookup, file(t, lookup, "a.go", "v1"))
	v2 := mkTree(t, lookup, file(t, lookup, "a.go", "v2"))
	v3 := mkTree(t, lookup, file(t, lookup, "a.go", "v3"))
	rootV1 := mkTree(t, lookup, TreeEntry{Name: "lib", Mode: "40000", Target: v1, IsDir: true})
	rootV2 := mkTree(t, lookup, TreeEntry{Name: "lib", Mode: "40000", Target: v2, IsDir: true})
	rootV3 := mkTree(t, lookup, TreeEntry{Name: "lib", Mode: "40000", Target: v3, IsDir: true})

	c1 := lookup.PutCommit(&AnchoredCommit{Anchor: RootAnchor, TreeOID: rootV1, Author: ident("a"), Committer: ident("a"), Message: "one\n"})
	c2 := lookup.PutCommit(&AnchoredCommit{Anchor: RootAnchor, TreeOID: rootV2, Parents: []OID{c1}, Author: ident("a"), Committer: ident("a"), Message: "two\n"})
	// A third commit also changes lib — only a length-3 chain locks down the
	// parent backfill order (ascending backfill once mutated a middle element's OID after it was referenced).
	c3 := lookup.PutCommit(&AnchoredCommit{Anchor: RootAnchor, TreeOID: rootV3, Parents: []OID{c2}, Author: ident("a"), Committer: ident("a"), Message: "three\n"})

	res, err := SplitHistory(lookup, SHA1, c3, "/lib")
	if err != nil {
		t.Fatal(err)
	}
	chain := res.Commits
	if len(chain) != 3 {
		t.Fatalf("want 3 projected commits, got %d", len(chain))
	}
	if chain[0].TreeOID != v3 || chain[1].TreeOID != v2 || chain[2].TreeOID != v1 {
		t.Fatalf("projection order wrong: %+v", chain)
	}
	if res.Head != chain[0].OID(SHA1) {
		t.Fatalf("head %s != newest %s", res.Head, chain[0].OID(SHA1))
	}
	// Purity: recomputation is byte-identical (stable SHA ⇒ clients can cache/negotiate).
	again, _ := SplitHistory(lookup, SHA1, c3, "/lib")
	if chain[0].OID(SHA1) != again.Commits[0].OID(SHA1) ||
		chain[1].OID(SHA1) != again.Commits[1].OID(SHA1) ||
		res.Head != again.Head {
		t.Fatal("split history not deterministic")
	}
	// Parent-link invariant: every parent must equal exactly some chain element's
	// final OID (regression guard: incremental building once produced stale-hash ghost pointers).
	oids := map[OID]bool{}
	for _, pc := range chain {
		oids[pc.OID(SHA1)] = true
	}
	for _, pc := range chain {
		for _, p := range pc.Parents {
			if !oids[p] {
				t.Fatalf("parent %s not materialized in chain", p)
			}
		}
	}
	if parents := chain[len(chain)-1].Parents; len(parents) != 0 {
		t.Fatalf("oldest projected commit must have no parents, got %v", parents)
	}
	// Projected commits carry a provenance trailer.
	if chain[2].ProjectedFrom != c1 {
		t.Fatalf("projected-from wrong: %v", chain[2].ProjectedFrom)
	}
}

func TestSplitHistoryPreservesMergeTopology(t *testing.T) {
	lookup := NewMemoryLookup(SHA1)
	libV1 := mkTree(t, lookup, file(t, lookup, "a.go", "v1"))
	libV2 := mkTree(t, lookup, file(t, lookup, "a.go", "v2"))

	rootV1 := mkTree(t, lookup, TreeEntry{Name: "lib", Mode: "40000", Target: libV1, IsDir: true})
	c1 := lookup.PutCommit(&AnchoredCommit{Anchor: RootAnchor, TreeOID: rootV1, Author: ident("a"), Committer: ident("a"), Message: "base\n"})

	// Branch: change lib.
	rootV2 := mkTree(t, lookup, TreeEntry{Name: "lib", Mode: "40000", Target: libV2, IsDir: true})
	cBranch := lookup.PutCommit(&AnchoredCommit{Anchor: RootAnchor, TreeOID: rootV2, Parents: []OID{c1}, Author: ident("b"), Committer: ident("b"), Message: "branch: lib v2\n"})

	// Main: lib untouched (README change).
	rootMain := mkTree(t, lookup,
		file(t, lookup, "README", "x"),
		TreeEntry{Name: "lib", Mode: "40000", Target: libV1, IsDir: true})
	cMain := lookup.PutCommit(&AnchoredCommit{Anchor: RootAnchor, TreeOID: rootMain, Parents: []OID{c1}, Author: ident("m"), Committer: ident("m"), Message: "main: readme\n"})

	// Merge: lib=v2 + README.
	mergedRoot := mkTree(t, lookup,
		file(t, lookup, "README", "x"),
		TreeEntry{Name: "lib", Mode: "40000", Target: libV2, IsDir: true})
	cMerge := lookup.PutCommit(&AnchoredCommit{Anchor: RootAnchor, TreeOID: mergedRoot, Parents: []OID{cMain, cBranch}, Author: ident("m"), Committer: ident("m"), Message: "merge branch\n"})

	res, err := SplitHistory(lookup, SHA1, cMerge, "/lib")
	if err != nil {
		t.Fatal(err)
	}
	// Change set: c1 (root), cBranch (lib v2), cMerge (changed vs cMain).
	// cMain is untouched (its lib equals its parent c1's).
	if len(res.Commits) != 3 {
		t.Fatalf("want 3 projected commits (base/branch/merge), got %d: %+v", len(res.Commits), res.Commits)
	}
	byFrom := map[OID]*AnchoredCommit{}
	for _, pc := range res.Commits {
		byFrom[pc.ProjectedFrom] = pc
	}
	pMerge, pBranch, pBase := byFrom[cMerge], byFrom[cBranch], byFrom[c1]
	if pMerge == nil || pBranch == nil || pBase == nil {
		t.Fatalf("missing projections: merge=%v branch=%v base=%v", pMerge != nil, pBranch != nil, pBase != nil)
	}
	// The merge point's two parent edges resolve to proj(base) (via cMain) and proj(branch).
	if len(pMerge.Parents) != 2 {
		t.Fatalf("merge projection must keep 2 parents, got %v", pMerge.Parents)
	}
	wantBase, wantBranch := pBase.OID(SHA1), pBranch.OID(SHA1)
	gotA, gotB := pMerge.Parents[0], pMerge.Parents[1]
	if (gotA != wantBase || gotB != wantBranch) && (gotA != wantBranch || gotB != wantBase) {
		t.Fatalf("merge parents = [%s %s], want [%s %s]", gotA, gotB, wantBase, wantBranch)
	}
	if res.Head != pMerge.OID(SHA1) {
		t.Fatalf("head = %s, want merge projection %s", res.Head, pMerge.OID(SHA1))
	}
}

func TestAssembleRootProducesSyntheticCommit(t *testing.T) {
	lookup := NewMemoryLookup(SHA1)
	libV1 := mkTree(t, lookup, file(t, lookup, "a.go", "v1"))
	rootV1 := mkTree(t, lookup, TreeEntry{Name: "lib", Mode: "40000", Target: libV1, IsDir: true})
	r1 := lookup.PutCommit(&AnchoredCommit{Anchor: RootAnchor, TreeOID: rootV1, Author: ident("a"), Committer: ident("a"), Message: "root\n"})

	heads := &stubHeads{r1}
	libV2 := mkTree(t, lookup, file(t, lookup, "a.go", "v2"))
	l2 := lookup.PutCommit(&AnchoredCommit{Anchor: "/lib", TreeOID: libV2, Author: ident("b"), Committer: ident("b"), Message: "subdir\n"})

	syn, err := AssembleRoot(lookup, heads, SHA1, "demo", "main", "/lib", l2, ident("banyan"))
	if err != nil {
		t.Fatal(err)
	}
	if !syn.Synthetic || syn.Parents[0] != r1 || syn.Anchor != RootAnchor {
		t.Fatalf("synthetic commit wrong: %+v", syn)
	}
	sub := SubtreeAt(lookup, syn.TreeOID, "/lib")
	if err != nil || sub != libV2 {
		t.Fatalf("assembled root missing new lib: %v %v", sub, err)
	}
}

type stubHeads struct{ head OID }

func (s *stubHeads) TimelineHead(_ Timeline) (TimelineState, error) {
	return TimelineState{Head: s.head}, nil
}

// ProjectionHeads (the advertisement's shared walk) must derive each
// top-level directory's head BYTE-IDENTICALLY to a per-directory
// SplitHistory — the /tree/<dir> face materializes on demand and the two
// derivations must never disagree (an advertised head is a ref).
func TestProjectionHeadsMatchesSplitHistory(t *testing.T) {
	lookup := NewMemoryLookup(SHA1)
	libV1 := mkTree(t, lookup, file(t, lookup, "a.go", "v1"))
	libV2 := mkTree(t, lookup, file(t, lookup, "a.go", "v2"))
	libV3 := mkTree(t, lookup, file(t, lookup, "a.go", "v3"))
	docsV1 := mkTree(t, lookup, file(t, lookup, "readme.md", "one"))
	docsV2 := mkTree(t, lookup, file(t, lookup, "readme.md", "two"))

	mkRoot := func(lib, docs OID) OID {
		entries := []TreeEntry{}
		if lib != "" {
			entries = append(entries, TreeEntry{Name: "lib", Mode: "40000", Target: lib, IsDir: true})
		}
		if docs != "" {
			entries = append(entries, TreeEntry{Name: "docs", Mode: "40000", Target: docs, IsDir: true})
		}
		return mkTree(t, lookup, entries...)
	}
	put := func(tree OID, parents ...OID) OID {
		return lookup.PutCommit(&AnchoredCommit{Anchor: RootAnchor, TreeOID: tree, Parents: parents, Author: ident("a"), Committer: ident("a"), Message: "m\n"})
	}

	// History: c1(lib v1) → c2(lib v2 + docs born) → merge of [c2, side(lib v1→v3)]
	// → c4(docs only) — plus an adoption merge adopting a lib-scoped commit.
	c1 := put(mkRoot(libV1, ""))
	c2 := put(mkRoot(libV2, docsV1))
	side := put(mkRoot(libV3, ""), c1)
	merge := put(mkRoot(libV2, docsV1), c2, side)
	// Adoption: a lib-scoped commit whose tree IS libV3, adopted by a merge
	// whose root carries libV3 at /lib.
	scoped := lookup.PutCommit(&AnchoredCommit{Anchor: RootAnchor, TreeOID: libV3, Author: ident("s"), Committer: ident("s"), Message: "scoped\n"})
	adopt := put(mkRoot(libV3, docsV2), merge, scoped)
	head := put(mkRoot(libV3, docsV2), adopt) // a plain commit on top

	heads, err := ProjectionHeads(lookup, SHA1, head)
	if err != nil {
		t.Fatal(err)
	}
	if len(heads) != 2 {
		t.Fatalf("want lib+docs results, got %v", heads)
	}
	for _, dir := range []string{"lib", "docs"} {
		res, serr := SplitHistory(lookup, SHA1, head, AnchorPath("/"+dir))
		if serr != nil {
			t.Fatalf("%s: %v", dir, serr)
		}
		shared := heads[dir]
		if res.Head != shared.Head {
			t.Fatalf("%s: shared %s ≠ per-dir %s", dir, shared.Head, res.Head)
		}
		if len(res.Commits) != len(shared.Commits) {
			t.Fatalf("%s: chain length %d ≠ %d", dir, len(shared.Commits), len(res.Commits))
		}
		for i := range res.Commits {
			if res.Commits[i].OID(SHA1) != shared.Commits[i].OID(SHA1) {
				t.Fatalf("%s: chain[%d] diverges", dir, i)
			}
		}
	}
}

// ProjectionHeadsMany is many heads in one walk: each head's answer is the
// one its own walk gives, directory for directory — and a directory the
// head's tip does not carry is answered too wherever its history had it.
// The chains are the union's: what the heads share is projected once.
func TestProjectionHeadsManyMatchesEachHead(t *testing.T) {
	lookup := NewMemoryLookup(SHA1)
	libV1 := mkTree(t, lookup, file(t, lookup, "a.go", "v1"))
	subV1 := mkTree(t, lookup, file(t, lookup, "s.go", "v1"))
	libV2 := mkTree(t, lookup, file(t, lookup, "a.go", "v2"), TreeEntry{Name: "sub", Mode: "40000", Target: subV1, IsDir: true})
	libV3 := mkTree(t, lookup, file(t, lookup, "a.go", "v3"))
	docsV1 := mkTree(t, lookup, file(t, lookup, "readme.md", "one"))
	docsV2 := mkTree(t, lookup, file(t, lookup, "readme.md", "two"))
	oldV1 := mkTree(t, lookup, file(t, lookup, "gone.txt", "once"))
	mkRoot := func(entries ...TreeEntry) OID {
		return mkTree(t, lookup, entries...)
	}
	dir := func(name string, target OID) TreeEntry {
		return TreeEntry{Name: name, Mode: "40000", Target: target, IsDir: true}
	}
	put := func(tree OID, parents ...OID) OID {
		return lookup.PutCommit(&AnchoredCommit{Anchor: RootAnchor, TreeOID: tree, Parents: parents, Author: ident("a"), Committer: ident("a"), Message: "m\n"})
	}
	//   c0 (lib v1, old) ── c1 (old removed) ── c2 (lib v2 + sub, docs born) ── a (docs v2)
	//                            └──────── b (lib v3, no sub; forked before docs) └── d (every directory removed)
	c0 := put(mkRoot(dir("lib", libV1), dir("old", oldV1)))
	c1 := put(mkRoot(dir("lib", libV1)), c0)
	c2 := put(mkRoot(dir("lib", libV2), dir("docs", docsV1)), c1)
	a := put(mkRoot(dir("lib", libV2), dir("docs", docsV2)), c2)
	b := put(mkRoot(dir("lib", libV3)), c1)
	d := put(mkRoot(), c2)
	heads := []OID{a, b, d}

	// No tip carries old/ any more, and lib/sub/ is below the top level;
	// the caller asks after both all the same.
	many, err := ProjectionHeadsMany(lookup, SHA1, heads, []string{"old", "lib/sub"})
	if err != nil {
		t.Fatal(err)
	}
	for _, head := range heads {
		single, err := ProjectionHeads(lookup, SHA1, head)
		if err != nil {
			t.Fatal(err)
		}
		for name, res := range single {
			if got := many.Heads[head][name]; got != res.Head {
				t.Fatalf("%s: many %s ≠ own walk %s", name, got, res.Head)
			}
		}
		for _, name := range []string{"lib", "docs", "old", "lib/sub"} {
			per, err := SplitHistory(lookup, SHA1, head, AnchorPath("/"+name))
			if err != nil {
				t.Fatal(err)
			}
			got, ok := many.Heads[head][name]
			if per.Head.IsZero() {
				if ok {
					t.Fatalf("%s: many answers %s where the history never had it", name, got)
				}
				continue
			}
			if !ok || got != per.Head {
				t.Fatalf("%s: many %v ≠ per-directory %s", name, got, per.Head)
			}
		}
		if got, ok := many.Heads[head]["app"]; ok {
			t.Fatalf("app: no history had it, many answers %s", got)
		}
	}

	same := func(a, b map[OID]bool) bool {
		if len(a) != len(b) {
			return false
		}
		for k := range a {
			if !b[k] {
				return false
			}
		}
		return true
	}
	projected := func(name string) map[OID]bool {
		out := map[OID]bool{}
		for _, pc := range many.Chains[name].Commits {
			out[pc.ProjectedFrom] = true
		}
		return out
	}
	// The chains are the union's: every head's change, projected once.
	for name, want := range map[string]map[OID]bool{
		"lib":     {c0: true, c2: true, b: true},
		"docs":    {c2: true, a: true},
		"old":     {c0: true},
		"lib/sub": {c2: true},
	} {
		if !same(projected(name), want) {
			t.Fatalf("%s: the union's chain, got %v", name, projected(name))
		}
	}
	if _, ok := many.Chains["app"]; ok {
		t.Fatal("app: no history had it, yet a chain was built")
	}
}
