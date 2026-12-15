package model

import (
	"errors"
	"testing"
)

func dir(name string, target OID) TreeEntry {
	return TreeEntry{Name: name, Mode: "40000", Target: target, IsDir: true}
}

// The empty tree is a content address no pack holds: a view built from
// nothing, and a directory whose parent is missing, both graft onto it.
func TestReplaceSubtreeOntoAnAbsentEmptyTree(t *testing.T) {
	lookup := NewMemoryLookup(SHA1)
	if _, err := lookup.Tree(EmptyTreeOID(SHA1)); !errors.Is(err, ErrObjectNotFound) {
		t.Fatal("the fixture should not hold the empty tree")
	}
	app := mkTree(t, lookup, file(t, lookup, "x.go", "package app\n"))

	got, err := ReplaceSubtree(lookup, SHA1, EmptyTreeOID(SHA1), "/app", app)
	if err != nil {
		t.Fatal(err)
	}
	if sub := SubtreeAt(lookup, got, "/app"); sub != app {
		t.Fatalf("app not grafted onto nothing: %s", sub)
	}

	root := mkTree(t, lookup, file(t, lookup, "README.md", "hi"))
	nested := mkTree(t, lookup, file(t, lookup, "SHARED.txt", "base\n"))
	got, err = ReplaceSubtree(lookup, SHA1, root, "/lib/nested", nested)
	if err != nil {
		t.Fatal(err)
	}
	if sub := SubtreeAt(lookup, got, "/lib/nested"); sub != nested {
		t.Fatalf("missing parents not built: %s", sub)
	}
	if b, err := lookup.Blob(mustEntry(t, lookup, got, "README.md").Target); err != nil || string(b) != "hi" {
		t.Fatalf("README disturbed: %q %v", b, err)
	}
}

func mustEntry(t *testing.T, lookup *MemoryLookup, tree OID, name string) TreeEntry {
	t.Helper()
	entries, err := lookup.Tree(tree)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries.Entries {
		if e.Name == name {
			return e
		}
	}
	t.Fatalf("%s has no entry %q", tree, name)
	return TreeEntry{}
}

// A root commit made beside a subtree commit lands as its own change: the
// two changed different paths, and the folded tree carries both.
func TestFoldChangeKeepsBothSides(t *testing.T) {
	lookup := NewMemoryLookup(SHA1)
	oldApp := mkTree(t, lookup, file(t, lookup, "x.go", "package app\n"))
	newApp := mkTree(t, lookup, file(t, lookup, "x.go", "package app\n// touch\n"))
	base := mkTree(t, lookup, file(t, lookup, "README.md", "v1"), dir("app", oldApp))
	ours := mkTree(t, lookup, file(t, lookup, "README.md", "v1"), dir("app", newApp))
	theirs := mkTree(t, lookup, file(t, lookup, "README.md", "v2"), dir("app", oldApp))

	got, err := FoldChange(lookup, SHA1, base, ours, theirs)
	if err != nil {
		t.Fatal(err)
	}
	want := mkTree(t, lookup, file(t, lookup, "README.md", "v2"), dir("app", newApp))
	if got != want {
		t.Fatalf("folded tree is not both changes:\n got %s\nwant %s", got, want)
	}
}

func TestFoldChangeOnOneDirectoryBothTouched(t *testing.T) {
	lookup := NewMemoryLookup(SHA1)
	f := func(s string) TreeEntry { return file(t, lookup, "f", s) }
	g := func(s string) TreeEntry { return file(t, lookup, "g", s) }
	base := mkTree(t, lookup, dir("d", mkTree(t, lookup, f("a"), g("1"))))
	ours := mkTree(t, lookup, dir("d", mkTree(t, lookup, f("b"), g("1"))))   // f changed here
	theirs := mkTree(t, lookup, dir("d", mkTree(t, lookup, f("a"), g("2")))) // g changed there

	got, err := FoldChange(lookup, SHA1, base, ours, theirs)
	if err != nil {
		t.Fatal(err)
	}
	want := mkTree(t, lookup, dir("d", mkTree(t, lookup, f("b"), g("2"))))
	if got != want {
		t.Fatalf("directory not merged inside:\n got %s\nwant %s", got, want)
	}
}

// Where both changed one entry differently, theirs stands — the caller
// folds in order, and theirs is the later commit. A deletion is a change.
func TestFoldChangeLetsTheLaterCommitStand(t *testing.T) {
	lookup := NewMemoryLookup(SHA1)
	base := mkTree(t, lookup, file(t, lookup, "f", "a"), file(t, lookup, "keep", "k"))
	ours := mkTree(t, lookup, file(t, lookup, "f", "b"), file(t, lookup, "keep", "k"))
	theirs := mkTree(t, lookup, file(t, lookup, "f", "c"))

	got, err := FoldChange(lookup, SHA1, base, ours, theirs)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := lookup.Tree(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(tree.Entries) != 1 || tree.Entries[0].Name != "f" {
		t.Fatalf("the deletion and the conflict did not both go theirs: %+v", tree.Entries)
	}
	if b, err := lookup.Blob(tree.Entries[0].Target); err != nil || string(b) != "c" {
		t.Fatalf("f is %q (%v), want c", b, err)
	}
}

// Nothing new on their side writes no tree, and a change against nothing
// is the whole of theirs added to ours.
func TestFoldChangeWithNothingToApply(t *testing.T) {
	lookup := NewMemoryLookup(SHA1)
	base := mkTree(t, lookup, file(t, lookup, "f", "a"))
	got, err := FoldChange(lookup, SHA1, base, base, base)
	if err != nil || got != base {
		t.Fatalf("no-op fold moved the tree: %s (%v)", got, err)
	}
	before := len(lookup.Trees)
	got, err = FoldChange(lookup, SHA1, base, base, base)
	if err != nil || got != base || len(lookup.Trees) != before {
		t.Fatalf("no-op fold wrote a tree: %s (%v), %d new", got, err, len(lookup.Trees)-before)
	}

	app := mkTree(t, lookup, file(t, lookup, "x.go", "package app\n"))
	root := mkTree(t, lookup, file(t, lookup, "README.md", "hi"))
	got, err = FoldChange(lookup, SHA1, EmptyTreeOID(SHA1), root, mkTree(t, lookup, dir("app", app)))
	if err != nil {
		t.Fatal(err)
	}
	want := mkTree(t, lookup, file(t, lookup, "README.md", "hi"), dir("app", app))
	if got != want {
		t.Fatalf("theirs not added to ours:\n got %s\nwant %s", got, want)
	}
}
