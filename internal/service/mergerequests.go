// mergerequests.go — the merge-request lifecycle and the server-side branch merge it
// rides (docs/design/merge-requests.md). The merge recipe is the gitaly
// layer's applyMerge, service-flavored: raw timeline heads as parents
// (client expectations arrive advertised; the CAS and the parents use the
// raw head), merge.Trees over the object plane's merge store, a
// two-parent root-anchor AnchoredCommit (author = the merge request's author,
// committer = the merger), FlushSynthBatch as the durability gate, then the
// target-timeline CAS. Concurrency is the reserve-land-finalize order: the
// optimistic TransitionMergeRequest(open→merged) reservation is exclusive, a failed
// merge rolls the merge request back to open, and the landing CAS is the last referee
// (a target that moved under us rolls back too — the retry re-derives the
// same content-addressed merge).
package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/banyan-vcs/banyan/internal/merge"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// mergeRequestWalkCap bounds the ancestor walks (merge base + reachability): an merge request
// between two tips of a huge repo walks at most this many commits a side.
const mergeRequestWalkCap = 50_000

// ErrBranchMissing names a branch that has no root-anchor timeline.
var ErrBranchMissing = errors.New("branch not found")

// mergeRequestIdentity renders one acting user as a git signature (GitLab's
// noreply shape: the local part is the username, the domain is ours).
func mergeRequestIdentity(user string, when time.Time) model.Identity {
	return model.Identity{Name: user, Email: user + "@banyan.users", When: when}
}

// branchHead answers a branch's raw timeline head at an anchor — the merge
// parent and CAS base, mirroring the gitaly merge surface. At a directory, a
// branch without a timeline of its own there is read at its view
// (docs/design/subtree-parity.md §4): the projection of its root history
// into the directory, the head a first push would build on.
func (s *Service) branchHead(ctx context.Context, repo string, anchor model.AnchorPath, branch string) (model.OID, error) {
	if !validMergeRequestBranch(branch) {
		return "", invalid("branch name %q invalid", branch)
	}
	st, err := s.Meta.Timeline(ctx, model.Timeline{Repo: repo, Anchor: anchor, Name: branch})
	if err != nil {
		if anchor != model.RootAnchor && errors.Is(err, meta.ErrTimelineUnknown) {
			head, _, verr := s.Views.SubtreeHead(ctx, repo, anchor, branch)
			if verr != nil {
				return "", verr
			}
			if !head.IsZero() {
				return head, nil
			}
		}
		// An unknown timeline reads as a missing branch (the store carries no
		// separate sentinel; the context keeps the underlying error).
		return "", fmt.Errorf("%w: %s: %v", ErrBranchMissing, branch, err)
	}
	if st.Head.IsZero() {
		return "", fmt.Errorf("%w: %s", ErrBranchMissing, branch)
	}
	return st.Head, nil
}

// anchorOf is the anchor a merge request's branches are read at: its own,
// or the root's for a record from before the column.
func anchorOf(m meta.MergeRequestInfo) model.AnchorPath {
	if m.Anchor == "" || m.Anchor == "/" {
		return model.RootAnchor
	}
	ap, err := model.ParseAnchorPath(m.Anchor)
	if err != nil {
		return model.RootAnchor
	}
	return ap
}

// validMergeRequestBranch is git's check-ref-format subset (the gitaly layer keeps
// its own copy; the service one covers the JSON merge request surface).
func validMergeRequestBranch(name string) bool {
	if name == "" || name == "HEAD" || strings.HasPrefix(name, "-") || strings.HasPrefix(name, ".") {
		return false
	}
	if strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".lock") || strings.HasSuffix(name, ".") {
		return false
	}
	for _, bad := range []string{"..", "//", "@{", `\`, "~", "^", ":", "?", "[", "*"} {
		if strings.Contains(name, bad) {
			return false
		}
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" {
			return false
		}
	}
	return true
}

// mergeBaseOf answers the first common ancestor of two commits in a
// topological walk — the single-base approximation the merge engine's
// contract already is (merge.Trees takes one base; git's recursive virtual
// base is out of scope, documented in docs/design/merge-requests.md).
func (s *Service) mergeBaseOf(ctx context.Context, repo string, a, b model.OID) (model.OID, error) {
	ancestors := map[model.OID]bool{}
	if err := s.walkAncestors(repo, a, func(oid model.OID) bool {
		ancestors[oid] = true
		return len(ancestors) < mergeRequestWalkCap
	}); err != nil {
		return "", err
	}
	var base model.OID
	if err := s.walkAncestors(repo, b, func(oid model.OID) bool {
		if ancestors[oid] {
			base = oid
			return false
		}
		return true
	}); err != nil {
		return "", err
	}
	return base, nil
}

// walkAncestors visits a commit's ancestry breadth-first (parents after
// children); keep=false stops the walk. Missing commits end their path —
// partial history serves the merge-base approximation fine.
func (s *Service) walkAncestors(repo string, from model.OID, keep func(model.OID) bool) error {
	seen := map[model.OID]bool{}
	queue := []model.OID{from}
	for len(queue) > 0 && len(seen) < mergeRequestWalkCap {
		oid := queue[0]
		queue = queue[1:]
		if seen[oid] {
			continue
		}
		seen[oid] = true
		if !keep(oid) {
			return nil
		}
		ci, err := s.Objects.CommitInfo(repo, oid)
		if err != nil {
			continue
		}
		queue = append(queue, ci.Parents...)
	}
	return nil
}

// MergeOutcome is one landed (or previewed) merge.
type MergeOutcome struct {
	Commit    model.OID // the two-parent merge commit (zero in a preview)
	Base      model.OID // the merge base used (zero = unrelated histories)
	Conflicts []string  // repo-relative paths, non-empty = not mergeable
	ours      model.OID // target head merged against (first parent and CAS base)
}

// mergeRequestMerge runs the shared 3-way body: resolve tips, compute the base,
// merge the trees, and — when land is set — assemble and persist the
// two-parent commit. The trees of a conflicted merge are content-addressed
// orphans; nothing references them, nothing leaks. Both branches are read at
// the anchor; the tips' trees are what the merge works on, a directory's for
// a subtree just as the root's for the repository.
func (s *Service) mergeRequestMerge(ctx context.Context, repo string, anchor model.AnchorPath, sourceBranch, targetBranch string, author, committer model.Identity, message string, land bool) (*MergeOutcome, error) {
	if _, err := s.Meta.GetRepo(ctx, repo); err != nil {
		return nil, err
	}
	theirs, err := s.branchHead(ctx, repo, anchor, sourceBranch)
	if err != nil {
		return nil, err
	}
	ours, err := s.branchHead(ctx, repo, anchor, targetBranch)
	if err != nil {
		return nil, err
	}
	base, err := s.mergeBaseOf(ctx, repo, ours, theirs)
	if err != nil {
		return nil, err
	}
	var baseTree model.OID
	if !base.IsZero() {
		bi, err := s.Objects.CommitInfo(repo, base)
		if err != nil {
			return nil, invalid("merge base %s unreadable: %v", base, err)
		}
		baseTree = bi.Tree
	}
	oursInfo, err := s.Objects.CommitInfo(repo, ours)
	if err != nil {
		return nil, invalid("target tip %s unreadable: %v", ours, err)
	}
	theirsInfo, err := s.Objects.CommitInfo(repo, theirs)
	if err != nil {
		return nil, invalid("source tip %s unreadable: %v", theirs, err)
	}

	s.Objects.BeginSynthBatch(repo)
	defer s.Objects.EndSynthBatch(repo)

	store := s.Objects.MergeStoreFor(repo)
	treeOID, conflicts, err := merge.Trees(store, s.Algo, baseTree, oursInfo.Tree, theirsInfo.Tree, "", merge.Options{
		OursLabel:   targetBranch,
		TheirsLabel: sourceBranch,
	})
	if err != nil {
		return nil, fmt.Errorf("merge: %v", err)
	}
	out := &MergeOutcome{Base: base, Conflicts: conflicts, ours: ours}
	if len(conflicts) > 0 || !land {
		return out, nil
	}

	msg := message
	if msg != "" && !strings.HasSuffix(msg, "\n") {
		msg += "\n"
	}
	// The merge commit is encoded as every commit on the timeline is: the
	// merged tree as the root tree — a directory's for a subtree — and no
	// anchor header; its two parents are the raw heads of the two timelines.
	commit := &model.AnchoredCommit{
		Anchor:    model.RootAnchor,
		TreeOID:   treeOID,
		Parents:   []model.OID{ours, theirs},
		Author:    author,
		Committer: committer,
		Message:   msg,
	}
	commitOID := commit.OID(s.Algo)
	s.Objects.PutSynthetic(repo, commitOID, model.CommitType, commit.Encode())
	if err := s.Objects.FlushSynthBatch(repo); err != nil {
		// Durability before any ref CAS: a head pointing at objects only
		// this process knows would strand every other reader.
		return nil, fmt.Errorf("persisting merge objects: %v", err)
	}
	out.Commit = commitOID
	return out, nil
}

// PreviewMerge answers mergeability live: the merge base and the conflicted
// paths, without landing anything.
func (s *Service) PreviewMerge(ctx context.Context, repo, sourceBranch, targetBranch string) (*MergeOutcome, error) {
	return s.PreviewMergeAt(ctx, repo, model.RootAnchor, sourceBranch, targetBranch)
}

// PreviewMergeAt is PreviewMerge with both branches read at an anchor.
func (s *Service) PreviewMergeAt(ctx context.Context, repo string, anchor model.AnchorPath, sourceBranch, targetBranch string) (*MergeOutcome, error) {
	return s.mergeRequestMerge(ctx, repo, anchor, sourceBranch, targetBranch, model.Identity{}, model.Identity{}, "", false)
}

// MergeBranches lands the merge: source into target as a two-parent commit
// on the target's raw timeline, at the root anchor.
func (s *Service) MergeBranches(ctx context.Context, repo, sourceBranch, targetBranch, authorUser, mergerUser, message string) (*MergeOutcome, error) {
	return s.mergeAt(ctx, repo, model.RootAnchor, sourceBranch, targetBranch, authorUser, mergerUser, message)
}

// mergeAt lands the merge at an anchor. The CAS base is the target head the
// merge was COMPUTED against (out.ours): a target that moved concurrently
// fails with meta.ErrNonFastForward and the caller refetches and retries —
// re-reading here would bless a merge commit whose first parent is no
// longer the branch head, silently dropping the concurrent push. A
// directory timeline that does not stand yet is anchored first, on the view
// the merge was built from, the way a first push lands
// (docs/design/subtree-parity.md §4).
func (s *Service) mergeAt(ctx context.Context, repo string, anchor model.AnchorPath, sourceBranch, targetBranch, authorUser, mergerUser, message string) (*MergeOutcome, error) {
	if message == "" {
		message = fmt.Sprintf("Merge branch '%s' into %s", sourceBranch, targetBranch)
	}
	now := time.Now()
	out, err := s.mergeRequestMerge(ctx, repo, anchor, sourceBranch, targetBranch, mergeRequestIdentity(authorUser, now), mergeRequestIdentity(mergerUser, now), message, true)
	if err != nil {
		return out, err
	}
	if len(out.Conflicts) > 0 {
		// Asked to merge, could not: the conflicts are the failure.
		return out, &ErrMergeRequestNotMergeable{Reason: "conflicts", Conflicts: out.Conflicts}
	}

	tl := model.Timeline{Repo: repo, Anchor: anchor, Name: targetBranch}
	if _, terr := s.Meta.Timeline(ctx, tl); terr != nil && anchor != model.RootAnchor && errors.Is(terr, meta.ErrTimelineUnknown) {
		_, rootLocal, _ := s.Views.SubtreeHead(ctx, repo, anchor, targetBranch)
		if err := s.Meta.EnsureTimeline(ctx, tl, out.ours, rootLocal); err != nil {
			return out, err
		}
	}
	// The landing CAS: expected = the head the merge was built on. A
	// concurrent writer fails closed (ErrNonFastForward) instead of being
	// orphaned by a commit that does not carry it.
	if err := s.Meta.CASHead(ctx, tl, out.ours, out.Commit); err != nil {
		return out, err
	}
	// A merge commit carries the old head as its first parent — a forward
	// move; no woven reset (the gitaly casRef discipline).
	return out, nil
}

// --- the merge request lifecycle ---

// OpenMergeRequest validates both branches and records the request. The IID is
// allocated per repo and never reused. Both branches are read at sub's
// anchor — a subtree's merge request (docs/design/subtree-parity.md §4).
func (s *Service) OpenMergeRequest(ctx context.Context, repo, sub, sourceBranch, targetBranch, title, description, author string) (meta.MergeRequestInfo, error) {
	if title == "" {
		return meta.MergeRequestInfo{}, invalid("title required")
	}
	if author == "" {
		return meta.MergeRequestInfo{}, invalid("author required")
	}
	anchor, err := parseSub(sub)
	if err != nil {
		return meta.MergeRequestInfo{}, err
	}
	srcHead, err := s.branchHead(ctx, repo, anchor, sourceBranch)
	if err != nil {
		return meta.MergeRequestInfo{}, err
	}
	if _, err := s.branchHead(ctx, repo, anchor, targetBranch); err != nil {
		return meta.MergeRequestInfo{}, err
	}
	st, ok := s.Meta.(meta.MergeRequestStore)
	if !ok {
		return meta.MergeRequestInfo{}, invalid("this deployment owns no merge-request store")
	}
	now := time.Now().Unix()
	return st.CreateMergeRequest(ctx, meta.MergeRequestInfo{
		Repo: repo, Title: title, Description: description,
		Source: sourceBranch, Target: targetBranch, Anchor: string(anchor),
		State: meta.MergeRequestStateOpen, Author: author, SourceHead: string(srcHead),
		CreatedAt: now, UpdatedAt: now,
	})
}

// ListMergeRequests answers the repo's merge requests (state "" = all), newest
// first — every anchor's.
func (s *Service) ListMergeRequests(ctx context.Context, repo, state string) ([]meta.MergeRequestInfo, error) {
	st, ok := s.Meta.(meta.MergeRequestStore)
	if !ok {
		return nil, invalid("this deployment owns no merge-request store")
	}
	return st.ListMergeRequests(ctx, repo, state)
}

// ListMergeRequestsAt answers the merge requests of one anchor: a path is
// that directory's, "/" the root repository's, and "" every anchor's — the
// record's anchor says which (a record from before the column reads as the
// root's).
func (s *Service) ListMergeRequestsAt(ctx context.Context, repo, sub, state string) ([]meta.MergeRequestInfo, error) {
	all, err := s.ListMergeRequests(ctx, repo, state)
	if err != nil {
		return nil, err
	}
	if sub == "" {
		return all, nil
	}
	anchor, err := parseSub(sub)
	if err != nil {
		return nil, err
	}
	out := make([]meta.MergeRequestInfo, 0, len(all))
	for _, m := range all {
		if anchorOf(m) == anchor {
			out = append(out, m)
		}
	}
	return out, nil
}

// MergeRequestTarget answers one merge request's target branch and the anchor
// it is read at (the merge gate's rule lookup).
func (s *Service) MergeRequestTarget(ctx context.Context, repo string, iid int64) (string, model.AnchorPath, error) {
	st, ok := s.Meta.(meta.MergeRequestStore)
	if !ok {
		return "", "", invalid("this deployment owns no merge-request store")
	}
	mergeRequest, err := st.MergeRequestByIID(ctx, repo, iid)
	if err != nil {
		return "", "", err
	}
	return mergeRequest.Target, anchorOf(mergeRequest), nil
}

// MergeRequestView is the detail wire shape: the stored record plus everything the
// UI decides on, computed live.
type MergeRequestView struct {
	meta.MergeRequestInfo
	SourceTip         model.OID `json:"source_tip"`
	Mergeable         bool      `json:"mergeable"`
	Conflicts         []string  `json:"conflicts,omitempty"`
	MergeBase         model.OID `json:"merge_base"`
	Approvals         []string  `json:"approvals"`
	RequiredApprovals int       `json:"required_approvals"`
	RuleLevel         string    `json:"rule_level,omitempty"` // "" | protected | merge-request-only
	// The target's three settings beside the label
	// (docs/design/branch-protection.md §8): what the rule lets through.
	RuleDirectPush string   `json:"rule_direct_push,omitempty"` // none | owner | developer
	RuleDelete     string   `json:"rule_delete,omitempty"`      // none | owner | developer
	RuleForcePush  bool     `json:"rule_force_push,omitempty"`
	Blocking       []string `json:"blocking,omitempty"` // reviewers whose latest verdict is request-changes
}

// MergeRequestDetail answers one merge request with live mergeability and the approvals
// standing (missing branches — a deleted source after merge — answer
// unmergeable rather than erroring: the record is the shareable truth).
func (s *Service) MergeRequestDetail(ctx context.Context, repo string, iid int64) (MergeRequestView, error) {
	st, ok := s.Meta.(meta.MergeRequestStore)
	if !ok {
		return MergeRequestView{}, invalid("this deployment owns no merge-request store")
	}
	mergeRequest, err := st.MergeRequestByIID(ctx, repo, iid)
	if err != nil {
		return MergeRequestView{}, err
	}
	anchor := anchorOf(mergeRequest)
	view := MergeRequestView{MergeRequestInfo: mergeRequest, Approvals: []string{}}
	// Approvals are part of the record — merged and closed requests keep them.
	if view.Approvals, err = st.ListApprovals(ctx, repo, iid); err != nil {
		return MergeRequestView{}, err
	}
	// The target's rule is read at the request's anchor: the root's rule for
	// a root branch does not reach a directory's merge request by name
	// (docs/design/subtree-parity.md §4).
	if rs, ok := s.Meta.(meta.BranchRuleStore); ok {
		if rule, has, rerr := rs.BranchRuleOf(ctx, repo, anchor, mergeRequest.Target); rerr == nil && has {
			view.RuleLevel = rule.Level
			view.RuleDirectPush = rule.DirectPush
			view.RuleDelete = rule.Delete
			view.RuleForcePush = rule.ForcePush
			view.RequiredApprovals = rule.Approvals
		}
	}
	if view.State != meta.MergeRequestStateOpen {
		return view, nil // merged/closed: the stored record is the answer
	}
	// The request-changes lock rides the detail (the merge box's red strip).
	if cs, ok := s.Meta.(meta.MergeRequestCommentStore); ok {
		if blocking, berr := s.mergeRequestBlocking(ctx, cs, repo, iid, mergeRequest.Author); berr == nil {
			view.Blocking = blocking
		}
	}
	if view.SourceTip, err = s.branchHead(ctx, repo, anchor, mergeRequest.Source); err == nil {
		if pv, perr := s.PreviewMergeAt(ctx, repo, anchor, mergeRequest.Source, mergeRequest.Target); perr == nil {
			view.Mergeable = len(pv.Conflicts) == 0
			view.Conflicts = pv.Conflicts
			view.MergeBase = pv.Base
		}
	}
	return view, nil
}

// ApproveMergeRequest records one approval; the author's own approval is refused —
// the required count is other people by construction.
func (s *Service) ApproveMergeRequest(ctx context.Context, repo string, iid int64, user string, at int64) error {
	st, ok := s.Meta.(meta.MergeRequestStore)
	if !ok {
		return invalid("this deployment owns no merge-request store")
	}
	mergeRequest, err := st.MergeRequestByIID(ctx, repo, iid)
	if err != nil {
		return err
	}
	if mergeRequest.State != meta.MergeRequestStateOpen {
		return invalid("merge request !%d is %s", iid, mergeRequest.State)
	}
	if mergeRequest.Author == user {
		return invalid("the merge request author cannot approve it")
	}
	return st.AddApproval(ctx, repo, iid, user, at)
}

// UnapproveMergeRequest drops one approval (idempotent).
func (s *Service) UnapproveMergeRequest(ctx context.Context, repo string, iid int64, user string) error {
	if st, ok := s.Meta.(meta.MergeRequestStore); ok {
		return st.RemoveApproval(ctx, repo, iid, user)
	}
	return invalid("this deployment owns no merge-request store")
}

// CloseMergeRequest / ReopenMergeRequest move the state without touching refs.
func (s *Service) CloseMergeRequest(ctx context.Context, repo string, iid int64, at int64) (meta.MergeRequestInfo, error) {
	return s.transitionMergeRequest(ctx, repo, iid, meta.MergeRequestStateOpen, meta.MergeRequestStateClosed, at)
}

func (s *Service) ReopenMergeRequest(ctx context.Context, repo string, iid int64, at int64) (meta.MergeRequestInfo, error) {
	return s.transitionMergeRequest(ctx, repo, iid, meta.MergeRequestStateClosed, meta.MergeRequestStateOpen, at)
}

func (s *Service) transitionMergeRequest(ctx context.Context, repo string, iid int64, from, to string, at int64) (meta.MergeRequestInfo, error) {
	st, ok := s.Meta.(meta.MergeRequestStore)
	if !ok {
		return meta.MergeRequestInfo{}, invalid("this deployment owns no merge-request store")
	}
	return st.TransitionMergeRequest(ctx, repo, iid, from, func(m *meta.MergeRequestInfo) {
		m.State = to
		m.UpdatedAt = at
	})
}

// ErrMergeRequestNotMergeable carries why a merge bounced: conflicts, missing
// approvals, or a moved target (the CAS race — refetch and retry).
type ErrMergeRequestNotMergeable struct {
	Reason    string
	Conflicts []string
}

func (e *ErrMergeRequestNotMergeable) Error() string {
	if len(e.Conflicts) > 0 {
		return fmt.Sprintf("merge request not mergeable: %s: %s", e.Reason, strings.Join(e.Conflicts, ", "))
	}
	return "merge request not mergeable: " + e.Reason
}

// MergeMergeRequest is the full gate: reserve the merge request (open→merged, the exclusive
// hop), check approvals against the target's rule, land the merge, and
// finalize; any failure rolls the reservation back to open so the state
// never lies about a merge that did not land. meta.ErrNonFastForward from
// the landing CAS is surfaced as-is — a moved target is retryable.
func (s *Service) MergeMergeRequest(ctx context.Context, repo string, iid int64, merger, message string, at int64) (meta.MergeRequestInfo, error) {
	st, ok := s.Meta.(meta.MergeRequestStore)
	if !ok {
		return meta.MergeRequestInfo{}, invalid("this deployment owns no merge-request store")
	}
	mergeRequest, err := st.MergeRequestByIID(ctx, repo, iid)
	if err != nil {
		return meta.MergeRequestInfo{}, err
	}
	if mergeRequest.State != meta.MergeRequestStateOpen {
		return meta.MergeRequestInfo{}, invalid("merge request !%d is %s", iid, mergeRequest.State)
	}
	// The request-changes lock: reviewers whose LATEST verdict blocks stand
	// between the request and the merge until they review again (source
	// advances never dismiss a verdict — the reviewer's key only).
	if cs, ok := s.Meta.(meta.MergeRequestCommentStore); ok {
		if blocking, berr := s.mergeRequestBlocking(ctx, cs, repo, iid, mergeRequest.Author); berr != nil {
			return meta.MergeRequestInfo{}, berr
		} else if reason := mergeRequestBlockingReason(blocking); reason != "" {
			return meta.MergeRequestInfo{}, &ErrMergeRequestNotMergeable{Reason: reason}
		}
	}
	// Approvals against the target's rule (docs/design/branch-protection.md
	// §4): every rule's count is the gate, whatever it lets through directly
	// — a merge request is the way in under any rule, so its bar is asked of
	// every rule. A rule with no count, or no rule at all, demands none; the
	// writer's rank is the API's question, not this layer's. A store that
	// cannot be read refuses the merge — read as "no rule" it would demand
	// no approval at all. The rule is the one at the request's anchor.
	anchor := anchorOf(mergeRequest)
	if rs, ok := s.Meta.(meta.BranchRuleStore); ok {
		rule, has, rerr := rs.BranchRuleOf(ctx, repo, anchor, mergeRequest.Target)
		if rerr != nil {
			return meta.MergeRequestInfo{}, rerr
		}
		if has {
			approvals, err := st.ListApprovals(ctx, repo, iid)
			if err != nil {
				return meta.MergeRequestInfo{}, err
			}
			if len(approvals) < rule.Approvals {
				return meta.MergeRequestInfo{}, &ErrMergeRequestNotMergeable{Reason: fmt.Sprintf("%d approval(s) required, %d recorded", rule.Approvals, len(approvals))}
			}
		}
	}

	// Reserve: the exclusive open→merged hop. Losing here means a
	// concurrent merge or close got there first.
	reserved, err := st.TransitionMergeRequest(ctx, repo, iid, meta.MergeRequestStateOpen, func(m *meta.MergeRequestInfo) {
		m.State = meta.MergeRequestStateMerged
		m.UpdatedAt = at
	})
	if err != nil {
		return meta.MergeRequestInfo{}, err
	}
	release := func(why error) (meta.MergeRequestInfo, error) {
		if _, rerr := s.transitionMergeRequest(ctx, repo, iid, meta.MergeRequestStateMerged, meta.MergeRequestStateOpen, at); rerr != nil {
			return meta.MergeRequestInfo{}, fmt.Errorf("%w (rollback also failed: %v)", why, rerr)
		}
		return meta.MergeRequestInfo{}, why
	}

	out, err := s.mergeAt(ctx, repo, anchor, mergeRequest.Source, mergeRequest.Target, mergeRequest.Author, merger, message)
	if err != nil {
		if errors.Is(err, meta.ErrNonFastForward) {
			return release(&ErrMergeRequestNotMergeable{Reason: "the target branch moved — refetch and retry"})
		}
		return release(err)
	}
	// The recorded merge commit is the ADVERTISED tip, not the raw timeline
	// head: the woven view re-linearizes a multi-parent commit into a fold
	// (docs/design/merge-requests.md §边界) — the fold is what every clone
	// and every link resolves; the raw two-parent commit stays in the
	// timeline and the object store. A directory's request records its
	// view's advertised head, for the same reason.
	recorded := out.Commit
	if anchor == model.RootAnchor {
		if adv, terr := s.Views.RootTip(ctx, repo, mergeRequest.Target); terr == nil && !adv.IsZero() {
			recorded = adv
		}
	} else if adv, _, terr := s.Views.SubtreeHead(ctx, repo, anchor, mergeRequest.Target); terr == nil && !adv.IsZero() {
		recorded = adv
	}
	final, err := st.TransitionMergeRequest(ctx, repo, iid, meta.MergeRequestStateMerged, func(m *meta.MergeRequestInfo) {
		m.MergeCommit = string(recorded)
		m.MergedBy = merger
		m.UpdatedAt = at
	})
	if err != nil {
		// The ref moved but the ledger did not — surface both facts; the
		// merge itself stands (out.Commit is on the branch).
		return reserved, fmt.Errorf("merge landed as %s but finalizing the record failed: %w", recorded, err)
	}
	return final, nil
}
