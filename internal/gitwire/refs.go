package gitwire

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/view"
)

// Ref is one externally exposed ref view (docs/gateway/git-compat.md §6).
type Ref struct {
	Name string // git-visible name, e.g. refs/heads/main
	OID  model.OID
}

// ResolveRefs generates the ref list for a (virtual) repo (docs/gateway/git-compat.md §6, docs/design/data-model.md §13):
//
//	Root repo: the woven root view per branch — a pure function of the
//	timeline tips (root-local + all subtree timelines), materialized on read.
//	Subtree repo: every branch's view at the directory, each the projection
//	of its root history there with the local timelines folded in
//	(resolveSubtreeRefs).
func (s *Server) ResolveRefs(ctx context.Context, vr VirtualRepo) ([]Ref, error) {
	info, err := s.Meta.GetRepo(ctx, vr.Repo)
	if err != nil {
		return nil, err
	}
	defaultBranch := info.DefaultBranch
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	if vr.Sub.IsRoot() {
		return s.resolveRootRefs(ctx, vr.Repo, defaultBranch)
	}
	return s.resolveSubtreeRefs(ctx, vr, defaultBranch)
}

// resolveRootRefs is the root advertisement: every branch's woven view, the
// auxiliary refs verbatim, and the projections. One reading of the
// repository's timelines feeds all three. It used to be one listing and a
// read per subtree timeline for every branch — thousands of refs round
// trips for a repository of thousands of branches, three times over in one
// clone (docs/storage/distribution.md §5).
func (s *Server) resolveRootRefs(ctx context.Context, repo, defaultBranch string) ([]Ref, error) {
	tips, err := s.tips(ctx, repo)
	if err != nil {
		return nil, err
	}
	var branches []string
	for _, tl := range tips.Timelines() {
		if tl.Anchor == model.RootAnchor && !strings.HasPrefix(tl.Name, "refs/") {
			branches = append(branches, tl.Name)
		}
	}
	heads, err := s.Views.RootTips(ctx, repo, branches, tips)
	if err != nil {
		// A branch whose view cannot be woven fails the advertisement:
		// skipping it would present a populated repository as empty, where
		// git's upload-pack dies on a ref it cannot read.
		return nil, err
	}
	var refs []Ref
	if head := heads[defaultBranch]; !head.IsZero() {
		refs = append(refs, Ref{Name: "HEAD", OID: head})
	}
	for _, tl := range tips.Timelines() {
		if tl.Anchor != model.RootAnchor {
			continue // directory timelines fold into the branches' views; the woven family is bookkeeping
		}
		if strings.HasPrefix(tl.Name, "refs/") {
			// Auxiliary refs point at fixed objects (tag objects,
			// commits) — no derived view: the stored head is the ref.
			if head := tips.Head(repo, tl.Anchor, tl.Name); !head.IsZero() {
				refs = append(refs, Ref{Name: tl.Name, OID: head})
			}
			continue
		}
		if head := heads[tl.Name]; !head.IsZero() {
			refs = append(refs, Ref{Name: tl.RefName(), OID: head})
		}
	}
	// Projection refs join the advertisement unless a verbatim aux
	// ref already owns the name (UpdateReferences could have written
	// one; first-wins keeps the advertisement free of duplicates) —
	// and only when this face advertises them at all (gitaly/GitLab
	// mode; a plain standalone clone never names a subtree by ref, and
	// every advertised tip must be fetchable: the projection chains
	// cost real bytes in every clone, git.git ~135MiB of 445).
	if s.AdvertiseProjections {
		have := map[string]bool{}
		for _, r := range refs {
			have[r.Name] = true
		}
		for _, r := range s.ProjectionRefs(ctx, repo, defaultBranch, tips) {
			if !have[r.Name] {
				refs = append(refs, r)
			}
		}
	}
	return refs, nil
}

// tipsMemo carries one reading of a repository's timelines across the
// resolves of a single request. upload-pack resolves the advertisement
// twice — the wants against the tips, then the full-clone signature — and
// each resolution was a refs round trip of its own.
type tipsMemo struct {
	mu sync.Mutex
	by map[string]*view.Tips
}

type tipsMemoKey struct{}

// WithTipsMemo returns a context under which the advertisement's reading of
// a repository's timelines is taken once per request.
func WithTipsMemo(ctx context.Context) context.Context {
	return context.WithValue(ctx, tipsMemoKey{}, &tipsMemo{by: map[string]*view.Tips{}})
}

// tips reads a repository's timelines for ResolveRefs: from the request's
// memo when there is one, from the view engine otherwise. A failed reading
// is not kept — the next resolve takes its own.
func (s *Server) tips(ctx context.Context, repo string) (*view.Tips, error) {
	m, ok := ctx.Value(tipsMemoKey{}).(*tipsMemo)
	if !ok {
		return s.Views.ReadTips(ctx, repo)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.by[repo]; ok {
		return t, nil
	}
	t, err := s.Views.ReadTips(ctx, repo)
	if err != nil {
		return nil, err
	}
	m.by[repo] = t
	return t, nil
}

// projectionRefs lists the subtree-projection refs (docs/integration/gitlab-integration.md §7): every
// top-level directory of the default branch's root view is addressable as a
// repository of its own inside the parent's ref space — refs/banyan/tree/<dir>
// points at exactly what the /tree/<dir> face serves (the scoped weave:
// projection of root-local history plus any local timeline at or below that
// path). Front ends that only know whole repos — GitLab in gitaly mode —
// get banyan's signature any-subtree-is-a-repo through the ref namespace,
// one URL, one credential, one permission surface.
//
// tips is a reading of the repository's timelines the caller already holds,
// or nil to take one here.
func (s *Server) ProjectionRefs(ctx context.Context, repo string, defaultBranch string, tips *view.Tips) []Ref {
	if tips == nil {
		var err error
		if tips, err = s.tips(ctx, repo); err != nil {
			return nil
		}
	}
	heads, err := s.Views.RootTips(ctx, repo, []string{defaultBranch}, tips)
	if err != nil || heads[defaultBranch].IsZero() {
		return nil // no commits on the default branch: nothing to project
	}
	tip := heads[defaultBranch]
	rec, err := s.Objects.Lookup(repo).Commit(tip)
	if err != nil {
		return nil
	}
	tree, err := s.Objects.Lookup(repo).Tree(rec.TreeOID)
	if err != nil {
		return nil
	}
	// Directories with local timeline activity at or below them fold those
	// commits in (a strictly longer chain than the shared derivation) —
	// they keep the full SubtreeHead. Rare: subtree pushes only.
	local := map[string]bool{}
	for _, tl := range tips.Timelines() {
		if tl.Name != defaultBranch || tl.Anchor == model.RootAnchor || view.IsWovenFamily(tl.Anchor) {
			continue
		}
		if tips.Head(repo, tl.Anchor, tl.Name).IsZero() {
			continue
		}
		if seg := strings.SplitN(strings.TrimPrefix(string(tl.Anchor), "/"), "/", 2); len(seg) > 0 && seg[0] != "" {
			local[seg[0]] = true
		}
	}
	// Shared-walk heads (docs/operations/performance.md §3b finding ④): ONE
	// history walk derives every directory's head instead of a SubtreeHead
	// per directory (O(dirs × history)). The persisted /.woven/proj snapshot
	// (发现⑤ ①) answers a cold process in O(dirs) meta reads; the walk
	// (which persists the chains the advertised OIDs promise AND refreshes
	// the snapshot) stays the fallback for the first advertisement after a
	// push or a reset.
	rootLocal := tips.Head(repo, model.RootAnchor, defaultBranch)
	var plainDirs []string
	for _, e := range tree.Entries {
		if e.IsDir && e.Mode != "160000" && !local[e.Name] {
			plainDirs = append(plainDirs, e.Name)
		}
	}
	headsByDir := s.Views.SnapshotHeadsFrom(tips, repo, defaultBranch, rootLocal, plainDirs)
	if headsByDir == nil {
		headsByDir = s.Views.HeadsFor(repo, defaultBranch, rootLocal)
	}
	var out []Ref
	for _, e := range tree.Entries {
		if !e.IsDir || e.Mode == "160000" {
			continue // blobs and gitlinks have no subtree view
		}
		var head model.OID
		if local[e.Name] {
			if h, _, serr := s.Views.SubtreeHeadFrom(ctx, repo, model.AnchorPath("/"+e.Name), defaultBranch, tips); serr == nil {
				head = h
			}
		} else {
			head = headsByDir[e.Name]
		}
		if head.IsZero() {
			continue // path never existed in history: /tree/ answers empty too
		}
		out = append(out, Ref{Name: projectionRefPrefix + e.Name, OID: head})
	}
	return out
}

// projectionRefPrefix is the reserved namespace for subtree projections.
const projectionRefPrefix = "refs/banyan/tree/"

// projectionRefPath maps a ref name onto its projected top-level directory,
// ok only for the single-segment form the advertisement emits.
func projectionRefPath(ref string) (string, bool) {
	rest, ok := strings.CutPrefix(ref, projectionRefPrefix)
	if !ok {
		return "", false
	}
	if rest == "" || strings.Contains(rest, "/") {
		return "", false
	}
	return rest, true
}

// subtreeBranchName is the timeline branch a projection push lands on: the
// subtree view's default — the same branch the /tree/<dir> face pushes.
func (s *Server) subtreeBranchName(ctx context.Context, repo string) string {
	if info, err := s.Meta.GetRepo(ctx, repo); err == nil {
		return info.DefaultBranchName()
	}
	return model.DefaultBranch
}

// resolveSubtreeRefs is a directory's advertisement
// (docs/design/subtree-parity.md §2): every root branch's view at the path,
// and every branch the root does not have that keeps a timeline of its own
// there. A branch whose view at the path is empty is left out — the path
// never existed in its history — and HEAD points at the default branch. The
// reading is taken once for every branch, and a view that cannot be woven
// fails the advertisement the way the root's does.
func (s *Server) resolveSubtreeRefs(ctx context.Context, vr VirtualRepo, defaultBranch string) ([]Ref, error) {
	tips, err := s.tips(ctx, vr.Repo)
	if err != nil {
		return nil, err
	}
	var names []string // root branches first, then the directory's own — the reading's order
	seen := map[string]bool{}
	for _, tl := range tips.Timelines() {
		if seen[tl.Name] || strings.HasPrefix(tl.Name, "refs/") || view.IsWovenFamily(tl.Anchor) {
			continue
		}
		if tl.Anchor == model.RootAnchor || tl.Anchor == vr.Sub {
			seen[tl.Name] = true
			names = append(names, tl.Name)
		}
	}
	refs := make([]Ref, 0, len(names)+1)
	heads, err := s.subtreeHeads(ctx, vr, names, tips)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if head := heads[name]; !head.IsZero() {
			if name == defaultBranch {
				refs = append(refs, Ref{Name: "HEAD", OID: head})
			}
			refs = append(refs, Ref{Name: "refs/heads/" + name, OID: head})
		}
	}
	return refs, nil
}

// subtreeHeads answers each named branch's view head at the directory. A
// root branch that no timeline touches there — neither the directory's own
// nor a directory's above or below it — is its root history's projection,
// nothing more; those come from the shared derivation in one go, the
// persisted rows where they stand and else one walk over the union of the
// branches, so what the branches share they pay for once
// (docs/design/subtree-parity.md §8). Everything else weaves: the branches
// with timelines folded in, and the directory's own. A branch the derivation
// left out weaves too, and fails the advertisement there if it must.
func (s *Server) subtreeHeads(ctx context.Context, vr VirtualRepo, names []string, tips *view.Tips) (map[string]model.OID, error) {
	scope := vr.Sub
	dir := strings.TrimPrefix(string(scope), "/")
	folded := map[string]bool{}
	for _, tl := range tips.Timelines() {
		if tl.Anchor != model.RootAnchor && !view.IsWovenFamily(tl.Anchor) &&
			view.Touching(tl.Anchor, scope) && !tips.Head(vr.Repo, tl.Anchor, tl.Name).IsZero() {
			folded[tl.Name] = true
		}
	}
	roots := map[string]model.OID{}
	for _, name := range names {
		if !folded[name] {
			if root := tips.Head(vr.Repo, model.RootAnchor, name); !root.IsZero() {
				roots[name] = root
			}
		}
	}
	shared := s.Views.HeadsForMany(ctx, vr.Repo, roots, []string{dir}, tips)
	heads := make(map[string]model.OID, len(names))
	for _, name := range names {
		if m, ok := shared[name]; ok {
			heads[name] = m[dir]
			continue
		}
		head, _, herr := s.Views.SubtreeHeadFrom(ctx, vr.Repo, scope, name, tips)
		if herr != nil {
			return nil, fmt.Errorf("branch %s: %w", name, herr)
		}
		heads[name] = head
	}
	return heads, nil
}
