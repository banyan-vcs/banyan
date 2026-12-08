package kit

import (
	"context"

	"github.com/banyan-vcs/banyan/internal/model"
)

type TreeBlob struct {
	Path string
	OID  model.OID
}

func (s *Base) ListTreeBlobPaths(ctx context.Context, repo string, tree model.OID) ([]TreeBlob, error) {
	lookup := s.Objects.Lookup(repo)
	var out []TreeBlob
	var walk func(tree model.OID, prefix string) error
	walk = func(tree model.OID, prefix string) error {
		t, err := lookup.Tree(tree)
		if err != nil {
			return nil // unreadable subtree: report what is readable
		}
		for _, e := range t.Entries {
			switch {
			case e.IsDir:
				if err := walk(e.Target, prefix+e.Name+"/"); err != nil {
					return err
				}
			case e.Mode == "160000":
				continue
			default:
				out = append(out, TreeBlob{Path: prefix + e.Name, OID: e.Target})
			}
		}
		return nil
	}
	if err := walk(tree, ""); err != nil {
		return nil, err
	}
	return out, nil
}

// entryAtPath resolves a tree entry by walking path segments from tree.
// An empty path yields nil (the tree itself).
func (s *Base) EntryAtPath(ctx context.Context, repo string, tree model.OID, path string) (*model.TreeEntry, error) {
	segs := SplitPath(path)
	if len(segs) == 0 {
		return nil, nil
	}
	lookup := s.Objects.Lookup(repo)
	cur := tree
	var entry *model.TreeEntry
	for _, seg := range segs {
		t, err := lookup.Tree(cur)
		if err != nil {
			return nil, err
		}
		entry = nil
		for i := range t.Entries {
			if t.Entries[i].Name == seg {
				entry = &t.Entries[i]
				break
			}
		}
		if entry == nil {
			return nil, nil
		}
		if entry.IsDir {
			cur = entry.Target
		}
	}
	return entry, nil
}

// pathTouched reports whether the path's entry differs between a commit and
// its first parent (root commits touch everything they contain).
func (s *Base) PathTouched(ctx context.Context, repo string, rec *CommitRecord, path string) bool {
	entry, _ := s.EntryAtPath(ctx, repo, rec.Tree, path)
	if len(rec.Parents) == 0 {
		return entry != nil
	}
	pr, err := s.CommitRecord(ctx, repo, rec.Parents[0])
	if err != nil {
		return entry != nil
	}
	parentEntry, _ := s.EntryAtPath(ctx, repo, pr.Tree, path)
	if entry == nil || parentEntry == nil {
		return entry != nil || parentEntry != nil
	}
	return entry.Target != parentEntry.Target || entry.Mode != parentEntry.Mode
}
