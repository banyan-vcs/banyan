package model

import (
	"errors"
	"fmt"
	"sort"
)

// Assembly algorithm (upstream write path) — docs/design/data-model.md §4.
//
// Information flow: subdirectory local commits ──ReplaceSubtree──▶ parent's
//        new tree ──synthesis──▶ root synthetic commit into the root timeline.
// All inputs are immutable objects ⇒ acyclic, deterministic, cacheable.

// TreeStore adds tree writes on top of ObjectLookup: new trees rewritten
// during assembly and projection must be persisted (server-side semantics);
// MemoryLookup / the storage layer each implement it.
type TreeStore interface {
	ObjectLookup
	PutTree(t *Tree) OID
}

// ReplaceSubtree returns the new root tree OID with the subtree at path in
// baseRoot replaced by subtree; a root path returns subtree directly. Trees
// along the path are rewritten and persisted via store.PutTree (immutable, content-addressed).
func ReplaceSubtree(store TreeStore, algo HashAlgo, baseRoot OID, path AnchorPath, subtree OID) (OID, error) {
	segs := path.Segments()
	if len(segs) == 0 {
		return subtree, nil
	}
	return replaceAt(store, algo, baseRoot, segs, subtree)
}

func replaceAt(store TreeStore, algo HashAlgo, treeOID OID, segs []string, subtree OID) (OID, error) {
	tree, err := store.Tree(treeOID)
	if err != nil {
		// git does not store an empty tree unless asked to, so no pack holds
		// that content address: one that is not there is the empty tree. A
		// view built from nothing and a directory whose parent is missing
		// both graft onto it.
		if treeOID != emptyTreeOID(algo) || !errors.Is(err, ErrObjectNotFound) {
			return "", fmt.Errorf("replace subtree %s: %w", treeOID, err)
		}
		tree = &Tree{}
	}
	name := segs[0]
	replaced := false
	entries := make([]TreeEntry, 0, len(tree.Entries)+1)
	for _, e := range tree.Entries {
		if e.Name == name {
			if !e.IsDir && len(segs) > 1 {
				return "", fmt.Errorf("replace subtree: %q in %s is a file, not a directory", name, treeOID)
			}
			if len(segs) == 1 {
				entries = append(entries, TreeEntry{Name: name, Mode: "40000", Target: subtree, IsDir: true})
				replaced = true
			} else {
				child, err := replaceAt(store, algo, e.Target, segs[1:], subtree)
				if err != nil {
					return "", err
				}
				entries = append(entries, TreeEntry{Name: name, Mode: "40000", Target: child, IsDir: true})
				replaced = true
			}
		} else {
			entries = append(entries, e)
		}
	}
	if !replaced {
		if len(segs) == 1 {
			entries = append(entries, TreeEntry{Name: name, Mode: "40000", Target: subtree, IsDir: true})
		} else {
			// Intermediate layer absent: build the missing directories level by level.
			child, err := replaceAt(store, algo, emptyTreeOID(algo), segs[1:], subtree)
			if err != nil {
				return "", err
			}
			entries = append(entries, TreeEntry{Name: name, Mode: "40000", Target: child, IsDir: true})
		}
	}
	return store.PutTree(&Tree{Entries: entries}), nil
}

func emptyTreeOID(algo HashAlgo) OID {
	return ObjectOID(TreeType, nil, algo)
}

// HeadResolver provides a timeline's current head (implemented by MetaStore).
type HeadResolver interface {
	TimelineHead(tl Timeline) (TimelineState, error)
}

// AssembleRoot performs upward assembly after a subdirectory commit (docs/design/data-model.md §4.2):
//
//  1. root_new = ReplaceSubtree(CurrentTree("/"), path, C.TreeOID)
//  2. synthetic commit into the root timeline (M1 synchronous mode)
//
// Returns the synthetic commit to write; the caller CASes new objects and the root head.
func AssembleRoot(store TreeStore, heads HeadResolver, algo HashAlgo, repo, rootName string, path AnchorPath, childCommit OID, by Identity) (*AnchoredCommit, error) {
	child, err := store.Commit(childCommit)
	if err != nil {
		return nil, fmt.Errorf("assemble: %w", err)
	}
	rootTL := Timeline{Repo: repo, Anchor: RootAnchor, Name: rootName}
	state, err := heads.TimelineHead(rootTL)
	if err != nil {
		return nil, fmt.Errorf("assemble: root timeline: %w", err)
	}
	var baseRoot OID
	var parents []OID
	if !state.Head.IsZero() {
		rootCommit, err := store.Commit(state.Head)
		if err != nil {
			return nil, err
		}
		baseRoot = rootCommit.TreeOID
		parents = []OID{state.Head}
	} else {
		baseRoot = emptyTreeOID(algo)
	}
	newRoot, err := ReplaceSubtree(store, algo, baseRoot, path, child.TreeOID)
	if err != nil {
		return nil, err
	}
	return &AnchoredCommit{
		Anchor:    RootAnchor,
		TreeOID:   newRoot,
		Parents:   parents,
		Author:    by,
		Committer: by,
		Message:   fmt.Sprintf("banyan: assemble %s@%s\n", path, childCommit),
		Synthetic: true,
	}, nil
}

// EmptyTreeOID exposes the content-addressed empty tree (the fold-genesis
// base for view weaving, docs/design/data-model.md §13).
func EmptyTreeOID(algo HashAlgo) OID { return emptyTreeOID(algo) }

// FoldChange returns the tree theirs describes once its change against base
// has landed on ours — at tree level, what a rebase applies. An entry only
// theirs touched takes theirs (a deletion included), an entry only ours
// touched stays ours, and a directory both touched is merged entry by entry.
// Where the two changed one entry differently, theirs stands: the caller
// folds in order, and theirs is the later commit.
func FoldChange(store TreeStore, algo HashAlgo, base, ours, theirs OID) (OID, error) {
	read := func(oid OID) (*Tree, error) {
		if oid.IsZero() {
			return &Tree{}, nil
		}
		t, err := store.Tree(oid)
		if err != nil {
			if oid == emptyTreeOID(algo) && errors.Is(err, ErrObjectNotFound) {
				return &Tree{}, nil
			}
			return nil, err
		}
		return t, nil
	}
	b, err := read(base)
	if err != nil {
		return "", fmt.Errorf("fold change: base %s: %w", base, err)
	}
	o, err := read(ours)
	if err != nil {
		return "", fmt.Errorf("fold change: ours %s: %w", ours, err)
	}
	t, err := read(theirs)
	if err != nil {
		return "", fmt.Errorf("fold change: theirs %s: %w", theirs, err)
	}
	return foldTrees(store, algo, b, o, t)
}

func foldTrees(store TreeStore, algo HashAlgo, base, ours, theirs *Tree) (OID, error) {
	byName := func(t *Tree) map[string]TreeEntry {
		m := make(map[string]TreeEntry, len(t.Entries))
		for _, e := range t.Entries {
			m[e.Name] = e
		}
		return m
	}
	b, o, t := byName(base), byName(ours), byName(theirs)
	names := make([]string, 0, len(o)+len(t))
	seen := map[string]bool{}
	for _, m := range []map[string]TreeEntry{o, t, b} {
		for name := range m {
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)

	same := func(x TreeEntry, xok bool, y TreeEntry, yok bool) bool {
		return xok == yok && (!xok || x == y)
	}
	var out []TreeEntry
	for _, name := range names {
		be, bok := b[name]
		oe, ook := o[name]
		te, tok := t[name]
		switch {
		case same(te, tok, be, bok): // theirs did not touch it
			if ook {
				out = append(out, oe)
			}
		case same(oe, ook, be, bok): // only theirs touched it
			if tok {
				out = append(out, te)
			}
		case same(oe, ook, te, tok): // both made the same change
			if ook {
				out = append(out, oe)
			}
		case bok && ook && tok && be.IsDir && oe.IsDir && te.IsDir:
			child, err := FoldChange(store, algo, be.Target, oe.Target, te.Target)
			if err != nil {
				return "", err
			}
			mode := oe.Mode
			if mode == "" {
				mode = te.Mode
			}
			out = append(out, TreeEntry{Name: name, Mode: mode, Target: child, IsDir: true})
		default: // both changed it, differently: theirs stands
			if tok {
				out = append(out, te)
			}
		}
	}
	merged := &Tree{Entries: out}
	if merged.OID(algo) == ours.OID(algo) {
		return ours.OID(algo), nil // nothing of theirs was new: no tree to write
	}
	return store.PutTree(merged), nil
}
