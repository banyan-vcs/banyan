package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/banyan-vcs/banyan/internal/model"
)

// The meta RPC, both ends of it (docs/storage/ha.md §2): JSON over HTTP
// between the refs role, which holds the store, and a gateway's RemoteMeta.
// Every endpoint is written once, in rpcEndpoints below — its path, the
// shape of its request and answer, the call it makes on the store — and the
// two ends share the entry: the refs role mounts the table (MountRPC), the
// client posts into it (rpc). They used to be two hand-written mirrors,
// forty handlers against forty client methods, kept in step by convention.
//
// What a gateway of another release decodes is pinned by TestWireEnvelopes:
// a list always answers an array, whatever the backend made of it; a
// refusal answers {"error":{"code","message"}} with a code from wireCodes;
// anything the table does not name is INTERNAL.

// endpoint is one meta RPC: what a request looks like and how the store
// answers it.
type endpoint[Req, Resp any] struct {
	path string
	// bodyless marks an endpoint whose request carries nothing: the body
	// is not read, let alone decoded.
	bodyless bool
	serve    func(ctx context.Context, s stores, req Req) (Resp, error)
}

// stores is what the handlers see: the store, and the branch-rule store
// that is optional on its seam. A store without rules answers errNoStore
// from the rule methods — the one place that decides it. A gateway role
// keeps no rules of its own: every enforcement point reads them here at
// the write, as the all-in-one reads its own store
// (docs/design/branch-protection.md §1).
type stores struct {
	MetaStore
	rules BranchRuleStore
}

var errNoStore = errors.New("branch rules not available")

func (s stores) listRules(ctx context.Context, repo string) ([]BranchRule, error) {
	if s.rules == nil {
		return nil, errNoStore
	}
	return s.rules.BranchRules(ctx, repo)
}

func (s stores) ruleOf(ctx context.Context, repo string, anchor model.AnchorPath, branch string) (BranchRule, bool, error) {
	if s.rules == nil {
		return BranchRule{}, false, errNoStore
	}
	return s.rules.BranchRuleOf(ctx, repo, anchor, branch)
}

func (s stores) putRule(ctx context.Context, r BranchRule) error {
	if s.rules == nil {
		return errNoStore
	}
	return s.rules.PutBranchRule(ctx, r)
}

func (s stores) deleteRule(ctx context.Context, repo string, anchor model.AnchorPath, branch string) error {
	if s.rules == nil {
		return errNoStore
	}
	return s.rules.DeleteBranchRule(ctx, repo, anchor, branch)
}

// --- requests: the fields are the wire, both ends encode the tags ---

type empty struct{}

type repoReq struct {
	Repo string `json:"repo"`
}

type memberReq struct {
	Member string `json:"member"`
}

type poolReq struct {
	Pool string `json:"pool"`
}

// packReq names one central pack.
type packReq struct {
	Repo    string    `json:"repo"`
	PackOID model.OID `json:"pack_oid"`
}

type putPackReq struct {
	packReq
	Objects []model.OID `json:"objects"`
	Nodes   []string    `json:"nodes"`
}

type commitPackReq struct {
	packReq
	Objects []model.OID `json:"objects"`
}

type commitPackResp struct {
	Owned bool `json:"owned"`
}

type setPackNodesReq struct {
	packReq
	Nodes []string `json:"nodes"`
}

type setPackGroupReq struct {
	packReq
	Group  model.OID `json:"group"`
	Seq    int       `json:"seq"`
	Copies []byte    `json:"copies,omitempty"`
}

type packGroupReq struct {
	Repo  string    `json:"repo"`
	Group model.OID `json:"group"`
}

type packGroupResp struct {
	Chunks []GroupChunk `json:"chunks"`
}

type locateReq struct {
	Repo string      `json:"repo"`
	OIDs []model.OID `json:"oids"`
}

type createRepoReq struct {
	Repo string         `json:"repo"`
	Algo model.HashAlgo `json:"algo"`
}

type renameReq struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type setForcePushReq struct {
	Repo    string `json:"repo"`
	Enabled bool   `json:"enabled"`
}

type setRepoParentReq struct {
	Repo   string `json:"repo"`
	Parent string `json:"parent"`
}

type setRepoDescriptionReq struct {
	Repo        string `json:"repo"`
	Description string `json:"description"`
}

type setRepoOwnerReq struct {
	Repo  string `json:"repo"`
	Owner string `json:"owner"`
}

type setDefaultBranchReq struct {
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
}

type hooksReq struct {
	Repo string    `json:"repo"`
	Hook *HookInfo `json:"hook,omitempty"`
}

type deleteHookReq struct {
	Repo string `json:"repo"`
	ID   string `json:"id"`
}

// ruleKey is what names one rule on the wire: the repository, the anchor
// ("" or "/" is the root) and the branch.
type ruleKey struct {
	Repo   string           `json:"repo"`
	Anchor model.AnchorPath `json:"anchor"`
	Branch string           `json:"branch"`
}

type putRuleReq struct {
	Rule BranchRule `json:"rule"`
}

type setRepoBlobReq struct {
	Repo string `json:"repo"`
	Key  string `json:"key"`
	Data []byte `json:"data"`
}

type repoBlobReq struct {
	Repo string `json:"repo"`
	Key  string `json:"key"`
}

type linkPoolReq struct {
	Member   string `json:"member"`
	Pool     string `json:"pool"`
	Upstream bool   `json:"upstream"`
}

// timelineKey is the timeline a request names.
type timelineKey struct {
	Repo   string           `json:"repo"`
	Anchor model.AnchorPath `json:"anchor"`
	Name   string           `json:"name"`
}

func (k timelineKey) timeline() model.Timeline {
	return model.Timeline{Repo: k.Repo, Anchor: k.Anchor, Name: k.Name}
}

type casHeadReq struct {
	timelineKey
	Expected string `json:"expected"`
	Next     string `json:"next"`
}

type ensureTimelineReq struct {
	timelineKey
	Head string `json:"head"`
	Base string `json:"base"`
}

type setTimelineBaseReq struct {
	timelineKey
	Base string `json:"base"`
}

type listTimelinesReq struct {
	Repo   string           `json:"repo"`
	Anchor model.AnchorPath `json:"anchor"`
}

type setPlacementReq struct {
	Repo     string `json:"repo"`
	Replicas int    `json:"replicas"`
}

// --- answers ---

// ack answers a write that has nothing else to say.
type ack struct {
	OK bool `json:"ok"`
}

var accepted = ack{OK: true}

type packResp struct {
	Pack PackInfo `json:"pack"`
}

type packsResp struct {
	Packs []PackInfo `json:"packs"`
}

type objectsResp struct {
	Objects []model.OID `json:"objects"`
}

type locateResp struct {
	Found map[model.OID]ObjectLocation `json:"found"`
}

type repoResp struct {
	Repo RepoInfo `json:"repo"`
}

type reposResp struct {
	Repos []RepoInfo `json:"repos"`
}

type hooksResp struct {
	Hooks []HookInfo `json:"hooks"`
}

type rulesResp struct {
	Rules []BranchRule `json:"rules"`
}

type ruleResp struct {
	Rule BranchRule `json:"rule"`
	Has  bool       `json:"has"`
}

type repoBlobResp struct {
	Data []byte `json:"data"`
}

type poolOfResp struct {
	Pool   string `json:"pool"`
	Linked bool   `json:"linked"`
}

type membersResp struct {
	Members []PoolInfo `json:"members"`
}

type timelinesResp struct {
	Timelines []model.Timeline `json:"timelines"`
}

type timelineTipsResp struct {
	Timelines []model.TimelineTip `json:"timelines"`
}

type placementResp struct {
	Replicas int `json:"replicas"`
}

// nonNil answers an empty slice for nil. The stores disagree about what an
// empty list is (the memory store answers nil, the SQL stores an empty
// slice); the wire does not.
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

var (
	// --- central packs (docs/storage/storage.md §2) ---

	epPutPack = endpoint[putPackReq, ack]{
		path: "/internal/meta/put-pack",
		serve: func(ctx context.Context, s stores, req putPackReq) (ack, error) {
			return accepted, s.PutPack(ctx, req.Repo, req.PackOID, nonNil(req.Objects), req.Nodes)
		},
	}
	epGetPack = endpoint[packReq, packResp]{
		path: "/internal/meta/get-pack",
		serve: func(ctx context.Context, s stores, req packReq) (packResp, error) {
			info, err := s.GetPack(ctx, req.Repo, req.PackOID)
			return packResp{info}, err
		},
	}
	epListPacks = endpoint[repoReq, packsResp]{
		path: "/internal/meta/list-packs",
		serve: func(ctx context.Context, s stores, req repoReq) (packsResp, error) {
			packs, err := s.ListPacks(ctx, req.Repo)
			return packsResp{nonNil(packs)}, err
		},
	}
	epPackObjects = endpoint[packReq, objectsResp]{
		path: "/internal/meta/pack-objects",
		serve: func(ctx context.Context, s stores, req packReq) (objectsResp, error) {
			objs, err := s.PackObjects(ctx, req.Repo, req.PackOID)
			return objectsResp{nonNil(objs)}, err
		},
	}
	epDropPack = endpoint[packReq, ack]{
		path: "/internal/meta/drop-pack",
		serve: func(ctx context.Context, s stores, req packReq) (ack, error) {
			return accepted, s.DropPack(ctx, req.Repo, req.PackOID)
		},
	}
	// A received pack's quarantine (docs/storage/distribution.md §5): stage
	// before the policy gates, commit before the first ref lands, drop when
	// none does.
	epStagePack = endpoint[putPackReq, ack]{
		path: "/internal/meta/stage-pack",
		serve: func(ctx context.Context, s stores, req putPackReq) (ack, error) {
			_, err := s.StagePack(ctx, req.Repo, req.PackOID, nonNil(req.Objects), req.Nodes)
			return accepted, err
		},
	}
	epCommitPack = endpoint[commitPackReq, commitPackResp]{
		path: "/internal/meta/commit-pack",
		serve: func(ctx context.Context, s stores, req commitPackReq) (commitPackResp, error) {
			owned, err := s.CommitPack(ctx, req.Repo, req.PackOID, nonNil(req.Objects))
			return commitPackResp{owned}, err
		},
	}
	epDropStagedPack = endpoint[packReq, ack]{
		path: "/internal/meta/drop-staged-pack",
		serve: func(ctx context.Context, s stores, req packReq) (ack, error) {
			return accepted, s.DropStagedPack(ctx, req.Repo, req.PackOID)
		},
	}
	epStagedPacks = endpoint[repoReq, objectsResp]{
		path: "/internal/meta/staged-packs",
		serve: func(ctx context.Context, s stores, req repoReq) (objectsResp, error) {
			packs, err := s.StagedPacks(ctx, req.Repo)
			return objectsResp{nonNil(packs)}, err
		},
	}
	epSetPackNodes = endpoint[setPackNodesReq, ack]{
		path: "/internal/meta/set-pack-nodes",
		serve: func(ctx context.Context, s stores, req setPackNodesReq) (ack, error) {
			return accepted, s.SetPackNodes(ctx, req.Repo, req.PackOID, req.Nodes)
		},
	}
	epSetPackGroup = endpoint[setPackGroupReq, ack]{
		path: "/internal/meta/set-pack-group",
		serve: func(ctx context.Context, s stores, req setPackGroupReq) (ack, error) {
			return accepted, s.SetPackGroup(ctx, req.Repo, req.PackOID, req.Group, req.Seq, req.Copies)
		},
	}
	epPackGroup = endpoint[packGroupReq, packGroupResp]{
		path: "/internal/meta/pack-group",
		serve: func(ctx context.Context, s stores, req packGroupReq) (packGroupResp, error) {
			chunks, err := s.PackGroup(ctx, req.Repo, req.Group)
			return packGroupResp{nonNil(chunks)}, err
		},
	}
	epLocate = endpoint[locateReq, locateResp]{
		path: "/internal/meta/locate",
		serve: func(ctx context.Context, s stores, req locateReq) (locateResp, error) {
			found, err := s.LocateObjects(ctx, req.Repo, nonNil(req.OIDs))
			return locateResp{found}, err
		},
	}

	// --- repo registry ---

	epCreateRepo = endpoint[createRepoReq, ack]{
		path: "/internal/meta/create-repo",
		serve: func(ctx context.Context, s stores, req createRepoReq) (ack, error) {
			return accepted, s.CreateRepo(ctx, req.Repo, req.Algo)
		},
	}
	epGetRepo = endpoint[repoReq, repoResp]{
		path: "/internal/meta/get-repo",
		// The record crosses as it is: the owner rides the public JSON
		// (docs/design/branch-protection.md §6), and a gateway that
		// predates the field simply ignores it.
		serve: func(ctx context.Context, s stores, req repoReq) (repoResp, error) {
			info, err := s.GetRepo(ctx, req.Repo)
			return repoResp{info}, err
		},
	}
	epListRepos = endpoint[empty, reposResp]{
		path:     "/internal/meta/list-repos",
		bodyless: true,
		serve: func(ctx context.Context, s stores, _ empty) (reposResp, error) {
			repos, err := s.ListRepos(ctx)
			return reposResp{nonNil(repos)}, err
		},
	}
	// epRenameRepo flips the registry only (docs/storage/storage.md §6):
	// storage-layer moves for named addressing happen at the gateway BETWEEN
	// epBeginRename and this call, so by the time the name changes the bytes
	// already answer under it. The flip also lifts the fence in the same
	// transaction.
	epRenameRepo = endpoint[renameReq, ack]{
		path: "/internal/meta/rename-repo",
		serve: func(ctx context.Context, s stores, req renameReq) (ack, error) {
			return accepted, s.RenameRepo(ctx, req.From, req.To)
		},
	}
	// epBeginRename installs the rename fence (write barrier phase 1,
	// docs/storage/storage.md §6a); epAbortRename lifts it after a failed or
	// abandoned rename.
	epBeginRename = endpoint[renameReq, ack]{
		path: "/internal/meta/begin-rename",
		serve: func(ctx context.Context, s stores, req renameReq) (ack, error) {
			return accepted, s.BeginRename(ctx, req.From, req.To)
		},
	}
	epAbortRename = endpoint[renameReq, ack]{
		path: "/internal/meta/abort-rename",
		serve: func(ctx context.Context, s stores, req renameReq) (ack, error) {
			return accepted, s.AbortRename(ctx, req.From, req.To)
		},
	}
	epDeleteRepo = endpoint[repoReq, ack]{
		path: "/internal/meta/delete-repo",
		serve: func(ctx context.Context, s stores, req repoReq) (ack, error) {
			return accepted, s.DeleteRepo(ctx, req.Repo)
		},
	}
	// epSetForcePush toggles the repo-level force-push switch
	// (docs/gateway/git-compat.md §6a).
	epSetForcePush = endpoint[setForcePushReq, ack]{
		path: "/internal/meta/set-force-push",
		serve: func(ctx context.Context, s stores, req setForcePushReq) (ack, error) {
			return accepted, s.SetForcePush(ctx, req.Repo, req.Enabled)
		},
	}
	// epSetRepoParent re-homes a repo in the project hierarchy
	// (docs/design/data-model.md §14); the store owns the cycle/depth checks.
	epSetRepoParent = endpoint[setRepoParentReq, ack]{
		path: "/internal/meta/set-repo-parent",
		serve: func(ctx context.Context, s stores, req setRepoParentReq) (ack, error) {
			return accepted, s.SetRepoParent(ctx, req.Repo, req.Parent)
		},
	}
	epSetRepoDescription = endpoint[setRepoDescriptionReq, ack]{
		path: "/internal/meta/set-repo-description",
		serve: func(ctx context.Context, s stores, req setRepoDescriptionReq) (ack, error) {
			return accepted, s.SetRepoDescription(ctx, req.Repo, req.Description)
		},
	}
	epSetRepoOwner = endpoint[setRepoOwnerReq, ack]{
		path: "/internal/meta/set-repo-owner",
		serve: func(ctx context.Context, s stores, req setRepoOwnerReq) (ack, error) {
			return accepted, s.SetRepoOwner(ctx, req.Repo, req.Owner)
		},
	}
	// epSetDefaultBranch changes the advertised HEAD symref target (gitaly
	// CreateRepository default-branch semantics).
	epSetDefaultBranch = endpoint[setDefaultBranchReq, ack]{
		path: "/internal/meta/set-default-branch",
		serve: func(ctx context.Context, s stores, req setDefaultBranchReq) (ack, error) {
			return accepted, s.SetDefaultBranch(ctx, req.Repo, req.Branch)
		},
	}

	// --- receive hooks (docs/gateway/git-compat.md §7) ---
	// A request with a hook upserts it; without one it lists (the gateway's
	// per-push lookup).
	epHooks = endpoint[hooksReq, any]{
		path: "/internal/meta/hooks",
		serve: func(ctx context.Context, s stores, req hooksReq) (any, error) {
			if req.Hook == nil {
				hooks, err := s.ListHooks(ctx, req.Repo)
				return hooksResp{nonNil(hooks)}, err
			}
			return accepted, s.SetHook(ctx, req.Repo, *req.Hook)
		},
	}
	epDeleteHook = endpoint[deleteHookReq, ack]{
		path: "/internal/meta/hooks/delete",
		serve: func(ctx context.Context, s stores, req deleteHookReq) (ack, error) {
			return accepted, s.DeleteHook(ctx, req.Repo, req.ID)
		},
	}

	// --- branch rules (docs/design/branch-protection.md §1) ---

	epBranchRules = endpoint[repoReq, rulesResp]{
		path: "/internal/meta/branch-rules",
		serve: func(ctx context.Context, s stores, req repoReq) (rulesResp, error) {
			rules, err := s.listRules(ctx, req.Repo)
			return rulesResp{nonNil(rules)}, err
		},
	}
	epBranchRule = endpoint[ruleKey, ruleResp]{
		path: "/internal/meta/branch-rule",
		serve: func(ctx context.Context, s stores, req ruleKey) (ruleResp, error) {
			// An empty anchor is the root, as the store reads it.
			rule, has, err := s.ruleOf(ctx, req.Repo, req.Anchor, req.Branch)
			return ruleResp{rule, has}, err
		},
	}
	epPutBranchRule = endpoint[putRuleReq, ack]{
		path: "/internal/meta/put-branch-rule",
		serve: func(ctx context.Context, s stores, req putRuleReq) (ack, error) {
			return accepted, s.putRule(ctx, req.Rule)
		},
	}
	epDeleteBranchRule = endpoint[ruleKey, ack]{
		path: "/internal/meta/delete-branch-rule",
		serve: func(ctx context.Context, s stores, req ruleKey) (ack, error) {
			return accepted, s.deleteRule(ctx, req.Repo, req.Anchor, req.Branch)
		},
	}

	// --- repository blobs ---

	epSetRepoBlob = endpoint[setRepoBlobReq, ack]{
		path: "/internal/meta/repo-blob",
		serve: func(ctx context.Context, s stores, req setRepoBlobReq) (ack, error) {
			return accepted, s.SetRepoBlob(ctx, req.Repo, req.Key, req.Data)
		},
	}
	epGetRepoBlob = endpoint[repoBlobReq, repoBlobResp]{
		path: "/internal/meta/repo-blob/get",
		serve: func(ctx context.Context, s stores, req repoBlobReq) (repoBlobResp, error) {
			data, found, err := s.GetRepoBlob(ctx, req.Repo, req.Key)
			switch {
			case err != nil:
				return repoBlobResp{}, err
			case !found:
				// A miss crosses as an error with a code, like every other
				// answer the client has to tell apart.
				return repoBlobResp{}, ErrBlobNotFound
			}
			return repoBlobResp{data}, nil
		},
	}

	// --- object pools (gitaly ObjectPoolService) ---

	epLinkPool = endpoint[linkPoolReq, ack]{
		path: "/internal/meta/pool/link",
		serve: func(ctx context.Context, s stores, req linkPoolReq) (ack, error) {
			return accepted, s.LinkPool(ctx, req.Member, req.Pool, req.Upstream)
		},
	}
	epUnlinkPool = endpoint[memberReq, ack]{
		path: "/internal/meta/pool/unlink",
		serve: func(ctx context.Context, s stores, req memberReq) (ack, error) {
			return accepted, s.UnlinkPool(ctx, req.Member)
		},
	}
	epPoolOf = endpoint[memberReq, poolOfResp]{
		path: "/internal/meta/pool/of",
		serve: func(ctx context.Context, s stores, req memberReq) (poolOfResp, error) {
			pool, linked, err := s.PoolOf(ctx, req.Member)
			return poolOfResp{pool, linked}, err
		},
	}
	epListPoolMembers = endpoint[empty, membersResp]{
		path:     "/internal/meta/pool/list",
		bodyless: true,
		serve: func(ctx context.Context, s stores, _ empty) (membersResp, error) {
			members, err := s.ListPoolMembers(ctx)
			return membersResp{nonNil(members)}, err
		},
	}
	epDeletePoolRecords = endpoint[poolReq, ack]{
		path: "/internal/meta/pool/delete",
		serve: func(ctx context.Context, s stores, req poolReq) (ack, error) {
			return accepted, s.DeletePoolRecords(ctx, req.Pool)
		},
	}

	// --- timelines (docs/design/data-model.md §6) ---

	epTimeline = endpoint[model.Timeline, model.TimelineState]{
		path: "/internal/meta/timeline",
		serve: func(ctx context.Context, s stores, tl model.Timeline) (model.TimelineState, error) {
			return s.Timeline(ctx, tl)
		},
	}
	epCASHead = endpoint[casHeadReq, ack]{
		path: "/internal/meta/cas-head",
		serve: func(ctx context.Context, s stores, req casHeadReq) (ack, error) {
			err := s.CASHead(ctx, req.timeline(),
				model.OID(req.Expected).NormalizeZero(), model.OID(req.Next).NormalizeZero())
			return accepted, err
		},
	}
	epEnsureTimeline = endpoint[ensureTimelineReq, ack]{
		path: "/internal/meta/ensure-timeline",
		serve: func(ctx context.Context, s stores, req ensureTimelineReq) (ack, error) {
			return accepted, s.EnsureTimeline(ctx, req.timeline(), model.OID(req.Head), model.OID(req.Base))
		},
	}
	// epSetTimelineBase advances an existing timeline's fork point
	// (explicit-rebase bookkeeping, docs/design/data-model.md §12 — the sync
	// path lands here in cluster mode).
	epSetTimelineBase = endpoint[setTimelineBaseReq, ack]{
		path: "/internal/meta/timeline-base",
		serve: func(ctx context.Context, s stores, req setTimelineBaseReq) (ack, error) {
			return accepted, s.SetTimelineBase(ctx, req.timeline(), model.OID(req.Base))
		},
	}
	epListTimelines = endpoint[listTimelinesReq, timelinesResp]{
		path: "/internal/meta/list-timelines",
		serve: func(ctx context.Context, s stores, req listTimelinesReq) (timelinesResp, error) {
			tls, err := s.ListTimelines(ctx, req.Repo, req.Anchor)
			return timelinesResp{nonNil(tls)}, err
		},
	}
	epListAllTimelines = endpoint[repoReq, timelinesResp]{
		path: "/internal/meta/list-all-timelines",
		serve: func(ctx context.Context, s stores, req repoReq) (timelinesResp, error) {
			tls, err := s.ListAllTimelines(ctx, req.Repo)
			return timelinesResp{nonNil(tls)}, err
		},
	}
	// epListTimelineTips is the listing the view engine weaves from: every
	// timeline with its head and base, so an advertisement reads the
	// repository once however many branches it names.
	epListTimelineTips = endpoint[repoReq, timelineTipsResp]{
		path: "/internal/meta/list-timeline-tips",
		serve: func(ctx context.Context, s stores, req repoReq) (timelineTipsResp, error) {
			tips, err := s.ListTimelineTips(ctx, req.Repo)
			return timelineTipsResp{nonNil(tips)}, err
		},
	}

	// --- placement (docs/storage/storage.md §1.2) ---

	epSetPlacement = endpoint[setPlacementReq, ack]{
		path: "/internal/meta/set-placement",
		serve: func(ctx context.Context, s stores, req setPlacementReq) (ack, error) {
			return accepted, s.SetPlacement(ctx, req.Repo, req.Replicas)
		},
	}
	epGetPlacement = endpoint[repoReq, placementResp]{
		path: "/internal/meta/get-placement",
		serve: func(ctx context.Context, s stores, req repoReq) (placementResp, error) {
			replicas, err := s.GetPlacement(ctx, req.Repo)
			return placementResp{replicas}, err
		},
	}
)

// rpcEndpoints is every meta endpoint; rpcEndpoint lets it hold endpoints
// of different shapes.
type rpcEndpoint interface{ mount(*http.ServeMux, stores) }

var rpcEndpoints = []rpcEndpoint{
	epPutPack, epGetPack, epListPacks, epPackObjects, epDropPack, epStagePack, epCommitPack, epDropStagedPack, epStagedPacks,
	epSetPackNodes, epSetPackGroup, epPackGroup, epLocate,
	epCreateRepo, epGetRepo, epListRepos, epRenameRepo, epBeginRename, epAbortRename,
	epDeleteRepo, epSetForcePush, epSetRepoParent, epSetRepoDescription, epSetRepoOwner,
	epSetDefaultBranch,
	epHooks, epDeleteHook,
	epBranchRules, epBranchRule, epPutBranchRule, epDeleteBranchRule,
	epSetRepoBlob, epGetRepoBlob,
	epLinkPool, epUnlinkPool, epPoolOf, epListPoolMembers, epDeletePoolRecords,
	epTimeline, epCASHead, epEnsureTimeline, epSetTimelineBase, epListTimelines, epListAllTimelines, epListTimelineTips,
	epSetPlacement, epGetPlacement,
}

// MountRPC mounts every meta endpoint under /internal/meta/ on mux.
func MountRPC(mux *http.ServeMux, ms MetaStore) {
	s := stores{MetaStore: ms}
	s.rules, _ = ms.(BranchRuleStore)
	for _, e := range rpcEndpoints {
		e.mount(mux, s)
	}
}

func (e endpoint[Req, Resp]) mount(mux *http.ServeMux, s stores) {
	mux.HandleFunc(e.path, func(w http.ResponseWriter, r *http.Request) {
		var req Req
		if !e.bodyless {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeWireError(w, err)
				return
			}
		}
		resp, err := e.serve(r.Context(), s, req)
		if err != nil {
			writeWireError(w, err)
			return
		}
		writeJSON(w, resp)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// --- errors ---

// ErrBlobNotFound is how a miss crosses the wire. The stores answer
// GetRepoBlob for a repository without the key with (nil, false, nil); an
// RPC has no way to carry that pair, so the refs service words a miss as
// this error and the client reads it back as the pair. The message is "not
// found" because a gateway of an earlier release, which has no code for it,
// still matches on those words.
var ErrBlobNotFound = errors.New("not found")

// wireCodes are the errors that have a name on the wire. The refs service
// writes the first row the error matches, with that status; the client maps
// the code back onto the error, so callers keep errors.Is across the RPC
// (CAS semantics, service.Translate, gitwire guards). An error no row names
// is INTERNAL.
var wireCodes = []struct {
	err    error
	code   string
	status int
}{
	{ErrNonFastForward, "NON_FAST_FORWARD", http.StatusConflict},
	{ErrRepoExists, "REPO_EXISTS", http.StatusConflict},
	{ErrRepoRenamedAway, "REPO_RENAMED_AWAY", http.StatusConflict},
	{ErrRepoNotFound, "REPO_NOT_FOUND", http.StatusNotFound},
	// A fence stands over the name: the write waits, it is not a fault. The
	// hierarchy refusals are the caller's pick — a parent that loops or nests
	// too deep.
	{ErrRepoRenaming, "REPO_RENAMING", http.StatusConflict},
	{ErrRepoCycle, "REPO_PARENT_CYCLE", http.StatusBadRequest},
	{ErrRepoDepth, "REPO_DEPTH", http.StatusBadRequest},
	{ErrTimelineUnknown, "TIMELINE_UNKNOWN", http.StatusNotFound},
	{ErrPackNotFound, "PACK_NOT_FOUND", http.StatusNotFound},
	{ErrPackNotStaged, "PACK_NOT_STAGED", http.StatusConflict},
	{model.ErrObjectNotFound, "OBJECT_NOT_FOUND", http.StatusNotFound},
	{ErrBlobNotFound, "BLOB_NOT_FOUND", http.StatusNotFound},
	{ErrBranchRuleInvalid, "BRANCH_RULE_INVALID", http.StatusBadRequest},
	{errNoStore, "NO_STORE", http.StatusNotImplemented},
}

type wireError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// mapCode turns a code back into the error it names. The refs service words
// an error as its own text, so a message that already begins with the
// sentinel's is not prefixed with it again.
func mapCode(code, message string) error {
	for _, c := range wireCodes {
		if c.code == code {
			if rest, ok := strings.CutPrefix(message, c.err.Error()); ok {
				return fmt.Errorf("%w%s", c.err, rest)
			}
			return fmt.Errorf("%w: %s", c.err, message)
		}
	}
	return fmt.Errorf("refs rpc %s: %s", code, message)
}

// WriteError answers an error envelope. It is exported for the cluster
// surface the refs role mounts next to the meta endpoints.
func WriteError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	var we wireError
	we.Error.Code, we.Error.Message = code, message
	_ = json.NewEncoder(w).Encode(we)
}

// writeWireError names err on the wire: the first code it matches, or
// INTERNAL.
func writeWireError(w http.ResponseWriter, err error) {
	for _, c := range wireCodes {
		if errors.Is(err, c.err) {
			WriteError(w, c.status, c.code, err.Error())
			return
		}
	}
	WriteError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
}
