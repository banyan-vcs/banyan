// Package view derives git-visible views from timeline state (docs/design/data-model.md §13,
// design v5 assembly-on-read). The ONLY stored mutable state is per-timeline
// heads (root-local plus one per directory); every git view is a pure, cached
// function of those heads:
//
//	SubtreeHead(X): projection of the root-local chain into X, combined with
//	                X's local timeline by the descendant rule (carried over
//	                from v4 unchanged).
//	RootTip:        linear weave — all source commits (the root-local chain
//	                plus every subtree timeline's local commits) folded in
//	                deterministic (time, anchor, oid) topological order into a
//	                merge-free root history; subtree entries re-tree into root
//	                scope via ReplaceSubtree.
//
// The write path therefore touches exactly one timeline per push: no
// cross-directory lock coupling, directory-granular CAS, and a root history
// with zero merge scaffolding.
package view

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

type Service struct {
	Meta    meta.MetaStore
	Objects *storage.ObjectService
	Algo    model.HashAlgo

	mu         sync.Mutex
	subCache   map[subKey]model.OID
	rootCache  map[rootKey]model.OID
	headsCache map[headsKey]map[string]model.OID
	headsFIFO  []headsKey // insertion order for FIFO eviction (headsCacheMax)
}

func New(meta meta.MetaStore, objects *storage.ObjectService, algo model.HashAlgo) *Service {
	return &Service{
		Meta:       meta,
		Objects:    objects,
		Algo:       algo,
		subCache:   map[subKey]model.OID{},
		rootCache:  map[rootKey]model.OID{},
		headsCache: map[headsKey]map[string]model.OID{},
	}
}

// wovenAnchor is the internal timeline family persisting each branch's
// woven root-view tip: the append anchor that makes the weave arrival-ordered
// and prefix-stable across recomputation and restarts (docs/design/data-model.md §13).
const wovenAnchor = model.AnchorPath("/.woven")

// wovenAnchorFor is the persisted append anchor of one scoped view's weave.
func wovenAnchorFor(scope model.AnchorPath) model.AnchorPath {
	return model.AnchorPath(string(wovenAnchor) + string(scope))
}

// srcMarker is the per-source woven marker of one view: how far along a
// contributing source chain this view has folded, recorded in SOURCE space
// (original client OIDs). Exclusion by the rewrite-space /.woven ancestry
// cannot see graft sources — their originals never enter it, only their
// rewrites do — so every materialization would re-fold them (duplicate
// subjects, churning tips). Markers close that gap (docs/design/data-model.md §13).
func srcMarker(view, src model.AnchorPath) model.AnchorPath {
	return model.AnchorPath(string(wovenAnchor) + string(view) + "@" + string(src))
}

// IsWovenFamily reports whether an anchor belongs to the internal /.woven
// family. Exported for the service layer's subtree listing (docs/gateway/authorization.md §8):
// those timelines are materialization bookkeeping, not user-visible history.
func IsWovenFamily(a model.AnchorPath) bool {
	return strings.HasPrefix(string(a), string(wovenAnchor))
}

type subKey struct {
	repo   string
	sub    model.AnchorPath
	branch string
	root   model.OID
	local  model.OID
}

type rootKey struct {
	repo   string
	branch string
	root   model.OID
	subs   string // sorted "anchor@head,..." — the full materialization input
	scope  model.AnchorPath
}

// SubtreeHead returns the subtree view head and the root-local head.
// Plain scopes (no descendant timeline activity) use the identity-preserving
// projection + descendant rule (docs/design/data-model.md §12). When any timeline exists at an
// anchor strictly BELOW this scope, the view must weave those descendant
// changes in (docs/design/data-model.md §13) — the same linear weave as the root view, scoped
// to X: root-local projections and X's own locals fold as full X-scoped
// trees, descendant locals graft at their relative paths.
//
// The root-local head is zero for a branch the root does not have: that is a
// directory's own branch, and its view is the local segment's alone
// (docs/design/subtree-parity.md §2).
func (s *Service) SubtreeHead(ctx context.Context, repo string, sub model.AnchorPath, branch string) (head, rootLocal model.OID, err error) {
	t, err := s.ReadTips(ctx, repo)
	if err != nil {
		return "", "", err
	}
	return s.SubtreeHeadFrom(ctx, repo, sub, branch, t)
}

// SubtreeHeadFrom is SubtreeHead woven from a reading the caller already
// holds — one advertisement reads the repository once for every head it
// names, root branches and directory views alike.
func (s *Service) SubtreeHeadFrom(ctx context.Context, repo string, sub model.AnchorPath, branch string, t *Tips) (head, rootLocal model.OID, err error) {
	// One weave materialization = one synth batch: every synthetic the
	// projection + fold produce persists as a single pack (docs/operations/performance.md P0-2);
	// the pre-CAS flush keeps "registration is the fact" intact.
	s.Objects.BeginSynthBatch(repo)
	defer s.Objects.EndSynthBatch(repo)
	// A branch the root does not have is a directory's own
	// (docs/design/subtree-parity.md §2): nothing projects into the scope and
	// no projection-side delta follows the prefix, so the view is whatever the
	// local segment holds — empty when the directory keeps no such timeline.
	if state, ok := t.state(repo, model.RootAnchor, branch); ok {
		rootLocal = state.Head
	}

	// The append-weave subsumes the plain path: its prefix IS the plain
	// combined chain (identity OIDs) and appended entries (projection-side
	// delta + descendant locals) only ever follow it. With no entries it
	// returns the prefix verbatim, so plain repos keep byte-stable views.
	head, werr := s.weaveScopedAppend(ctx, repo, branch, sub, rootLocal, t)
	if werr != nil {
		return "", "", werr
	}
	// The head leaves for clients and for the push guards from here. Whatever
	// the projection and the fold synthesized for it is registered first: an
	// empty result costs nothing, a failed one fails the view.
	if err := s.Objects.FlushSynthBatch(repo); err != nil {
		return "", "", fmt.Errorf("subtree view %s%s: persist view objects: %w", repo, sub, err)
	}
	return head, rootLocal, nil
}

// isStrictlyBelow reports whether a is an anchor strictly below scope.
func isStrictlyBelow(a model.AnchorPath, scope model.AnchorPath) bool {
	if scope.IsRoot() {
		return a != model.RootAnchor
	}
	return strings.HasPrefix(string(a), string(scope)+"/")
}

// Touching reports whether a timeline at anchor contributes to the view of
// scope: the scope's own, one strictly below it (its locals are grafted), or
// one the scope sits below (its locals are projected in). Exported for the
// subtree advertisement, which reads untouched scopes off the shared
// projection derivation and weaves the rest.
func Touching(anchor, scope model.AnchorPath) bool {
	if anchor == scope {
		return true
	}
	return isStrictlyBelow(anchor, scope) || isStrictlyBelow(scope, anchor)
}

// SubtreeNames lists the branches a subtree advertises, in the reading's
// order: the root's first, then the directory's own
// (docs/design/subtree-parity.md §2). Auxiliary refs and the woven family
// are not branches.
func SubtreeNames(tips *Tips, scope model.AnchorPath) []string {
	var names []string
	seen := map[string]bool{}
	for _, tl := range tips.Timelines() {
		if seen[tl.Name] || strings.HasPrefix(tl.Name, "refs/") || IsWovenFamily(tl.Anchor) {
			continue
		}
		if tl.Anchor == model.RootAnchor || tl.Anchor == scope {
			seen[tl.Name] = true
			names = append(names, tl.Name)
		}
	}
	return names
}

// SubtreeHeads answers each named branch's view head at the directory. A
// root branch that no timeline touches there — neither the directory's own
// nor a directory's above or below it — is its root history's projection,
// nothing more; those come from the shared derivation in one go, the
// persisted rows where they stand and else one walk over the union of the
// branches, so what the branches share they pay for once
// (docs/design/subtree-parity.md §8). Everything else weaves: the branches
// with timelines folded in, and the directory's own. A branch the derivation
// left out weaves too, and fails the listing there if it must. The git
// advertisement and the JSON listing both read it.
func (s *Service) SubtreeHeads(ctx context.Context, repo string, scope model.AnchorPath, names []string, tips *Tips) (map[string]model.OID, error) {
	dir := strings.TrimPrefix(string(scope), "/")
	folded := map[string]bool{}
	for _, tl := range tips.Timelines() {
		if tl.Anchor != model.RootAnchor && !IsWovenFamily(tl.Anchor) &&
			Touching(tl.Anchor, scope) && !tips.Head(repo, tl.Anchor, tl.Name).IsZero() {
			folded[tl.Name] = true
		}
	}
	roots := map[string]model.OID{}
	for _, name := range names {
		if !folded[name] {
			if root := tips.Head(repo, model.RootAnchor, name); !root.IsZero() {
				roots[name] = root
			}
		}
	}
	shared := s.HeadsForMany(ctx, repo, roots, []string{dir}, tips)
	heads := make(map[string]model.OID, len(names))
	for _, name := range names {
		if m, ok := shared[name]; ok {
			heads[name] = m[dir]
			continue
		}
		head, _, herr := s.SubtreeHeadFrom(ctx, repo, scope, name, tips)
		if herr != nil {
			return nil, fmt.Errorf("branch %s: %w", name, herr)
		}
		heads[name] = head
	}
	return heads, nil
}

// subtreeTip computes and caches the combined subtree head: projection chain
// plus local timeline merged by the descendant rule. A pure function of
// (rootLocal, localTip) — deterministic, recomputable after restart.
func (s *Service) subtreeTip(repo string, sub model.AnchorPath, branch string, rootLocal, localTip model.OID) (model.OID, error) {
	key := subKey{repo: repo, sub: sub, branch: branch, root: rootLocal, local: localTip}
	s.mu.Lock()
	if oid, ok := s.subCache[key]; ok {
		s.mu.Unlock()
		return oid, nil
	}
	s.mu.Unlock()

	var projTip model.OID
	if !rootLocal.IsZero() {
		res, err := model.SplitHistory(s.Objects.Lookup(repo), s.Algo, rootLocal, sub)
		if err != nil {
			return "", err
		}
		for _, pc := range res.Commits {
			s.Objects.PutSynthetic(repo, pc.OID(s.Algo), model.CommitType, pc.Encode())
		}
		projTip = res.Head
	}

	var head model.OID
	switch {
	case localTip.IsZero():
		head = projTip
	case projTip.IsZero():
		head = localTip
	case s.descends(repo, projTip, localTip):
		head = projTip
	case s.descends(repo, localTip, projTip):
		head = localTip
	default: // true divergence: the local side keeps the head (stable prefix);
		// the projection-side delta is surfaced as appended weave entries
		// (weaveScopedAppend), so clients still see root-side X changes.
		head = localTip
	}

	s.mu.Lock()
	s.subCache[key] = head
	s.mu.Unlock()
	return head, nil
}

// ancestryWalkLimit bounds one ancestry walk: the commits it visits before
// it gives up. A variable so a test can lower it.
var ancestryWalkLimit = 100000

// reachable walks the commit parents from `from` breadth-first and calls
// visit for every commit outside stop. A commit whose info cannot be read
// ends its branch there.
func (s *Service) reachable(repo string, from model.OID, stop map[model.OID]bool, visit func(model.OID)) {
	if from.IsZero() {
		return
	}
	q := []model.OID{from}
	seen := map[model.OID]bool{}
	for len(q) > 0 {
		oid := q[0]
		q = q[1:]
		if seen[oid] || stop[oid] {
			continue
		}
		seen[oid] = true
		visit(oid)
		ci, err := s.Objects.CommitInfo(repo, oid)
		if err != nil {
			continue
		}
		q = append(q, ci.Parents...)
	}
}

// descends reports whether target is an ancestor of from. Generation numbers
// (git commit-graph semantics) prune the walk: a parent with gen < gen(target)
// cannot lead to target, and gen(from) ≤ gen(target) rules out ancestry
// outright. Pruning uses EXACT generations only — tainted (lower-bound)
// values are ignored so an understated gen can never prune a true ancestor.
// The walk warms the generation memo over the visited ancestry, so repeated
// materializations reuse it (docs/storage/indexing-packing.md §2).
func (s *Service) descends(repo string, from, target model.OID) bool {
	if from.IsZero() || target.IsZero() || from == target {
		return from == target
	}
	gT, okT := s.Objects.Generation(repo, target)
	if okT {
		if gF, okF := s.Objects.Generation(repo, from); okF && gF <= gT {
			return false
		}
	}
	visited := map[model.OID]bool{}
	queue := []model.OID{from}
	for len(queue) > 0 && len(visited) < ancestryWalkLimit {
		oid := queue[0]
		queue = queue[1:]
		if visited[oid] {
			continue
		}
		visited[oid] = true
		ci, err := s.Objects.CommitInfo(repo, oid)
		if err != nil {
			continue
		}
		for _, p := range ci.Parents {
			if p == target {
				return true
			}
			if okT {
				if gP, okP := s.Objects.Generation(repo, p); okP && gP < gT {
					continue // target cannot sit under p
				}
			}
			queue = append(queue, p)
		}
	}
	return false
}

// --- root view: linear weave (docs/design/data-model.md §13) ---

type weaveEntry struct {
	kind  int
	rel   model.AnchorPath
	xtree model.OID // ancestor-scope entries: the commit's tree projected into scope
	oid   model.OID
	when  int64
	ci    *storage.CommitInfo
	deps  int // parents inside the weave set not yet emitted
}

// entryHeap orders ready entries by (committer time, anchor, oid): the
// deterministic interleave key of the weave.
type entryHeap []*weaveEntry

func (h entryHeap) Len() int { return len(h) }
func (h entryHeap) Less(i, j int) bool {
	if h[i].when != h[j].when {
		return h[i].when < h[j].when
	}
	if h[i].rel != h[j].rel {
		return h[i].rel < h[j].rel
	}
	return h[i].oid < h[j].oid
}
func (h entryHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *entryHeap) Push(x any)   { *h = append(*h, x.(*weaveEntry)) }
func (h *entryHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	*h = old[:n-1]
	return e
}

// Tips is one reading of a repository's timelines with their heads: every
// head, base and marker a view reads, in one meta call. A weave takes one
// reading and asks it everything; a caller that resolves many branches — an
// advertisement — hands the same reading to each of them, so what it costs
// is the reading, not the branch count (docs/storage/distribution.md §5).
type Tips struct {
	by    map[model.Timeline]model.TimelineState
	order []model.Timeline
}

// ReadTips takes one reading of a repository's timelines.
func (s *Service) ReadTips(ctx context.Context, repo string) (*Tips, error) {
	all, err := s.Meta.ListTimelineTips(ctx, repo)
	if err != nil {
		return nil, err
	}
	t := &Tips{by: make(map[model.Timeline]model.TimelineState, len(all)), order: make([]model.Timeline, 0, len(all))}
	for _, tip := range all {
		t.by[tip.Timeline] = model.TimelineState{Head: tip.Head, Base: tip.Base}
		t.order = append(t.order, tip.Timeline)
	}
	return t, nil
}

// state answers one timeline's state; ok is false when the repository has
// no such timeline.
func (t *Tips) state(repo string, anchor model.AnchorPath, branch string) (model.TimelineState, bool) {
	st, ok := t.by[model.Timeline{Repo: repo, Anchor: anchor, Name: branch}]
	return st, ok
}

// Head answers one timeline's head — zero when there is no such timeline.
func (t *Tips) Head(repo string, anchor model.AnchorPath, branch string) model.OID {
	st, _ := t.state(repo, anchor, branch)
	return st.Head
}

// Timelines lists what the reading holds, in the store's order: by anchor,
// then name.
func (t *Tips) Timelines() []model.Timeline { return t.order }

// RootTip materializes the root view head: weave over scope "" (docs/design/data-model.md §13).
func (s *Service) RootTip(ctx context.Context, repo, branch string) (model.OID, error) {
	s.Objects.BeginSynthBatch(repo)
	defer s.Objects.EndSynthBatch(repo)
	t, err := s.ReadTips(ctx, repo)
	if err != nil {
		return "", err
	}
	return s.weave(ctx, repo, branch, model.RootAnchor, t)
}

// RootTips is RootTip for every named branch, woven from one reading of the
// timelines. A branch whose view cannot be woven is left out of the answer,
// and the first such failure is the call's error — the answer one branch
// gives an advertisement (gitwire's ResolveRefs). A caller that tolerates a
// missing branch reads the map and lets the error be.
func (s *Service) RootTips(ctx context.Context, repo string, branches []string, t *Tips) (map[string]model.OID, error) {
	s.Objects.BeginSynthBatch(repo)
	defer s.Objects.EndSynthBatch(repo)
	out := make(map[string]model.OID, len(branches))
	var firstErr error
	for _, branch := range branches {
		oid, err := s.weave(ctx, repo, branch, model.RootAnchor, t)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("branch %s: %w", branch, err)
			}
			continue
		}
		out[branch] = oid
	}
	return out, firstErr
}

// weave materializes the view for one scope ("" = root view, X = subtree
// view with descendant activity): a linear, merge-free history folding
//
//   - the root-local chain — recorded full trees for the root view, or its
//     SplitHistory projections into X for a subtree scope (full X-scoped trees);
//   - the scope's own local timeline (full X-scoped trees);
//   - every strictly-below descendant timeline's local commits, grafted into
//     the evolving scope tree at their relative path.
//
// Pure function of the timeline tips (deterministic, cached per tips set);
// synthesized objects persist write-through. Root-local commits whose chain
// was not interleaved are reused verbatim (identity fast path — OID-stable
// root history for repos without subtree activity).
//
// Every head, base and marker it reads comes from the one reading t.
func (s *Service) weave(ctx context.Context, repo, branch string, scope model.AnchorPath, t *Tips) (model.OID, error) {
	state, ok := t.state(repo, model.RootAnchor, branch)
	if !ok {
		return "", nil
	}
	rootLocal := state.Head

	type subSrc struct {
		anchor model.AnchorPath
		head   model.OID
		base   model.OID
	}
	var subs []subSrc
	var keySubs []string
	for _, tl := range t.order {
		if tl.Name != branch || tl.Anchor == model.RootAnchor || IsWovenFamily(tl.Anchor) {
			continue
		}
		if scope != model.RootAnchor && tl.Anchor != scope && !isStrictlyBelow(tl.Anchor, scope) {
			continue
		}
		st, _ := t.state(repo, tl.Anchor, branch)
		if st.Head.IsZero() {
			continue
		}
		subs = append(subs, subSrc{tl.Anchor, st.Head, st.Base})
		keySubs = append(keySubs, string(tl.Anchor)+"@"+string(st.Head))
	}
	sort.Slice(subs, func(i, j int) bool { return subs[i].anchor < subs[j].anchor })
	sort.Strings(keySubs)
	key := rootKey{repo: repo, branch: branch, root: rootLocal, subs: strings.Join(keySubs, ","), scope: scope}
	s.mu.Lock()
	if oid, ok := s.rootCache[key]; ok {
		s.mu.Unlock()
		return oid, nil
	}
	s.mu.Unlock()

	// 1. Collect weave entries. kind: full-scope trees fold directly;
	// graft entries stitch their scoped tree in at a relative path.
	const (
		kindFull  = 0
		kindGraft = 1
	)
	entries := map[model.OID]*weaveEntry{}
	// Which root-local commit each directory entry's timeline forked from.
	type fork struct{ base, oid model.OID }
	var forked []fork
	// Provenance-embedded sources (docs/design/data-model.md §13): every visited input commit
	// records which source commit it folds (banyan-woven-from). After
	// ResetWoven the per-source markers are gone, but the root-local spine
	// carries the weave's own outputs — clients commit on woven tips — so
	// their provenance recovers each source's fold progress and the rebuild
	// skips already-embedded sources instead of re-grafting them (duplicate
	// subjects, churned tips). Collection runs on every visit: the spine
	// walks first, and grafts feed deeper sources (chained adoption — a
	// scoped view's graft output pushed back through its own timeline).
	embedded := map[model.OID]bool{}
	addEntry := func(oid model.OID, kind int, rel model.AnchorPath) {
		if _, dup := entries[oid]; dup {
			return
		}
		ci, err := s.Objects.CommitInfo(repo, oid)
		if err != nil {
			return
		}
		// Skip when the candidate's CHANGE is already folded into the input:
		// either a visited chain claims to fold the candidate itself
		// (embedded[oid]), or the candidate is a weave output of a source
		// that is already embedded — a fold's diff against its parent is
		// exactly its source's change, so it carries nothing new and folding
		// it could only duplicate the subject or regress a newer snapshot.
		// Evaluated BEFORE the collection below so a candidate can never be
		// skipped by its own claim.
		skip := embedded[oid] || (ci.WovenFrom != "" && embedded[ci.WovenFrom])
		// Collect even for skipped candidates: a skipped output still
		// testifies that ITS source is folded (chained adoption), which
		// deeper sources rely on.
		if ci.WovenFrom != "" {
			embedded[ci.WovenFrom] = true
		}
		if skip {
			return
		}
		entries[oid] = &weaveEntry{oid: oid, kind: kind, rel: rel, when: ci.When, ci: ci}
	}
	if scope.IsRoot() {
		_, stop := s.markerStop(repo, branch, scope, model.RootAnchor, rootLocal, t)
		s.reachable(repo, rootLocal, stop, func(oid model.OID) { addEntry(oid, kindFull, "") })
	} else if !rootLocal.IsZero() {
		res, serr := model.SplitHistory(s.Objects.Lookup(repo), s.Algo, rootLocal, scope)
		if serr != nil {
			return "", serr
		}
		for _, pc := range res.Commits {
			s.Objects.PutSynthetic(repo, pc.OID(s.Algo), model.CommitType, pc.Encode())
		}
		for _, pc := range res.Commits {
			addEntry(pc.OID(s.Algo), kindFull, "")
		}
	}
	for _, ss := range subs {
		// Local zone = reachable(head) minus the projection zone at the
		// fork: the timeline was EnsureTimeline'd at the projection tip of
		// the Base root commit. Materialize those projections so the walk
		// can traverse them.
		base := ss.base
		var p0 model.OID
		if !base.IsZero() {
			if res, serr := model.SplitHistory(s.Objects.Lookup(repo), s.Algo, base, ss.anchor); serr == nil {
				for _, pc := range res.Commits {
					s.Objects.PutSynthetic(repo, pc.OID(s.Algo), model.CommitType, pc.Encode())
				}
				p0 = res.Head
			}
		}
		stop := map[model.OID]bool{}
		s.reachable(repo, p0, nil, func(oid model.OID) { stop[oid] = true })
		if _, mstop := s.markerStop(repo, branch, scope, ss.anchor, ss.head, t); mstop != nil {
			mergeStop(stop, mstop)
		}
		kind, rel := kindFull, model.AnchorPath("")
		if ss.anchor != scope {
			kind = kindGraft
			if scope.IsRoot() {
				rel = ss.anchor
			} else {
				rel = model.AnchorPath(strings.TrimPrefix(string(ss.anchor), string(scope)+"/"))
			}
		}
		s.reachable(repo, ss.head, stop, func(oid model.OID) {
			addEntry(oid, kind, rel)
			if !base.IsZero() {
				forked = append(forked, fork{base, oid})
			}
		})
	}

	// Rewrite-space append anchor (docs/design/data-model.md §13): the persisted woven tip.
	// Already-folded sources are excluded by their per-source markers above
	// (source space); prevWoven only anchors the fold OUTPUT so appends stay
	// prefix-stable (arrival order, immune to commit-timestamp ties).
	prevWoven := model.OID("")
	if st, ok := t.state(repo, wovenAnchorFor(scope), branch); ok {
		prevWoven = st.Head
	}

	// 2. Topological bookkeeping within the weave set.
	children := map[model.OID][]model.OID{}
	for _, e := range entries {
		for _, p := range e.ci.Parents {
			if _, ok := entries[p]; ok && p != e.oid {
				children[p] = append(children[p], e.oid)
				e.deps++
			}
		}
	}
	// A directory's entries wait for the root-local commit its timeline
	// forked from: the commit is the root of their projection lineage, and
	// committer time does not know that. A subtree history dated before the
	// root's first commit would otherwise fold first in a rebuild — graft
	// onto the empty tree, and leave the root's commit to answer the view
	// with a tree recorded without it (T228). A base that is not an entry
	// was folded in an earlier batch: nothing left to wait for.
	for _, f := range forked {
		e, isEntry := entries[f.oid]
		_, isBase := entries[f.base]
		if isEntry && isBase && f.base != f.oid {
			children[f.base] = append(children[f.base], f.oid)
			e.deps++
		}
	}
	h := &entryHeap{}
	for _, e := range entries {
		if e.deps == 0 {
			heap.Push(h, e)
		}
	}

	// 3. Fold.
	store := s.Objects.TreeStoreFor(repo)
	empty := model.EmptyTreeOID(s.Algo)
	cur := empty
	prev := model.OID("")
	if !prevWoven.IsZero() {
		if ci, cerr := s.Objects.CommitInfo(repo, prevWoven); cerr == nil {
			cur = ci.Tree
		}
		prev = prevWoven
	}
	wovenAs := map[model.OID]model.OID{}
	last := prevWoven // zero new entries: the view stays at the woven tip
	batchTrees := map[model.OID]bool{}
	unlock := func(oid model.OID) {
		for _, ch := range children[oid] {
			ce := entries[ch]
			ce.deps--
			if ce.deps == 0 {
				heap.Push(h, ce)
			}
		}
	}
	for h.Len() > 0 {
		e := heap.Pop(h).(*weaveEntry)
		_, raw, rerr := s.Objects.Raw(context.Background(), repo, e.oid)
		if rerr != nil {
			unlock(e.oid)
			continue
		}
		c, cerr := model.DecodeCommit(raw)
		if cerr != nil {
			unlock(e.oid)
			continue
		}
		var tree model.OID
		switch e.kind {
		case kindFull:
			tree = e.ci.Tree
			// A prior weave output re-entering through a client chain
			// (clients commit on top of view tips, so their pushed ancestry
			// carries rewrites): already woven — refolding it would rebuild
			// the OID (new parent) and duplicate the subject.
			if !prevWoven.IsZero() && s.descends(repo, prevWoven, e.oid) {
				unlock(e.oid)
				continue
			}
			// An entry that does not continue the woven chain — its parent is
			// not the commit just folded — lands as its change, the way a
			// rebase applies a commit. The entries folded before it in this
			// batch changed the tree, and this entry's own whole tree was
			// recorded without them: a root commit made beside an earlier
			// subtree commit (one receive-pack, or two pushes inside the
			// weave's warm-up window) would otherwise undo that change in
			// the root view, and stay undone (T227). An entry that starts
			// the view keeps its whole tree, and so does a merge: its tree
			// is the resolution of two sides, not a change against one
			// parent.
			if scope.IsRoot() && len(e.ci.Parents) == 1 && !prev.IsZero() && prev != e.ci.Parents[0] {
				// A parent that cannot be read leaves no change to apply:
				// the entry keeps its whole tree, as it always did.
				if pci, perr := s.Objects.CommitInfo(repo, e.ci.Parents[0]); perr == nil {
					folded, ferr := model.FoldChange(store, s.Algo, pci.Tree, cur, e.ci.Tree)
					if ferr != nil {
						return "", ferr
					}
					tree = folded
				}
			}
		default:
			base := cur
			if base.IsZero() {
				base = empty
			}
			grafted, gerr := model.ReplaceSubtree(store, s.Algo, base, e.rel, e.ci.Tree)
			if gerr != nil {
				return "", gerr
			}
			tree = grafted
			// Graft whose resulting tree is already the current state, is
			// recorded somewhere in the woven chain, or was already produced
			// earlier in THIS batch (cross-view rewrites of one change yield
			// identical trees; timestamp ties can order the older copy after
			// the newer, and its ReplaceSubtree would regress content).
			if tree == cur || s.TreeKnown(repo, prevWoven, tree) || batchTrees[tree] {
				unlock(e.oid)
				continue
			}
			batchTrees[tree] = true
		}
		nc := &model.AnchoredCommit{
			TreeOID:   tree,
			Author:    c.Author,
			Committer: c.Committer,
			Message:   c.Message,
		}
		switch e.kind {
		case kindFull:
			// Preserve the entry's own provenance: a spine-embedded weave
			// output must re-fold byte-identically for a post-reset rebuild
			// to reproduce it verbatim (client commits carry none — unchanged).
			nc.WovenFrom = c.WovenFrom
		default:
			// The graft IS the provenance: record the source commit so later
			// folds (rebuilds, other scopes) can recognize it as folded.
			nc.WovenFrom = e.oid
		}
		if !prev.IsZero() {
			nc.Parents = []model.OID{prev}
		}
		oid := nc.OID(s.Algo)
		if e.kind == kindFull && scope.IsRoot() && oid == e.oid {
			wovenAs[e.oid] = e.oid // untouched root-local commit: reuse verbatim
		} else {
			s.Objects.PutSynthetic(repo, oid, model.CommitType, nc.Encode())
			wovenAs[e.oid] = oid
		}
		prev = wovenAs[e.oid]
		last = prev
		cur = tree
		unlock(e.oid)
	}

	if !last.IsZero() && last != prevWoven {
		// Durability before visibility: the woven tip's synthetics must be
		// registered before the head CAS commits them (docs/storage/ha.md registration
		// is the fact; docs/operations/performance.md P0-2 batching flush point). A failed
		// flush fails the read. Returning the tip anyway advertised objects that
		// existed only in this process, and caching it kept every later read
		// on that tip; advancing the markers with it told the next weave those
		// sources were already folded. Nothing moves here until the flush
		// answers: the synthetics wait in the batch, the sources are folded
		// again from the same markers on the next call.
		if err := s.Objects.FlushSynthBatch(repo); err != nil {
			return "", fmt.Errorf("weave %s%s: persist woven objects: %w", repo, scope, err)
		}
		wovenTL := model.Timeline{Repo: repo, Anchor: wovenAnchorFor(scope), Name: branch}
		_ = s.Meta.EnsureTimeline(ctx, wovenTL, prevWoven, model.OID(""))
		if err := s.Meta.CASHead(ctx, wovenTL, prevWoven, last); err != nil {
			_ = err // benign race: the CAS winner stands
		}
	}
	s.advanceMarker(ctx, repo, branch, scope, model.RootAnchor, rootLocal, t)
	for _, ss := range subs {
		s.advanceMarker(ctx, repo, branch, scope, ss.anchor, ss.head, t)
	}
	s.mu.Lock()
	s.rootCache[key] = last
	s.mu.Unlock()
	return last, nil
}

// ResetWoven deletes the whole /.woven family for one branch (docs/gateway/git-compat.md §6a
// force-push rollback). After a timeline is force-moved backward, the
// persisted anchors and per-source markers no longer describe the new
// source chains — and the anti-regress skips they feed (prevWoven prefix,
// TreeKnown, batchTrees) would hold the pre-rollback state in place. Weave
// materialization is a deterministic pure function of the timeline tips, so
// the next materialization rebuilds every scope from scratch: the rewound
// timeline folds its new chain, dropped commits vanish from ancestor views
// (history rebuild), and untouched timelines re-weave byte-identically
// (synthetics reuse source author/committer — no clock input). Sources
// already woven into the root-local spine (clients commit on woven tips, so
// the spine embeds the weave's own grafts) are recognized by their
// banyan-woven-from provenance and skipped — the rebuild recovers each
// source's fold progress from the spine instead of re-grafting it. Markers
// themselves are still erased: keeping them would silently drop un-rewound
// sources whose folded prefix lived in the erased output chain (T44).
func (s *Service) ResetWoven(ctx context.Context, repo, branch string) error {
	if err := s.dropWoven(ctx, repo, branch); err != nil {
		return err
	}
	// Cached views keyed on tips miss naturally (the rewound timeline's head
	// changed every ancestor scope's key), but sibling scopes keep stale
	// entries — deterministic re-weave reproduces them, so dropping is
	// cheap insurance, not correctness.
	s.mu.Lock()
	for k := range s.rootCache {
		if k.repo == repo {
			delete(s.rootCache, k)
		}
	}
	for k := range s.subCache {
		if k.repo == repo {
			delete(s.subCache, k)
		}
	}
	s.dropHeads(func(k headsKey) bool { return k.repo == repo })
	s.mu.Unlock()
	return nil
}

// ForgetBranch is a deletion's reset (T248): the branch's /.woven family
// goes, and the views cached under its name with it — a branch born again
// under that name must not be answered from either. The other branches keep
// their cached views: nothing of theirs ever depended on the deleted one,
// and a rewind's whole-repository drop would only reweave them for nothing.
func (s *Service) ForgetBranch(ctx context.Context, repo, branch string) error {
	if err := s.dropWoven(ctx, repo, branch); err != nil {
		return err
	}
	s.mu.Lock()
	for k := range s.rootCache {
		if k.repo == repo && k.branch == branch {
			delete(s.rootCache, k)
		}
	}
	for k := range s.subCache {
		if k.repo == repo && k.branch == branch {
			delete(s.subCache, k)
		}
	}
	s.dropHeads(func(k headsKey) bool { return k.repo == repo && k.branch == branch })
	s.mu.Unlock()
	return nil
}

// ForgetRootBranch is a root deletion's reset (docs/design/subtree-parity.md
// §2): the branch's timeline goes at every directory too, then ForgetBranch
// drops what is left under the name — the /.woven family and the cached
// views. A directory timeline left behind would be a branch of the
// directory's own from then on, under a name the root has just deleted. The
// directory rows go one CAS each, best-effort: one that lost to a subtree
// push landing in between is logged, and that directory keeps the name.
func (s *Service) ForgetRootBranch(ctx context.Context, repo, branch string) error {
	all, err := s.Meta.ListAllTimelines(ctx, repo)
	if err != nil {
		return err
	}
	for _, tl := range all {
		if tl.Name != branch || tl.Anchor == model.RootAnchor || IsWovenFamily(tl.Anchor) {
			continue
		}
		st, terr := s.Meta.Timeline(ctx, tl)
		if terr != nil {
			continue
		}
		if err := s.Meta.CASHead(ctx, tl, st.Head, model.OID("")); err != nil {
			log.Printf("view %s: /%s deleted at the root, the timeline at %s stays: %v", repo, branch, tl.Anchor, err)
		}
	}
	return s.ForgetBranch(ctx, repo, branch)
}

// dropWoven zeroes every live member of a branch's /.woven family — the
// anchors and the per-source markers. Best-effort per timeline: a CAS
// racing a concurrent materialization is skipped — that scope degrades to
// an incremental fold over a stale anchor until the next reset.
func (s *Service) dropWoven(ctx context.Context, repo, branch string) error {
	all, err := s.Meta.ListAllTimelines(ctx, repo)
	if err != nil {
		return err
	}
	for _, tl := range all {
		if tl.Name != branch || !IsWovenFamily(tl.Anchor) {
			continue
		}
		st, terr := s.Meta.Timeline(ctx, tl)
		if terr != nil || st.Head.IsZero() {
			continue
		}
		if err := s.Meta.CASHead(ctx, tl, st.Head, model.OID("")); err != nil {
			// A lost CAS means a concurrent weave advanced this anchor after
			// we listed it.
			continue
		}
	}
	return nil
}

// dropHeads evicts the projection-head entries gone names and keeps the
// FIFO in step with the map. The caller holds s.mu.
func (s *Service) dropHeads(gone func(headsKey) bool) {
	for k := range s.headsCache {
		if gone(k) {
			delete(s.headsCache, k)
		}
	}
	kept := s.headsFIFO[:0]
	for _, k := range s.headsFIFO {
		if _, ok := s.headsCache[k]; ok {
			kept = append(kept, k)
		}
	}
	s.headsFIFO = kept
}

// markerStop returns the woven-marker head for one contributing source and
// its source-space exclusion set (the marker's ancestry). A zero head means
// "collect all". A marker that is not an ancestor of the current head
// (stale — the timeline was force-moved) is ignored so the source refolds
// from scratch.
func (s *Service) markerStop(repo, branch string, view, src model.AnchorPath, head model.OID, t *Tips) (model.OID, map[model.OID]bool) {
	st, ok := t.state(repo, srcMarker(view, src), branch)
	if !ok || st.Head.IsZero() || !s.descends(repo, head, st.Head) {
		return "", nil
	}
	stop := map[model.OID]bool{}
	walk := []model.OID{st.Head}
	for len(walk) > 0 {
		oid := walk[0]
		walk = walk[1:]
		if stop[oid] {
			continue
		}
		stop[oid] = true
		ci, err := s.Objects.CommitInfo(repo, oid)
		if err != nil {
			continue
		}
		walk = append(walk, ci.Parents...)
	}
	return st.Head, stop
}

// advanceMarker records how far the weave for one view folded along one
// source chain. FF along the source; a lost CAS is a benign race (the winner
// recorded an equally valid head).
func (s *Service) advanceMarker(ctx context.Context, repo, branch string, view, src model.AnchorPath, head model.OID, t *Tips) {
	if head.IsZero() {
		return
	}
	tl := model.Timeline{Repo: repo, Anchor: srcMarker(view, src), Name: branch}
	expected := model.OID("")
	if st, ok := t.state(repo, tl.Anchor, branch); ok {
		expected = st.Head
		if expected == head {
			return
		}
	}
	_ = s.Meta.EnsureTimeline(ctx, tl, expected, model.OID(""))
	_ = s.Meta.CASHead(ctx, tl, expected, head)
}

// mergeStop folds extra exclusions into stop.
func mergeStop(stop map[model.OID]bool, extra map[model.OID]bool) {
	for oid := range extra {
		stop[oid] = true
	}
}

// TreeKnown reports whether any commit in from's ancestry already records
// this tree. Cross-view rewrites of one change carry identical trees, so a
// graft whose tree is known carries nothing new to this view. The reverse
// tree→commits index turns the full-history scan into a candidate lookup +
// generation-pruned ancestry checks (docs/storage/indexing-packing.md §2); warming via Generation
// backfills the index over from's whole ancestry first, so no candidate in
// that ancestry can be missed. Exported for the receive-pack staleness guard.
func (s *Service) TreeKnown(repo string, from, tree model.OID) bool {
	if from.IsZero() || tree.IsZero() {
		return false
	}
	_, _ = s.Objects.Generation(repo, from) // warm: CommitInfo backfill feeds treeCommits
	for _, c := range s.Objects.CommitsWithTree(repo, tree) {
		if c == from || s.descends(repo, from, c) {
			return true
		}
	}
	return false
}

// Descends reports whether target is an ancestor of from (exported for the
// receive-pack staleness guard).
func (s *Service) Descends(repo string, from, target model.OID) bool {
	return s.descends(repo, from, target)
}

// Standing is where a commit sits against what a view shows.
type Standing int

const (
	// Shown: the commit is below one of the shown tips.
	Shown Standing = iota
	// Hidden: the commit is proven below one of the withheld tips and below
	// none of the shown ones.
	Hidden
	// Loose: neither is proven — the commit is below no tip at all (a
	// deleted branch's merge-request history stays readable), is not a
	// stored commit, or lies beyond what the walk could tell.
	Loose
)

// StandingOf places a commit against a view's tips. A caller that refuses
// on Hidden refuses what is proven and nothing else
// (docs/gateway/authorization.md §2c). The walk over the withheld tips does
// not re-enter what the walk over the shown ones found reachable: a
// withheld branch forks from shared history, and that history was walked
// already. It runs only where the first walk ran to its end without the
// commit — only there is the commit proven below no shown tip.
func (s *Service) StandingOf(repo string, shown, withheld []model.OID, target model.OID) Standing {
	if target.IsZero() {
		return Loose
	}
	if _, err := s.Objects.CommitInfo(repo, target); err != nil {
		return Loose // not a stored commit: nothing here judges it
	}
	reachable, found, complete := s.reach(repo, shown, target, nil)
	if found {
		return Shown
	}
	if !complete {
		return Loose
	}
	if _, found, _ := s.reach(repo, withheld, target, reachable); found {
		return Hidden
	}
	return Loose
}

// reach walks the ancestry of tips breadth-first for target, pruned by exact
// generation as descends is, and never enters a commit in known — one the
// caller already showed to be reachable. It answers the commits it visited,
// whether target was reached, and whether the walk ran to its end: false
// when ancestryWalkLimit stopped it or a commit along the way could not be
// read, either of which leaves target's standing open.
func (s *Service) reach(repo string, tips []model.OID, target model.OID, known map[model.OID]bool) (visited map[model.OID]bool, found, complete bool) {
	visited = known
	if visited == nil {
		visited = map[model.OID]bool{}
	}
	complete = true
	gT, exact := s.Objects.Generation(repo, target)
	var queue []model.OID
	admit := func(oid model.OID) bool {
		if oid == target {
			found = true
			return true
		}
		if visited[oid] {
			return false
		}
		if exact {
			if g, ok := s.Objects.Generation(repo, oid); ok && g <= gT {
				return false // only a strict ancestor lies below target's generation
			}
		}
		visited[oid] = true
		queue = append(queue, oid)
		return false
	}
	for _, tip := range tips {
		if !tip.IsZero() && admit(tip) {
			return visited, true, true
		}
	}
	for walked := 0; len(queue) > 0; walked++ {
		if walked >= ancestryWalkLimit {
			return visited, false, false
		}
		oid := queue[0]
		queue = queue[1:]
		ci, err := s.Objects.CommitInfo(repo, oid)
		if err != nil {
			complete = false // an unreadable commit may be the way down to target
			continue
		}
		for _, p := range ci.Parents {
			if admit(p) {
				return visited, true, true
			}
		}
	}
	return visited, false, complete
}

// Rewinds answers whether newHead would rewind the root's branch: the
// advertised tip — the commit every client builds on — is not among the new
// head's ancestors. That is the root's fast-forward test, pure ancestry
// (docs/design/branch-protection.md §4); a directory timeline keeps its
// content guard. An unborn branch, a new head that is not a stored commit
// and the tip itself answer false — the caller has its own refusal for a
// missing object, and no update is a rewind of nothing. A tip that cannot
// be read is an error: the test could not be made, and the caller refuses
// the update rather than let a rewind through untested.
func (s *Service) Rewinds(ctx context.Context, repo, branch string, newHead model.OID) (bool, error) {
	if newHead.IsZero() {
		return false, nil
	}
	tip, err := s.RootTip(ctx, repo, branch)
	if err != nil {
		return false, err
	}
	if tip.IsZero() || newHead == tip {
		return false, nil
	}
	if _, err := s.Objects.CommitInfo(repo, newHead); err != nil {
		return false, nil
	}
	return !s.Descends(repo, newHead, tip), nil
}

// ProjectionTip materializes the projection of the root-local chain into sub
// and returns its head (receive-pack staleness guard input).
func (s *Service) ProjectionTip(repo string, sub model.AnchorPath, rootLocal model.OID) (model.OID, error) {
	if rootLocal.IsZero() {
		return "", nil
	}
	s.Objects.BeginSynthBatch(repo)
	defer s.Objects.EndSynthBatch(repo)
	res, err := model.SplitHistory(s.Objects.Lookup(repo), s.Algo, rootLocal, sub)
	if err != nil {
		return "", err
	}
	for _, pc := range res.Commits {
		s.Objects.PutSynthetic(repo, pc.OID(s.Algo), model.CommitType, pc.Encode())
	}
	return res.Head, nil
}

// headsKey identifies one shared projection-heads derivation: a pure
// function of the root-local tip (content-addressed — a new push is a new
// key, entries never go stale).
type headsKey struct {
	repo   string
	branch string
	root   model.OID
}

// projAnchor is the persisted per-directory projection-head snapshot row:
// /.woven/proj/<dir>, inside the same hidden family as the weave anchors
// (every ListAllTimelines consumer already filters IsWovenFamily, and
// ResetWoven sweeps it with the rest). Base carries the root-local tip the
// derivation answers, making (Base, Head) a pure on-disk cache of HeadsFor's
// output — a cold process re-reads it instead of re-walking the whole
// history (docs/operations/performance.md §3b 发现⑤ ①: the shared walk is
// ~110s at git.git scale, every cold advertisement). A row of this family
// with no head says the history, as of that tip, never had the directory
// (noteAbsent).
func projAnchor(dir string) model.AnchorPath {
	return model.AnchorPath(string(wovenAnchor) + "/proj/" + dir)
}

// snapshotHeads persists one derivation's heads as /.woven/proj rows. Write
// order is load-bearing: the head CAS lands BEFORE the base flip, so a
// crashed write leaves Base≠rootLocal — the reader rejects the row and
// re-derives — never a stale head under a fresh base.
func (s *Service) snapshotHeads(ctx context.Context, repo, branch string, rootLocal model.OID, heads map[string]model.OID) {
	for dir, head := range heads {
		if head.IsZero() {
			continue // nothing there is noteAbsent's row, not a head's
		}
		tl := model.Timeline{Repo: repo, Anchor: projAnchor(dir), Name: branch}
		cur, err := s.Meta.Timeline(ctx, tl)
		if err != nil {
			_ = s.Meta.EnsureTimeline(ctx, tl, head, rootLocal) // atomic first write
			continue
		}
		if cur.Head != head {
			_ = s.Meta.CASHead(ctx, tl, cur.Head, head)
		}
		_ = s.Meta.SetTimelineBase(ctx, tl, rootLocal)
	}
}

// SnapshotHeads returns the persisted per-directory projection heads for
// rootLocal when a row exists for EVERY requested directory — a partial
// snapshot is worthless (the advertisement would omit refs that gitaly
// fsck reads). nil means "not covered": derive. O(dirs) meta reads, no
// history walk, no object materialization.
func (s *Service) SnapshotHeads(ctx context.Context, repo, branch string, rootLocal model.OID, dirs []string) map[string]model.OID {
	t, err := s.ReadTips(ctx, repo)
	if err != nil {
		return nil
	}
	return s.SnapshotHeadsFrom(t, repo, branch, rootLocal, dirs)
}

// SnapshotHeadsFrom is SnapshotHeads read from a reading the caller holds.
// A row with the tip as its base covers its directory whether it names a
// head or not: no head says the branch's history, as of that tip, never had
// the directory (noteAbsent), and that is an answer too.
func (s *Service) SnapshotHeadsFrom(t *Tips, repo, branch string, rootLocal model.OID, dirs []string) map[string]model.OID {
	if rootLocal.IsZero() || len(dirs) == 0 {
		return nil
	}
	out := make(map[string]model.OID, len(dirs))
	for _, d := range dirs {
		st, ok := t.state(repo, projAnchor(d), branch)
		if !ok || st.Base != rootLocal {
			return nil
		}
		out[d] = st.Head
	}
	return out
}

// HeadsFor returns every top-level directory's projected head for the
// root-local tip, derived in ONE shared history walk
// (model.ProjectionHeads) and memoized per tip. The advertisement path uses
// this instead of a SubtreeHead per directory (docs/operations/performance.md
// §3b finding ④: O(dirs × history) with per-directory walks — tens of
// minutes and GBs at git.git scale); the shared walk's reads happen once
// for ALL directories. The advertised OIDs must themselves be fetchable
// (gitaly fsck reads every ref; the GitLab projection-fetch recipe fetches
// refs/banyan/tree/*), so every directory's chain persists as ONE synth
// batch. Directories with local timelines must keep using SubtreeHead —
// the caller filters.
func (s *Service) HeadsFor(repo, branch string, rootLocal model.OID) map[string]model.OID {
	if rootLocal.IsZero() {
		return nil
	}
	key := headsKey{repo: repo, branch: branch, root: rootLocal}
	if m, ok := s.cachedHeads(key); ok {
		return m
	}
	results, err := model.ProjectionHeads(s.Objects.Lookup(repo), s.Algo, rootLocal)
	if err != nil {
		log.Printf("projection heads %s/%s: %v", repo, branch, err)
		return nil
	}
	heads := make(map[string]model.OID, len(results))
	for dir, res := range results {
		if !res.Head.IsZero() {
			heads[dir] = res.Head
		}
	}
	// The snapshot rows and the memo outlive this call, the rows even this
	// process: the chains they name are registered before either is written.
	// nil answers "not covered", the caller advertises no projection this
	// time, and nothing recorded points at an object that is not stored.
	if !s.persistChains(repo, branch, results) {
		return nil
	}
	s.snapshotHeads(context.Background(), repo, branch, rootLocal, heads)
	s.memoHeads(key, heads)
	return heads
}

// persistChains registers every directory's projection chain as one synth
// batch and flushes it before anything names the chains. False when the
// batch did not land.
func (s *Service) persistChains(repo, branch string, chains map[string]*model.SplitResult) bool {
	s.Objects.BeginSynthBatch(repo)
	defer s.Objects.EndSynthBatch(repo)
	for _, res := range chains {
		for _, pc := range res.Commits {
			s.Objects.PutSynthetic(repo, pc.OID(s.Algo), model.CommitType, pc.Encode())
		}
	}
	if err := s.Objects.FlushSynthBatch(repo); err != nil {
		log.Printf("projection heads %s/%s: persist: %v", repo, branch, err)
		return false
	}
	return true
}

// cachedHeads is the memo's entry for one tip.
func (s *Service) cachedHeads(key headsKey) (map[string]model.OID, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.headsCache[key]
	return m, ok
}

// memoHeads keeps one derivation under its tip, FIFO-bounded.
func (s *Service) memoHeads(key headsKey, heads map[string]model.OID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.headsCache[key]; !exists {
		// FIFO-bounded, no whole-map reset: the old ≥16 reset threw away
		// EVERY branch's derivation once a repo crossed it — git.git's 566
		// branches re-derived the full shared walk per branch per
		// advertisement (发现⑤, docs/operations/performance.md §3b).
		// Entries are content-addressed per tip and never stale; eviction
		// only costs a re-derivation on demand.
		if len(s.headsFIFO) >= headsCacheMax {
			old := s.headsFIFO[0]
			s.headsFIFO = s.headsFIFO[1:]
			delete(s.headsCache, old)
		}
		s.headsFIFO = append(s.headsFIFO, key)
	}
	s.headsCache[key] = heads
}

// HeadsForMany is HeadsFor for several branches at once: roots maps each to
// its root-local tip, and the answer holds each branch's heads, with every
// directory in dirs named. The memo and the persisted rows answer the
// branches they cover, and the rest derive from ONE walk over the union of
// their histories, so branches forking from shared history pay for it once
// between them (docs/design/subtree-parity.md §8). A directory in dirs is a
// top-level name or a path deeper in the tree, and is derived for every
// such branch even where its tip does not carry it; where no history of the
// branch ever had it, the entry is zero — and a row records that too, so no
// later process walks for it again. A branch the walk could not derive is
// left out of the answer, and the caller weaves it as it did before the
// rows existed.
func (s *Service) HeadsForMany(ctx context.Context, repo string, roots map[string]model.OID, dirs []string, t *Tips) map[string]map[string]model.OID {
	out := make(map[string]map[string]model.OID, len(roots))
	if len(roots) == 0 || len(dirs) == 0 {
		return out
	}
	branches := make([]string, 0, len(roots))
	for branch := range roots {
		branches = append(branches, branch)
	}
	sort.Strings(branches)
	lookup := s.Objects.Lookup(repo)
	type pending struct {
		branch string
		root   model.OID
	}
	var derive []pending
	var tips []model.OID
	for _, branch := range branches {
		root := roots[branch]
		if root.IsZero() {
			continue
		}
		key := headsKey{repo: repo, branch: branch, root: root}
		if m, ok := s.cachedHeads(key); ok && namesEvery(m, dirs) {
			out[branch] = m
			continue
		}
		if m := s.SnapshotHeadsFrom(t, repo, branch, root, dirs); m != nil {
			out[branch] = m
			continue
		}
		if _, err := model.TopLevelDirs(lookup, root); err != nil {
			continue // no readable commit at the tip: nothing to project
		}
		derive = append(derive, pending{branch, root})
		tips = append(tips, root)
	}
	if len(derive) == 0 {
		return out
	}
	set, err := model.ProjectionHeadsMany(lookup, s.Algo, tips, dirs)
	if err != nil {
		log.Printf("projection heads %s: %v", repo, err)
		return out
	}
	if !s.persistChains(repo, fmt.Sprintf("%d branches", len(derive)), set.Chains) {
		return out
	}
	for _, p := range derive {
		// A map of the branch's own: two branches at one tip read the same
		// derivation, and what is noted for one must not pass for the other.
		heads := make(map[string]model.OID, len(set.Heads[p.root])+len(dirs))
		for dir, h := range set.Heads[p.root] {
			heads[dir] = h
		}
		for _, d := range dirs {
			if _, had := heads[d]; !had {
				heads[d] = ""
				s.noteAbsent(ctx, repo, p.branch, p.root, d)
			}
		}
		s.snapshotHeads(ctx, repo, p.branch, p.root, heads)
		s.memoHeads(headsKey{repo: repo, branch: p.branch, root: p.root}, heads)
		out[p.branch] = heads
	}
	return out
}

// noteAbsent records that no history of the branch, as of root, had a
// directory: a row with the tip as its base and no head. It reads back as
// coverage the way a head does (SnapshotHeadsFrom), so a cold process is
// spared the walk that found nothing. A row of the branch's earlier tip
// gives way; one naming a head for this very tip is left alone — the walk
// and the row disagree then, and that is not this write's to settle.
func (s *Service) noteAbsent(ctx context.Context, repo, branch string, root model.OID, dir string) {
	tl := model.Timeline{Repo: repo, Anchor: projAnchor(dir), Name: branch}
	st, err := s.Meta.Timeline(ctx, tl)
	if errors.Is(err, meta.ErrTimelineUnknown) {
		_ = s.Meta.EnsureTimeline(ctx, tl, model.OID(""), root)
		return
	}
	if err != nil {
		return
	}
	if !st.Head.IsZero() {
		if st.Base == root {
			return
		}
		if err := s.Meta.CASHead(ctx, tl, st.Head, model.OID("")); err != nil {
			return
		}
		_ = s.Meta.EnsureTimeline(ctx, tl, model.OID(""), root)
		return
	}
	_ = s.Meta.SetTimelineBase(ctx, tl, root)
}

// namesEvery reports whether heads has an entry — zero or not — for every
// one of the directories.
func namesEvery(heads map[string]model.OID, dirs []string) bool {
	for _, d := range dirs {
		if _, ok := heads[d]; !ok {
			return false
		}
	}
	return true
}

// headsCacheMax bounds the per-tip shared-walk memo. One entry is a heads
// map (a handful of OIDs) — 512 covers real branch counts (git.git: 566
// refs across ~570 heads/tips) without WholeMap resets.
const headsCacheMax = 512
