package operations

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/banyan-vcs/banyan/internal/gitaly/kit"
	"github.com/banyan-vcs/banyan/internal/gitalypb"
	"github.com/banyan-vcs/banyan/internal/merge"
	"github.com/banyan-vcs/banyan/internal/model"
)

// UserRebaseToRef rebases SourceSha onto FirstParentRef and writes the
// result to a refs/merge-requests/* target — the merge-train rebase shape.
func (os *operationService) UserRebaseToRef(ctx context.Context, req *gitalypb.UserRebaseToRefRequest) (*gitalypb.UserRebaseToRefResponse, error) {
	name, err := os.ExistingRepo(ctx, req.GetRepository())
	if err != nil {
		return nil, err
	}
	if len(req.GetFirstParentRef()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "empty FirstParentRef")
	}
	if req.GetSourceSha() == "" {
		return nil, status.Error(codes.InvalidArgument, "empty SourceSha")
	}
	targetRef := string(req.GetTargetRef())
	if targetRef == "" {
		return nil, status.Error(codes.InvalidArgument, "empty TargetRef")
	}
	if !strings.HasPrefix(targetRef, "refs/merge-requests") {
		return nil, status.Error(codes.InvalidArgument, "invalid TargetRef")
	}
	committer, err := requestIdentity(req.GetUser(), req.GetTimestamp())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	upstream, err := os.ResolveRevision(ctx, name, string(req.GetFirstParentRef()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid FirstParentRef")
	}
	upstream, err = os.PeelToCommit(ctx, name, upstream)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid FirstParentRef")
	}
	source, err := os.ResolveRevision(ctx, name, req.GetSourceSha())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid SourceSha")
	}
	source, err = os.PeelToCommit(ctx, name, source)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid SourceSha")
	}

	tl := FullRefTimeline(name, targetRef)
	oldTarget, ok, _ := os.timelineHead(ctx, name, tl)
	if !ok {
		oldTarget = model.OID("")
	}
	if expected := req.GetExpectedOldOid(); expected != "" {
		if !kit.IsHexOID(expected) {
			return nil, status.Errorf(codes.InvalidArgument, "invalid expected old object ID: %q", expected)
		}
		oldTarget = model.OID(expected)
	}

	rebased, conflicts, err := os.rebaseOnto(ctx, name, upstream, source, committer)
	if err != nil {
		return nil, err
	}
	if conflicts != nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"failed to rebase %s on %s while preparing %s due to conflict", source, upstream, targetRef)
	}
	if err := os.casRef(ctx, name, tl, oldTarget, rebased); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"could not update %s. Please refresh and try again", targetRef)
	}
	return &gitalypb.UserRebaseToRefResponse{CommitId: rebased.String()}, nil
}

// UserRebaseConfirmable is the two-phase merge request rebase: the header names the
// branch being rebased (BranchSha) and the branch it lands on
// (RemoteBranch — same-repo only on this node); apply answers the rebased
// tip, the client confirmation moves the branch.
func (os *operationService) UserRebaseConfirmable(stream gitalypb.OperationService_UserRebaseConfirmableServer) error {
	ctx := stream.Context()
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	header := first.GetHeader()
	if header == nil {
		return status.Error(codes.InvalidArgument, "empty UserRebaseConfirmableRequest.Header")
	}
	name, err := os.ExistingRepo(ctx, header.GetRepository())
	if err != nil {
		return err
	}
	branch := string(header.GetBranch())
	if !validBranchName(branch) {
		return status.Error(codes.InvalidArgument, "empty Branch")
	}
	if header.GetBranchSha() == "" {
		return status.Error(codes.InvalidArgument, "empty BranchSha")
	}
	if header.GetRemoteRepository() == nil {
		return status.Error(codes.InvalidArgument, "empty RemoteRepository")
	}
	if len(header.GetRemoteBranch()) == 0 {
		return status.Error(codes.InvalidArgument, "empty RemoteBranch")
	}
	committer, err := requestIdentity(header.GetUser(), header.GetTimestamp())
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if !kit.IsHexOID(header.GetBranchSha()) {
		return status.Error(codes.NotFound, "invalid BranchSha")
	}
	oldrev := model.OID(header.GetBranchSha())

	// RemoteBranch is the base being rebased onto; cross-repo remotes are
	// rejected like every other cross-repo flow on this face.
	if remote := header.GetRemoteRepository(); remote.GetStorageName() != os.Opts.StorageName ||
		remote.GetRelativePath() != header.GetRepository().GetRelativePath() {
		return status.Error(codes.InvalidArgument,
			"remote_repository: cross-repository operations are not supported on this node")
	}
	start, err := os.ResolveRevision(ctx, name, "refs/heads/"+string(header.GetRemoteBranch()))
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "resolve remote branch: %v", err)
	}
	start, err = os.PeelToCommit(ctx, name, start)
	if err != nil {
		return status.Error(codes.InvalidArgument, "remote branch does not point at a commit")
	}

	newrev, conflicts, err := os.rebaseOnto(ctx, name, start, oldrev, committer)
	if err != nil {
		return err
	}
	if conflicts != nil {
		return kit.WithDetail(codes.FailedPrecondition, "rebasing commits: merge conflict",
			&gitalypb.UserRebaseConfirmableError{
				Error: &gitalypb.UserRebaseConfirmableError_RebaseConflict{
					RebaseConflict: &gitalypb.MergeConflictError{
						ConflictingFiles:     conflictFiles(conflicts),
						ConflictingCommitIds: []string{start.String(), oldrev.String()},
					},
				},
			})
	}
	if err := stream.Send(&gitalypb.UserRebaseConfirmableResponse{
		UserRebaseConfirmableResponsePayload: &gitalypb.UserRebaseConfirmableResponse_RebaseSha{
			RebaseSha: newrev.String(),
		},
	}); err != nil {
		return err
	}

	second, err := stream.Recv()
	if err != nil {
		return err
	}
	if !second.GetApply() {
		return status.Error(codes.FailedPrecondition, "rebase aborted by client")
	}
	advertised, raw, hasBranch := os.branchState(ctx, name, branch)
	_ = advertised
	if !hasBranch {
		return status.Errorf(codes.NotFound, "reference not found: refs/heads/%s", branch)
	}
	if err := os.casRef(ctx, name, branchTimeline(name, branch), raw, newrev); err != nil {
		return status.Error(codes.FailedPrecondition, "unexpected old value")
	}
	return stream.Send(&gitalypb.UserRebaseConfirmableResponse{
		UserRebaseConfirmableResponsePayload: &gitalypb.UserRebaseConfirmableResponse_RebaseApplied{
			RebaseApplied: true,
		},
	})
}

type rebasePlan struct {
	todo            []model.OID
	records         map[model.OID]*kit.CommitRecord
	upstreamPatches map[string]bool
}

// rebaseOnto replays branch's own commits (upstream excluded, merges
// dropped, patch-equivalent picks dropped — git rebase's todo semantics)
// onto upstream. Authors and messages are preserved; the committer is the
// acting identity. Became-empty commits are dropped, empty-from-the-start
// commits are kept (git's --empty=drop behavior for the former).
func (os *operationService) rebaseOnto(ctx context.Context, repo string, upstream, branch model.OID, committer model.Identity) (model.OID, []string, error) {
	plan, err := os.buildRebasePlan(ctx, repo, upstream, branch)
	if err != nil {
		return "", nil, err
	}

	os.Objects.BeginSynthBatch(repo)
	defer os.Objects.EndSynthBatch(repo)
	store := &operationMergeStore{TreeStore: os.Objects.TreeStoreFor(repo), objects: os.Objects, repo: repo}

	oursRec, err := os.CommitRecord(ctx, repo, upstream)
	if err != nil {
		return "", nil, status.Errorf(codes.Internal, "rebase: read upstream: %v", err)
	}
	ours := upstream
	oursTree := oursRec.Tree
	for _, oid := range plan.todo {
		rec := plan.records[oid]
		if len(rec.Parents) > 1 {
			continue // --no-merges
		}
		if sig, serr := os.patchSignature(ctx, repo, oid, rec); serr == nil && plan.upstreamPatches[sig] {
			continue // clean cherry-pick of an upstream commit
		}
		nextOurs, nextTree, conflicts, rerr := os.replayRebaseCommit(ctx, repo, store, oid, rec, ours, oursTree, committer)
		if rerr != nil {
			return "", nil, rerr
		}
		if conflicts != nil {
			return "", conflicts, nil
		}
		ours, oursTree = nextOurs, nextTree
	}
	if err := os.Objects.FlushSynthBatch(repo); err != nil {
		// Durability before any ref CAS (same gate as the merge engine).
		return "", nil, status.Errorf(codes.Internal, "gitaly: persisting rebase objects: %v", err)
	}
	return ours, nil, nil
}

// buildRebasePlan walks upstream and branch once each to collect the
// upstream-only patch signatures (--cherry-pick) and the branch-only todo
// list sorted oldest-first (same-second chains reverse the walk order).
func (os *operationService) buildRebasePlan(ctx context.Context, repo string, upstream, branch model.OID) (rebasePlan, error) {
	upstreamClosure := map[model.OID]*kit.CommitRecord{}
	err := os.WalkHistory(ctx, repo, []model.OID{upstream}, func(oid model.OID, rec *kit.CommitRecord) bool {
		upstreamClosure[oid] = rec
		return true
	})
	if err != nil {
		return rebasePlan{}, status.Errorf(codes.Internal, "rebase: walk upstream: %v", err)
	}
	branchClosure := map[model.OID]*kit.CommitRecord{}
	order := map[model.OID]int{}
	seq := 0
	err = os.WalkHistory(ctx, repo, []model.OID{branch}, func(oid model.OID, rec *kit.CommitRecord) bool {
		seq++
		branchClosure[oid] = rec
		order[oid] = seq
		return true
	})
	if err != nil {
		return rebasePlan{}, status.Errorf(codes.Internal, "rebase: walk branch: %v", err)
	}

	// Patch-equivalence set (--cherry-pick): upstream-only, non-merge
	// commits drop their identical branch-side twins from the todo list.
	upstreamPatches := map[string]bool{}
	for oid, rec := range upstreamClosure {
		if _, inBranch := branchClosure[oid]; inBranch || len(rec.Parents) > 1 {
			continue
		}
		if sig, serr := os.patchSignature(ctx, repo, oid, rec); serr == nil {
			upstreamPatches[sig] = true
		}
	}

	// Todo list: branch-only commits, oldest first. WalkHistory yields
	// commit-time descending, so later walk positions are older.
	todoSet := map[model.OID]*kit.CommitRecord{}
	var todo []model.OID
	for oid, rec := range branchClosure {
		if _, inUpstream := upstreamClosure[oid]; inUpstream {
			continue
		}
		todoSet[oid] = rec
		todo = append(todo, oid)
	}
	sort.Slice(todo, func(i, j int) bool {
		a, b := todoSet[todo[i]], todoSet[todo[j]]
		if a.When != b.When {
			return a.When < b.When
		}
		return order[todo[i]] > order[todo[j]] // later in the walk = older
	})
	return rebasePlan{todo: todo, records: todoSet, upstreamPatches: upstreamPatches}, nil
}

// replayRebaseCommit merges one todo commit onto oursTree and writes the
// replayed commit into the synthetic batch. Commits that become empty (while
// non-empty originally) are skipped by returning ours/oursTree unchanged.
func (os *operationService) replayRebaseCommit(
	ctx context.Context,
	repo string,
	store *operationMergeStore,
	oid model.OID,
	rec *kit.CommitRecord,
	ours, oursTree model.OID,
	committer model.Identity,
) (model.OID, model.OID, []string, error) {
	baseTree := model.OID("")
	if len(rec.Parents) == 1 {
		if prec, perr := os.CommitRecord(ctx, repo, rec.Parents[0]); perr == nil {
			baseTree = prec.Tree
		}
	}
	newTree, conflicts, merr := merge.Trees(store, os.Algo, baseTree, oursTree, rec.Tree, "", merge.Options{
		OursLabel: "HEAD", TheirsLabel: shortRev(oid.String()),
	})
	if merr != nil {
		return "", "", nil, status.Errorf(codes.Internal, "rebase: merge: %v", merr)
	}
	if conflicts != nil {
		return "", "", conflicts, nil
	}
	if newTree == oursTree {
		// Became empty: dropped when the source commit was non-empty.
		if len(rec.Parents) == 0 {
			if empty := model.EmptyTreeOID(os.Algo); rec.Tree != empty {
				return ours, oursTree, nil, nil
			}
		} else if prec, perr := os.CommitRecord(ctx, repo, rec.Parents[0]); perr == nil && rec.Tree != prec.Tree {
			return ours, oursTree, nil, nil
		}
	}

	typ, raw, rerr := os.Objects.Raw(ctx, repo, oid)
	if rerr != nil || typ != model.CommitType {
		return "", "", nil, status.Errorf(codes.Internal, "rebase: read commit %s", oid)
	}
	decoded, derr := model.DecodeCommit(raw)
	if derr != nil {
		return "", "", nil, status.Errorf(codes.Internal, "rebase: decode %s: %v", oid, derr)
	}
	nc := &model.AnchoredCommit{
		Anchor:    model.RootAnchor,
		TreeOID:   newTree,
		Parents:   []model.OID{ours},
		Author:    decoded.Author,
		Committer: committer,
		Message:   decoded.Message,
	}
	nextOurs := nc.OID(os.Algo)
	os.Objects.PutSynthetic(repo, nextOurs, model.CommitType, nc.Encode())
	return nextOurs, newTree, nil, nil
}

// patchSignature is the --cherry-pick patch-equivalence key: a hash over
// the commit's tree change set (path, both blob OIDs, modes) — identical
// edits hash identically, any content divergence differs.
func (os *operationService) patchSignature(ctx context.Context, repo string, oid model.OID, rec *kit.CommitRecord) (string, error) {
	baseTree := model.OID("")
	if len(rec.Parents) > 0 {
		if prec, err := os.CommitRecord(ctx, repo, rec.Parents[0]); err == nil {
			baseTree = prec.Tree
		}
	}
	changes, err := os.TreeDiff(ctx, repo, baseTree, rec.Tree)
	if err != nil {
		return "", err
	}
	h := sha1.New()
	for _, c := range changes {
		fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%s\x00", c.Path, c.OldOID, c.NewOID, c.OldMode, c.NewMode)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// hasPrefix is gone: use strings.HasPrefix at the call sites.
