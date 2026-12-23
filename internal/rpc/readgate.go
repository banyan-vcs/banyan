package rpc

// The JSON face's read gate (docs/gateway/authorization.md §2). A read that
// takes a repository asks the question the git wire's upload-pack asks —
// CanFetch, at the repository and at its anchor — and a read addressed by a
// ref name or a commit id sees the identity's view of the repository, the
// filter the advertisement applies. Until this gate every /api/v1 read
// answered any authenticated caller: a repository the member ledger kept
// private was open over the API, a directory behind subtree_access was
// readable, and another user's personal branch could be listed and read by
// name. The write gates were always here; reads had the authentication gate
// alone.

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/service"
	"github.com/banyan-vcs/banyan/internal/view"
)

// requireFetch gates a read of what a repository holds — its objects, refs,
// views and merge requests — on fetch permission at (repo, sub), the git
// wire's own question. A viewer of the repository passes; whoever the member
// ledger or a subtree rule keeps out is refused, as on the wire.
func (s *Server) requireFetch(w http.ResponseWriter, r *http.Request, repo, sub string) bool {
	if !s.mayFetch(r, repo, sub) {
		writeErr(w, http.StatusForbidden, "FORBIDDEN", "fetch permission required")
		return false
	}
	return true
}

// mayFetch is requireFetch's question without the answer written.
func (s *Server) mayFetch(r *http.Request, repo, sub string) bool {
	if s.Auth == nil {
		return true
	}
	id := s.Auth.Identify(r)
	return !id.Anonymous() && s.Auth.CanFetch(id, repo, sub)
}

// requireStake gates the repository's own management reads — its rules,
// owner, member table, labels — on having a stake in it: fetch permission,
// or the owner's or an administrator's standing. The owner on the record
// holds the right to protect and no access (docs/design/branch-protection.md
// §6): such an owner may not clone, and still reads and writes these.
func (s *Server) requireStake(w http.ResponseWriter, r *http.Request, repo string) bool {
	if !s.mayStake(r, repo) {
		writeErr(w, http.StatusForbidden, "FORBIDDEN", "fetch permission required")
		return false
	}
	return true
}

// mayStake is requireStake's question without the answer written.
func (s *Server) mayStake(r *http.Request, repo string) bool {
	if s.Auth == nil {
		return true
	}
	id := s.Auth.Identify(r)
	if id.Anonymous() {
		return false
	}
	if ac, ok := s.Auth.(auth.AdminChecker); ok && ac.CanAdmin(id, repo) {
		return true
	}
	if s.mayFetch(r, repo, "") {
		return true
	}
	oc, ok := s.Auth.(auth.OwnerChecker)
	return ok && oc.RepoOwner(id, repo)
}

// stakeRow is what a listing holds of a repository: its name, and the owner
// on its record.
type stakeRow struct {
	ID, Owner string
}

// stakes answers mayStake's question for a listing — which repositories the
// caller has a stake in — without asking the policy once per row: fetch
// permission is asked of the whole list at once (auth.FetchAll: the member
// ledger and the rule plane read once, where a repository at a time costs
// three to six store reads each), and the owner is the listing's own record
// where mayStake asks the policy's owner question. The two differ for an
// owner the policy alone knows of — one ranked owner in the ledger whom an
// inner rule keeps from fetching: such an owner reads the repository's
// management faces by name and does not meet it in a list.
func (s *Server) stakes(r *http.Request, repos []stakeRow) map[string]bool {
	out := make(map[string]bool, len(repos))
	if s.Auth == nil {
		for _, repo := range repos {
			out[repo.ID] = true
		}
		return out
	}
	id := s.Auth.Identify(r)
	if id.Anonymous() {
		return out
	}
	names := make([]string, 0, len(repos))
	for _, repo := range repos {
		names = append(names, repo.ID)
	}
	ac, hasAdmin := s.Auth.(auth.AdminChecker)
	fetch := s.fetchAll(id, names)
	for _, repo := range repos {
		out[repo.ID] = fetch[repo.ID] || (repo.Owner != "" && repo.Owner == id.User) ||
			hasAdmin && ac.CanAdmin(id, repo.ID)
	}
	return out
}

// fetchAll is mayFetch for many repositories at their root anchor, in one
// go where the policy has the bulk form.
func (s *Server) fetchAll(id auth.Identity, repos []string) map[string]bool {
	if fa, ok := s.Auth.(auth.FetchAll); ok {
		return fa.CanFetchAll(id, repos)
	}
	out := make(map[string]bool, len(repos))
	for _, repo := range repos {
		out[repo] = !id.Anonymous() && s.Auth.CanFetch(id, repo, "")
	}
	return out
}

// visibleRefs filters a repository's refs to the identity's view — the
// advertisement's filter (gitwire's visibleRefs), over the JSON face's
// shape: another user's personal branch is dropped, for everyone but that
// user and the administrators.
func (s *Server) visibleRefs(r *http.Request, repo string, refs []service.Ref) []service.Ref {
	if s.Auth == nil || len(refs) == 0 {
		return refs
	}
	asked := make([]auth.Ref, len(refs))
	for i, ref := range refs {
		asked[i] = auth.Ref{Name: ref.Name, OID: string(ref.Head)}
	}
	kept := s.Auth.VisibleRefs(s.Auth.Identify(r), repo, asked)
	out := make([]service.Ref, len(kept))
	for i, ref := range kept {
		out[i] = service.Ref{Name: ref.Name, Head: model.OID(ref.OID)}
	}
	return out
}

// visibleTimelines drops the timelines that follow a ref outside the
// identity's view — another user's personal branch. A directory timeline
// (the weave's own included) is no ref, but it carries the branch's name, so
// it goes with the branch: the listing names neither the branch nor its tip.
func (s *Server) visibleTimelines(r *http.Request, repo string, timelines []service.TimelineSummary) []service.TimelineSummary {
	if s.Auth == nil || len(timelines) == 0 {
		return timelines
	}
	refs := make([]auth.Ref, len(timelines))
	for i, tl := range timelines {
		name := tl.Ref
		if name == "" {
			name = "refs/heads/" + tl.Name
		}
		refs[i] = auth.Ref{Name: name}
	}
	kept := s.Auth.VisibleRefs(s.Auth.Identify(r), repo, refs)
	if len(kept) == len(refs) {
		return timelines
	}
	shown := make(map[string]bool, len(kept))
	for _, ref := range kept {
		shown[ref.Name] = true
	}
	out := make([]service.TimelineSummary, 0, len(timelines))
	for i, tl := range timelines {
		if shown[refs[i].Name] {
			out = append(out, tl)
		}
	}
	return out
}

// refName is the ref a revision names, with its ancestry tail taken off —
// the resolver reads "alice/wip~1" as the ref alice/wip and one step back.
func refName(rev string) string {
	if i := strings.IndexAny(rev, "^~"); i >= 0 {
		return rev[:i]
	}
	return rev
}

// hiddenRev reports whether a revision names a ref the identity's view
// drops. A bare name may be a branch's or a tag's; either way the filter
// decides on the name — and an open merge request overrides it for the two
// branches it stands on (openedBranches).
func (s *Server) hiddenRev(r *http.Request, repo, rev string) bool {
	if s.Auth == nil || rev == "" {
		return false
	}
	name := refName(rev)
	if name == "" || name == "HEAD" {
		return false
	}
	candidates := []service.Ref{{Name: "refs/heads/" + name}, {Name: "refs/tags/" + name}}
	if strings.HasPrefix(name, "refs/") {
		candidates = []service.Ref{{Name: name}}
	}
	if len(s.visibleRefs(r, repo, candidates)) == len(candidates) {
		return false
	}
	branch := strings.TrimPrefix(candidates[0].Name, "refs/heads/")
	opened := s.openedBranches(r.Context(), repo)
	return !opened[branch]
}

// openedBranches names the branches an open merge request stands on, its
// source and its target. The request is every fetcher's to read, and its
// page reads both sides — the diff and the commits, by name and by id — so
// for as long as it is open those two branches are published, whatever the
// policy hides of them. The listings keep to the policy's view: hiding a
// personal branch is to keep one user's working branches out of everyone
// else's ref list, which an open request does not change. A store that
// cannot answer publishes nothing.
func (s *Server) openedBranches(ctx context.Context, repo string) map[string]bool {
	mrs, err := s.Svc.ListMergeRequests(ctx, repo, meta.MergeRequestStateOpen)
	if err != nil {
		return nil
	}
	opened := make(map[string]bool, 2*len(mrs))
	for _, mr := range mrs {
		opened[mr.Source] = true
		opened[mr.Target] = true
	}
	return opened
}

// requireVisibleRev refuses, as not there, a read addressed to a ref the
// identity cannot see — the wire's "not our ref", in an envelope. ok is
// false when the answer was written.
func (s *Server) requireVisibleRev(w http.ResponseWriter, r *http.Request, repo, rev string) bool {
	if s.hiddenRev(r, repo, rev) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "not our ref: "+refName(rev))
		return false
	}
	return true
}

// looksLikeOID says whether a revision is spelled as an object id.
func looksLikeOID(rev string) bool {
	if len(rev) != 40 && len(rev) != 64 {
		return false
	}
	for i := 0; i < len(rev); i++ {
		c := rev[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// A read by commit id needs every branch's tips — the advertised one and
// the timeline's own head — and reading them costs two store queries per
// branch. They are kept for a while per repository, for one thing alone:
// to settle a commit they show. A commit below a shown tip in that reading
// is below it now too — a branch only grows, and a rewrite that drops the
// commit took away what had been public until then. Anything else, proven
// hidden or below no tip, is judged again against tips read now, at most
// once per tipsFresh per repository: a withheld branch may have taken a
// commit in since the reading, and that commit must not pass on the older
// one. The handlers that move a ref over the API drop the entry outright; a
// push over the git wire is seen within tipsFresh, and a branch created
// over it is in the reading within tipsTTL. The two windows are variables
// so that a test can tune them.
var (
	tipsTTL   = 30 * time.Second
	tipsFresh = time.Second
)

const tipsCacheMax = 512 // repositories; past it the map starts over

// tipsCache remembers repositories' root tips.
type tipsCache struct {
	mu    sync.Mutex
	repos map[string]*tipsEntry
}

type tipsEntry struct {
	tips []refTip
	read time.Time
}

// refTip is one root ref with the commits it holds out, an annotated tag
// peeled to the commit it names. raw is the head of the ref's own
// timeline, advertised the tip the ref lists as (the woven view); the two
// are equal where nothing was folded.
type refTip struct {
	name       string
	raw        model.OID
	advertised model.OID
}

// drop forgets a repository's tips: the next read by commit id reads them
// again.
func (c *tipsCache) drop(repo string) {
	c.mu.Lock()
	delete(c.repos, repo)
	c.mu.Unlock()
}

// rootTips answers a repository's root tips, reading them when the last
// reading is older than window. An entry is never written to once it is in
// the map, so its fields are read without the lock.
func (s *Server) rootTips(ctx context.Context, repo string, window time.Duration) ([]refTip, error) {
	s.tips.mu.Lock()
	if entry := s.tips.repos[repo]; entry != nil && time.Since(entry.read) < window {
		s.tips.mu.Unlock()
		return entry.tips, nil
	}
	s.tips.mu.Unlock()

	// One reading of the timelines names every branch with its stored head;
	// the views are woven from that same reading.
	reading, err := s.Views.ReadTips(ctx, repo)
	if err != nil {
		return nil, err
	}
	var roots []model.Timeline
	var branches []string
	for _, tl := range reading.Timelines() {
		if tl.Anchor != model.RootAnchor || reading.Head(repo, tl.Anchor, tl.Name).IsZero() {
			continue
		}
		roots = append(roots, tl)
		if !strings.HasPrefix(tl.Name, "refs/") {
			branches = append(branches, tl.Name)
		}
	}
	woven, _ := s.Views.RootTips(ctx, repo, branches, reading) // a branch whose view fails is left out
	tips := make([]refTip, 0, len(roots))
	for _, tl := range roots {
		tip := refTip{name: tl.RefName(), raw: s.tipCommit(ctx, repo, reading.Head(repo, tl.Anchor, tl.Name))}
		if strings.HasPrefix(tl.Name, "refs/") {
			tip.name = tl.Name // tags, notes, custom: stored under the full ref name
		} else if advertised := woven[tl.Name]; !advertised.IsZero() {
			tip.advertised = s.tipCommit(ctx, repo, advertised)
		}
		if tip.advertised.IsZero() {
			tip.advertised = tip.raw // nothing folded, or the view could not be read
		}
		tips = append(tips, tip)
	}

	s.tips.mu.Lock()
	if s.tips.repos == nil || len(s.tips.repos) >= tipsCacheMax {
		s.tips.repos = map[string]*tipsEntry{}
	}
	s.tips.repos[repo] = &tipsEntry{tips: tips, read: time.Now()}
	s.tips.mu.Unlock()
	return tips, nil
}

// viewTips splits the repository's root tips into the ones the identity's
// view shows and the ones it withholds, an open merge request's two branches
// among the shown (openedBranches). A branch holds out two, its advertised
// tip and the head of its own timeline: the timelines listing names the
// second, a landed merge request's merge commit sits below it, and a
// request's diff is read from it.
func (s *Server) viewTips(r *http.Request, repo string, window time.Duration) (shown, withheld []model.OID, err error) {
	tips, err := s.rootTips(r.Context(), repo, window)
	if err != nil {
		return nil, nil, err
	}
	refs := make([]service.Ref, len(tips))
	for i, tip := range tips {
		refs[i] = service.Ref{Name: tip.name}
	}
	inView := make(map[string]bool, len(refs))
	for _, ref := range s.visibleRefs(r, repo, refs) {
		inView[ref.Name] = true
	}
	// A branch the policy withholds is published while a request stands on it.
	var opened map[string]bool
	if len(inView) < len(refs) {
		opened = s.openedBranches(r.Context(), repo)
	}
	for _, tip := range tips {
		if opened[strings.TrimPrefix(tip.name, "refs/heads/")] {
			inView[tip.name] = true
		}
	}
	for _, tip := range tips {
		for _, head := range []model.OID{tip.raw, tip.advertised} {
			if head.IsZero() {
				continue
			}
			if inView[tip.name] {
				shown = append(shown, head)
			} else {
				withheld = append(withheld, head)
			}
		}
	}
	return shown, withheld, nil
}

// requireVisibleCommit refuses, as not there, a commit id proven to sit
// outside the identity's reach: below a ref its view withholds and below
// none of the ones it shows. The proof is the view engine's (StandingOf);
// what it cannot prove hidden is read as before. A repository that withholds
// nothing from this identity, and an administrator, skip the walk: where
// nothing is hidden, every commit is within view. It speaks for commits
// alone: a blob or a tree named by id is read through the object endpoints,
// which ask fetch permission alone (docs/gateway/authorization.md §2c).
func (s *Server) requireVisibleCommit(w http.ResponseWriter, r *http.Request, repo string, oid model.OID) bool {
	if s.Auth == nil || oid.IsZero() {
		return true
	}
	id := s.Auth.Identify(r)
	if ac, ok := s.Auth.(auth.AdminChecker); ok && ac.CanAdmin(id, repo) {
		return true
	}
	standing := func(window time.Duration) (view.Standing, error) {
		shown, withheld, err := s.viewTips(r, repo, window)
		if err != nil {
			return view.Loose, err
		}
		if len(withheld) == 0 {
			return view.Shown, nil
		}
		return s.Views.StandingOf(repo, shown, withheld, oid), nil
	}
	first, err := standing(tipsTTL)
	if err != nil {
		writeServiceErr(w, err)
		return false
	}
	if first != view.Shown {
		last, err := standing(tipsFresh)
		if err != nil {
			writeServiceErr(w, err)
			return false
		}
		if last == view.Hidden {
			writeErr(w, http.StatusNotFound, "NOT_FOUND", "not our ref: "+string(oid))
			return false
		}
	}
	return true
}

// tipCommit is the commit a ref's head reaches: the head itself, or the
// object an annotated tag names — one level, as the service's own revision
// resolution peels it. Zero when the head is no stored object.
func (s *Server) tipCommit(ctx context.Context, repo string, head model.OID) model.OID {
	typ, raw, err := s.Objects.Raw(ctx, repo, head)
	if err != nil {
		return ""
	}
	if typ != model.TagType {
		return head
	}
	tag, err := model.DecodeTag(raw)
	if err != nil || tag.Object.IsZero() {
		return ""
	}
	return tag.Object
}
