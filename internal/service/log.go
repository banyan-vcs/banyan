package service

import (
	"context"
	"strings"

	"github.com/banyan-vcs/banyan/internal/model"
)

// Log is the server-side history query (docs/design/data-model.md §10): post-order DFS over
// the unified DAG — hashes match the git view exactly; path filtering is
// query semantics only ("problem queries are RPCs"). Moved here from
// the rpc handler (docs/gateway/service-api.md §6) so every frontend shares one implementation.
type LogEntry struct {
	OID     string `json:"oid"`
	Subject string `json:"subject"`
	Author  string `json:"author"`
	When    int64  `json:"when"`
	Parents int    `json:"parents"`
	// ParentOIDs carries the actual parent OIDs (first parent first) so the
	// web commit view can diff a commit against its parent.
	ParentOIDs []string `json:"parentOids,omitempty"`
}

// Log returns up to limit entries (newest first). from zero = the woven
// tip of rev ("" = the repo's default branch) — from wins when both are
// given, so cursor paging from any starting tip keeps working. path
// ("/a/b" anchor form, "" = full history) keeps only commits whose X-view
// subtree changed. With a sub the walk is the directory's view of the
// revision (SubtreeRev) and path is relative to the directory
// (docs/design/subtree-parity.md §5).
func (s *Service) Log(ctx context.Context, repo, sub, rev string, from model.OID, path string, limit int) (entries []LogEntry, usedFrom model.OID, err error) {
	if limit <= 0 {
		limit = 20
	}
	ap, err := parseSub(sub)
	if err != nil {
		return nil, "", err
	}
	branch := rev
	if from.IsZero() {
		if branch == "" {
			if branch, err = s.defaultBranchOf(ctx, repo); err != nil {
				return nil, "", err
			}
		}
		var tip model.OID
		if ap.IsRoot() {
			tip, err = s.Views.RootTip(ctx, repo, branch)
		} else {
			tip, _, err = s.Views.SubtreeHead(ctx, repo, ap, branch)
		}
		if err != nil {
			return nil, "", err
		}
		if tip.IsZero() && rev != "" {
			// No branch of that name holds commits: a tag or a commit's id,
			// as every read takes them. The walk then starts at a commit,
			// and the default branch stays the path filter's oracle.
			if head, ok := s.revisionHead(ctx, repo, rev); ok {
				tip, branch = head, ""
			}
		}
		if tip.IsZero() {
			return []LogEntry{}, "", nil
		}
		from = tip
	}
	usedFrom = from

	filtered := false
	if path != "" {
		if !ap.IsRoot() && !strings.HasPrefix(path, "/") {
			path = "/" + path // the directory's view is the root of its paths
		}
		anchor, err := model.ParseAnchorPath(path)
		if err != nil {
			return nil, "", invalid("path: %v", err)
		}
		path, filtered = string(anchor), true
	}

	// Post-order DFS: full parent traversal, topological order (old→new); the
	// newest limit entries are then taken from the end.
	visited := map[model.OID]bool{}
	var order []model.OID
	var visit func(oid model.OID) error
	visit = func(oid model.OID) error {
		if visited[oid] {
			return nil
		}
		visited[oid] = true
		ci, err := s.Objects.CommitInfo(repo, oid)
		if err != nil {
			return err
		}
		for _, p := range ci.Parents {
			if err := visit(p); err != nil {
				return err
			}
		}
		order = append(order, oid)
		return nil
	}
	if err := visit(from); err != nil {
		return nil, "", err
	}

	lookup := s.Objects.Lookup(repo)
	// A path that names a file is followed as a file: what is compared
	// between a commit and its parents is the blob at that path. Until
	// this was told apart, a file path went down the directory branch,
	// where every commit holding the file read as "absent" and every
	// commit before it as "changed" — the exact inverse of the filter's
	// contract.
	filePath := false
	if filtered {
		if branch == "" { // the walk starts at from; the default branch's tip is the oracle
			if b, berr := s.defaultBranchOf(ctx, repo); berr == nil {
				branch = b
			}
		}
		filePath = s.pathNamesAFile(ctx, repo, branch, lookup, order, model.AnchorPath(path))
	}
	segs := model.AnchorPath(path).Segments()
	subMemo := map[model.OID]model.OID{}
	// xview normalizes any commit's tree to the X view: a whole-repo tree maps
	// to its subtree at path; a tree lacking path's first segment is itself
	// the X-view root tree (subtree-side commit / view tip) — docs/design/data-model.md §10.
	xview := func(tree model.OID) model.OID {
		if v, ok := subMemo[tree]; ok {
			return v
		}
		v := model.OID("")
		switch {
		case !filtered:
			v = tree
		case filePath:
			v = fileAt(lookup, tree, segs)
		case hasTopEntry(lookup, tree, firstSegment(path)):
			v = model.SubtreeAt(lookup, tree, model.AnchorPath(path))
		default:
			v = tree
		}
		subMemo[tree] = v
		return v
	}
	subOf := func(oid model.OID) model.OID {
		ci, err := s.Objects.CommitInfo(repo, oid)
		if err != nil {
			return ""
		}
		return xview(ci.Tree)
	}

	entries = make([]LogEntry, 0, limit)
	for i := len(order) - 1; i >= 0 && len(entries) < limit; i-- {
		oid := order[i]
		ci, err := s.Objects.CommitInfo(repo, oid)
		if err != nil {
			continue
		}
		if filtered {
			sub := subOf(oid)
			if sub.IsZero() && !filePath {
				continue // path absent in this commit
			}
			// A file that is gone is a change too: the commit that removed
			// it has none where its parent had one. A root commit counts
			// only when it holds the file.
			touched := len(ci.Parents) == 0 && (sub != "" || !filePath)
			for _, p := range ci.Parents {
				if subOf(p) != sub {
					touched = true
					break
				}
			}
			if !touched {
				continue
			}
		}
		c, cerr := lookup.Commit(oid)
		if cerr != nil {
			continue
		}
		entries = append(entries, LogEntry{
			OID:     string(oid),
			Subject: firstLine(c.Message),
			Author:  c.Author.Name + " <" + c.Author.Email + ">",
			When:    ci.When,
			Parents: len(ci.Parents),
			ParentOIDs: func() []string {
				ps := make([]string, len(ci.Parents))
				for i, p := range ci.Parents {
					ps[i] = string(p)
				}
				return ps
			}(),
		})
	}
	return entries, usedFrom, nil
}

func firstLine(s string) string {
	return strings.SplitN(strings.TrimRight(s, "\n"), "\n", 2)[0]
}

func firstSegment(path string) string {
	segs := model.AnchorPath(path).Segments()
	if len(segs) == 0 {
		return ""
	}
	return segs[0]
}

func hasTopEntry(lookup model.ObjectLookup, tree model.OID, name string) bool {
	if name == "" {
		return false
	}
	t, err := lookup.Tree(tree)
	if err != nil {
		return false
	}
	for _, e := range t.Entries {
		if e.Name == name {
			return true
		}
	}
	return false
}

// pathNamesAFile reports whether a path names a file rather than a
// directory. The branch's own tip decides first: its tree is rooted at the
// whole repository, where both spellings can be told apart, and one
// oracle keeps the kind the same across pages. A path the tip no longer
// holds — it was deleted — is read off the oldest commit in the walk
// whose tree carries the path's first segment at its top. The tip is what
// makes a walk that starts at a subtree view's head work: every tree in
// it is rooted at the directory, so the walk alone cannot tell /lib the
// directory from a file, and would follow it into an empty answer. A path
// no commit ever held is followed as a file: nothing matches it then,
// which is the answer; the directory branch would answer everything.
func (s *Service) pathNamesAFile(ctx context.Context, repo, branch string, lookup model.ObjectLookup, order []model.OID, path model.AnchorPath) bool {
	segs := path.Segments()
	if len(segs) == 0 {
		return false
	}
	var trees []model.OID
	if branch != "" {
		if tip, err := s.Views.RootTip(ctx, repo, branch); err == nil && !tip.IsZero() {
			if ci, err := lookup.Commit(tip); err == nil {
				trees = append(trees, ci.TreeOID)
			}
		}
	}
	for _, oid := range order { // oldest first
		if ci, err := lookup.Commit(oid); err == nil {
			trees = append(trees, ci.TreeOID)
		}
	}
	for _, tree := range trees {
		if hasTopEntry(lookup, tree, segs[0]) {
			return model.SubtreeAt(lookup, tree, path).IsZero()
		}
	}
	return true
}

// fileAt is the blob a file path names in a tree, zero when the tree has
// no such file. A tree without the path's first segment is a subtree-side
// commit's — rooted at that directory — so there the file is looked up
// under what is left of the path.
func fileAt(lookup model.ObjectLookup, tree model.OID, segs []string) model.OID {
	cur := tree
	for i, seg := range segs {
		t, err := lookup.Tree(cur)
		if err != nil {
			return ""
		}
		found := -1
		for j := range t.Entries {
			if t.Entries[j].Name == seg {
				found = j
				break
			}
		}
		if found < 0 {
			if i == 0 && len(segs) > 1 {
				return fileAt(lookup, tree, segs[1:])
			}
			return ""
		}
		e := t.Entries[found]
		if i == len(segs)-1 {
			if e.IsDir {
				return "" // a directory where the file was
			}
			return e.Target
		}
		if !e.IsDir {
			return ""
		}
		cur = e.Target
	}
	return ""
}
