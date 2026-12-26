package meta

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/banyan-vcs/banyan/internal/clusterauth"
	"github.com/banyan-vcs/banyan/internal/model"
)

// The client half of the meta RPC (docs/storage/ha.md §2). The endpoints,
// their request shapes and the error table they answer with are in wire.go,
// shared with the refs role that serves them.

// NodeInfo is one storage node as seen through the refs health table.
type NodeInfo struct {
	ID    string `json:"id"`
	Addr  string `json:"addr"` // host:port of the node's internal listener
	State string `json:"state"`
}

// RefsClient talks to the refs service: the meta RPC and its health surface.
type RefsClient struct {
	BaseURL string
	// Token is the credential the refs service asks of every caller on
	// that surface (internal/clusterauth); it rides each request.
	Token clusterauth.Token
	HTTP  *http.Client
}

func NewRefsClient(base string) *RefsClient {
	return &RefsClient{BaseURL: strings.TrimSuffix(base, "/"), HTTP: &http.Client{Timeout: 30 * time.Second}}
}

// post sends one request and decodes the answer. An answer that is neither
// a 200 nor an error envelope comes back as a statusError.
func (c *RefsClient) post(ctx context.Context, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c.Token.Sign(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var we wireError
		if err := json.NewDecoder(resp.Body).Decode(&we); err == nil && we.Error.Code != "" {
			return mapCode(we.Error.Code, we.Error.Message)
		}
		return &statusError{path: path, status: resp.StatusCode}
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// rpc posts one endpoint's request and decodes the answer the endpoint
// gives. A failed call answers the zero value, never half of an answer.
func rpc[Req, Resp any](ctx context.Context, c *RefsClient, e endpoint[Req, Resp], in Req) (Resp, error) {
	var out Resp
	if err := c.post(ctx, e.path, in, &out); err != nil {
		var zero Resp
		return zero, err
	}
	return out, nil
}

// statusError is an answer that carried no error envelope: a refs service
// of an earlier release, or a proxy in between. Only the status crossed.
type statusError struct {
	path   string
	status int
}

func (e *statusError) Error() string {
	return fmt.Sprintf("refs rpc %s: status %d", e.path, e.status)
}

// answered reports whether err is an envelope-less answer with that status.
func answered(err error, status int) bool {
	var se *statusError
	return errors.As(err, &se) && se.status == status
}

// Heartbeat registers or refreshes one storage node in the refs health
// table (docs/storage/ha.md §3); the node calls it on its own interval.
func (c *RefsClient) Heartbeat(ctx context.Context, nodeID, addr string) error {
	return c.post(ctx, "/internal/heartbeat", struct {
		NodeID string `json:"node_id"`
		Addr   string `json:"addr"`
	}{nodeID, addr}, nil)
}

// HealthyNodes lists storage nodes currently eligible for placement.
func (c *RefsClient) HealthyNodes(ctx context.Context) ([]NodeInfo, error) {
	var out struct {
		Nodes []NodeInfo `json:"nodes"`
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/internal/health/nodes", nil)
	if err != nil {
		return nil, err
	}
	c.Token.Sign(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("refs health: status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out.Nodes, nil
}

// GetPlacement reads a repo's replica target (0 = cluster default).
func (c *RefsClient) GetPlacement(ctx context.Context, repo string) (int, error) {
	out, err := rpc(ctx, c, epGetPlacement, repoReq{repo})
	return out.Replicas, err
}

// --- RemoteMeta: MetaStore over the refs RPC ---

// RemoteMeta is the gateway's MetaStore (docs/storage/ha.md §4): writes and strong
// reads go to the refs service; the interface is unchanged so gitwire, the
// service layer and the view engine never learn about the split.
type RemoteMeta struct {
	Refs *RefsClient
}

// A gateway role answers the branch-rule store over the wire as well: every
// enforcement point reads the rules at the write, so a gateway that kept
// none would protect nothing (docs/design/branch-protection.md §1). The
// store stays apart from MetaStore — a store without rules still satisfies
// it.
var (
	_ MetaStore       = (*RemoteMeta)(nil)
	_ BranchRuleStore = (*RemoteMeta)(nil)
)

// HealthyNodes exposes the cluster health view through the MetaStore seam
// (service.ClusterNodes type-asserts for it).
func (m *RemoteMeta) HealthyNodes(ctx context.Context) ([]NodeInfo, error) {
	return m.Refs.HealthyNodes(ctx)
}

// --- repo registry ---

func (m *RemoteMeta) CreateRepo(ctx context.Context, repo string, algo model.HashAlgo) error {
	_, err := rpc(ctx, m.Refs, epCreateRepo, createRepoReq{repo, algo})
	return err
}

func (m *RemoteMeta) GetRepo(ctx context.Context, repo string) (RepoInfo, error) {
	out, err := rpc(ctx, m.Refs, epGetRepo, repoReq{repo})
	return out.Repo, err
}

func (m *RemoteMeta) ListRepos(ctx context.Context) ([]RepoInfo, error) {
	out, err := rpc(ctx, m.Refs, epListRepos, empty{})
	return out.Repos, err
}

// RenameRepo flips the registry on the refs service (docs/storage/storage.md §6). Storage-
// layer moves (named addressing) have already happened at the caller — the
// refs service never touches pack bytes. The flip lifts the fence installed
// by BeginRename in the same registry transaction.
func (m *RemoteMeta) RenameRepo(ctx context.Context, from, to string) error {
	_, err := rpc(ctx, m.Refs, epRenameRepo, renameReq{from, to})
	return err
}

// BeginRename installs the rename fence on the refs service (write barrier
// phase 1, docs/storage/storage.md §6b) — mutations under either name fail with
// ErrRepoRenaming until the flip or AbortRename.
func (m *RemoteMeta) BeginRename(ctx context.Context, from, to string) error {
	_, err := rpc(ctx, m.Refs, epBeginRename, renameReq{from, to})
	return err
}

// AbortRename lifts the fence on the refs service (idempotent).
func (m *RemoteMeta) AbortRename(ctx context.Context, from, to string) error {
	_, err := rpc(ctx, m.Refs, epAbortRename, renameReq{from, to})
	return err
}

// DeleteRepo drops every repo-keyed registry row on the refs service.
// Storage bytes have already been reclaimed at the caller.
func (m *RemoteMeta) DeleteRepo(ctx context.Context, repo string) error {
	_, err := rpc(ctx, m.Refs, epDeleteRepo, repoReq{repo})
	return err
}

// SetRepoParent re-homes a repo in the hierarchy on the refs service
// (docs/design/data-model.md §14) — cycle and depth checks live in the
// authoritative store, like every other registry invariant.
func (m *RemoteMeta) SetRepoParent(ctx context.Context, repo string, parent string) error {
	_, err := rpc(ctx, m.Refs, epSetRepoParent, setRepoParentReq{repo, parent})
	return err
}

// SetRepoDescription sets the display one-liner on the refs service.
func (m *RemoteMeta) SetRepoDescription(ctx context.Context, repo string, description string) error {
	_, err := rpc(ctx, m.Refs, epSetRepoDescription, setRepoDescriptionReq{repo, description})
	return err
}

// SetRepoOwner records the repository owner on the refs service.
func (m *RemoteMeta) SetRepoOwner(ctx context.Context, repo string, owner string) error {
	_, err := rpc(ctx, m.Refs, epSetRepoOwner, setRepoOwnerReq{repo, owner})
	return err
}

// SetDefaultBranch changes the advertised HEAD symref target (gitaly
// CreateRepository default-branch semantics).
func (m *RemoteMeta) SetDefaultBranch(ctx context.Context, repo string, branch string) error {
	_, err := rpc(ctx, m.Refs, epSetDefaultBranch, setDefaultBranchReq{repo, branch})
	return err
}

// SetForcePush toggles the repo-level force-push switch (docs/gateway/git-compat.md §6a).
func (m *RemoteMeta) SetForcePush(ctx context.Context, repo string, enabled bool) error {
	_, err := rpc(ctx, m.Refs, epSetForcePush, setForcePushReq{repo, enabled})
	return err
}

// --- receive hooks (docs/gateway/git-compat.md §7) ---

// ListHooks fetches the repo's receive-hook registry. The hooks endpoint
// answers a list or an ack by what the request carries, so only the caller
// knows which shape to decode.
func (m *RemoteMeta) ListHooks(ctx context.Context, repo string) ([]HookInfo, error) {
	var out hooksResp
	if err := m.Refs.post(ctx, epHooks.path, hooksReq{Repo: repo}, &out); err != nil {
		return nil, err
	}
	return out.Hooks, nil
}

func (m *RemoteMeta) SetHook(ctx context.Context, repo string, h HookInfo) error {
	return m.Refs.post(ctx, epHooks.path, hooksReq{Repo: repo, Hook: &h}, nil)
}

func (m *RemoteMeta) DeleteHook(ctx context.Context, repo, id string) error {
	_, err := rpc(ctx, m.Refs, epDeleteHook, deleteHookReq{repo, id})
	return err
}

// --- branch rules: kept on the refs service, read at every write ---

func (m *RemoteMeta) PutBranchRule(ctx context.Context, r BranchRule) error {
	_, err := rpc(ctx, m.Refs, epPutBranchRule, putRuleReq{r})
	return err
}

func (m *RemoteMeta) BranchRules(ctx context.Context, repo string) ([]BranchRule, error) {
	out, err := rpc(ctx, m.Refs, epBranchRules, repoReq{repo})
	return out.Rules, err
}

// BranchRuleOf reads one rule. An empty anchor is the root, as the store reads it.
func (m *RemoteMeta) BranchRuleOf(ctx context.Context, repo string, anchor model.AnchorPath, branch string) (BranchRule, bool, error) {
	out, err := rpc(ctx, m.Refs, epBranchRule, ruleKey{repo, anchor, branch})
	return out.Rule, out.Has, err
}

func (m *RemoteMeta) DeleteBranchRule(ctx context.Context, repo string, anchor model.AnchorPath, branch string) error {
	_, err := rpc(ctx, m.Refs, epDeleteBranchRule, ruleKey{repo, anchor, branch})
	return err
}

// --- repository blobs ---

func (m *RemoteMeta) SetRepoBlob(ctx context.Context, repo, key string, data []byte) error {
	_, err := rpc(ctx, m.Refs, epSetRepoBlob, setRepoBlobReq{repo, key, data})
	return err
}

func (m *RemoteMeta) GetRepoBlob(ctx context.Context, repo, key string) ([]byte, bool, error) {
	out, err := rpc(ctx, m.Refs, epGetRepoBlob, repoBlobReq{repo, key})
	// A miss is an answer. A refs service of an earlier release worded it as
	// a plain 404.
	if errors.Is(err, ErrBlobNotFound) || answered(err, http.StatusNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return out.Data, true, nil
}

// --- object pools ---

func (m *RemoteMeta) LinkPool(ctx context.Context, member, pool string, upstream bool) error {
	_, err := rpc(ctx, m.Refs, epLinkPool, linkPoolReq{member, pool, upstream})
	return err
}

func (m *RemoteMeta) UnlinkPool(ctx context.Context, member string) error {
	_, err := rpc(ctx, m.Refs, epUnlinkPool, memberReq{member})
	return err
}

func (m *RemoteMeta) PoolOf(ctx context.Context, member string) (string, bool, error) {
	out, err := rpc(ctx, m.Refs, epPoolOf, memberReq{member})
	return out.Pool, out.Linked, err
}

func (m *RemoteMeta) ListPoolMembers(ctx context.Context) ([]PoolInfo, error) {
	out, err := rpc(ctx, m.Refs, epListPoolMembers, empty{})
	return out.Members, err
}

func (m *RemoteMeta) DeletePoolRecords(ctx context.Context, pool string) error {
	_, err := rpc(ctx, m.Refs, epDeletePoolRecords, poolReq{pool})
	return err
}

// --- central packs ---

func (m *RemoteMeta) PutPack(ctx context.Context, repo string, packOID model.OID, objects []model.OID, nodes []string) error {
	_, err := rpc(ctx, m.Refs, epPutPack, putPackReq{packReq{repo, packOID}, objects, nodes})
	return err
}

func (m *RemoteMeta) GetPack(ctx context.Context, repo string, packOID model.OID) (PackInfo, error) {
	out, err := rpc(ctx, m.Refs, epGetPack, packReq{repo, packOID})
	return out.Pack, err
}

func (m *RemoteMeta) ListPacks(ctx context.Context, repo string) ([]PackInfo, error) {
	out, err := rpc(ctx, m.Refs, epListPacks, repoReq{repo})
	return out.Packs, err
}

func (m *RemoteMeta) PackObjects(ctx context.Context, repo string, packOID model.OID) ([]model.OID, error) {
	out, err := rpc(ctx, m.Refs, epPackObjects, packReq{repo, packOID})
	return out.Objects, err
}

func (m *RemoteMeta) DropPack(ctx context.Context, repo string, packOID model.OID) error {
	_, err := rpc(ctx, m.Refs, epDropPack, packReq{repo, packOID})
	return err
}

// StagePack stages a received pack. A refs service from before staging has
// no such endpoint: for it the pack is registered outright, as every pack
// used to be, and staged answers false — the caller settles nothing.
// Gateways upgrade before refs (docs/storage/ha.md §9), so pushes go
// through here until refs follows.
func (m *RemoteMeta) StagePack(ctx context.Context, repo string, packOID model.OID, objects []model.OID, nodes []string) (bool, error) {
	_, err := rpc(ctx, m.Refs, epStagePack, putPackReq{packReq{repo, packOID}, objects, nodes})
	if err == nil {
		return true, nil
	}
	if !answered(err, http.StatusNotFound) {
		return false, err
	}
	return false, m.PutPack(ctx, repo, packOID, objects, nodes)
}

func (m *RemoteMeta) CommitPack(ctx context.Context, repo string, packOID model.OID, objects []model.OID) (bool, error) {
	out, err := rpc(ctx, m.Refs, epCommitPack, commitPackReq{packReq{repo, packOID}, objects})
	return out.Owned, err
}

func (m *RemoteMeta) DropStagedPack(ctx context.Context, repo string, packOID model.OID) error {
	_, err := rpc(ctx, m.Refs, epDropStagedPack, packReq{repo, packOID})
	return err
}

func (m *RemoteMeta) StagedPacks(ctx context.Context, repo string) ([]model.OID, error) {
	out, err := rpc(ctx, m.Refs, epStagedPacks, repoReq{repo})
	if answered(err, http.StatusNotFound) {
		return nil, nil // a refs service from before staging has none
	}
	return out.Objects, err
}

func (m *RemoteMeta) SetPackNodes(ctx context.Context, repo string, packOID model.OID, nodes []string) error {
	_, err := rpc(ctx, m.Refs, epSetPackNodes, setPackNodesReq{packReq{repo, packOID}, nodes})
	return err
}

func (m *RemoteMeta) SetPackGroup(ctx context.Context, repo string, packOID, group model.OID, seq int, copies []byte) error {
	_, err := rpc(ctx, m.Refs, epSetPackGroup, setPackGroupReq{packReq{repo, packOID}, group, seq, copies})
	if answered(err, http.StatusNotFound) {
		return nil // a refs service from before block groups has no endpoint
	}
	return err
}

func (m *RemoteMeta) PackGroup(ctx context.Context, repo string, group model.OID) ([]GroupChunk, error) {
	out, err := rpc(ctx, m.Refs, epPackGroup, packGroupReq{repo, group})
	if answered(err, http.StatusNotFound) {
		return nil, nil // a refs service from before block groups has no endpoint
	}
	return out.Chunks, err
}

func (m *RemoteMeta) LocateObjects(ctx context.Context, repo string, oids []model.OID) (map[model.OID]ObjectLocation, error) {
	out, err := rpc(ctx, m.Refs, epLocate, locateReq{repo, oids})
	return out.Found, err
}

// --- timelines ---

func (m *RemoteMeta) Timeline(ctx context.Context, tl model.Timeline) (model.TimelineState, error) {
	return rpc(ctx, m.Refs, epTimeline, tl)
}

func (m *RemoteMeta) CASHead(ctx context.Context, tl model.Timeline, expected, next model.OID) error {
	_, err := rpc(ctx, m.Refs, epCASHead, casHeadReq{
		timelineKey{tl.Repo, tl.Anchor, tl.Name},
		string(expected.NormalizeZero()), string(next.NormalizeZero()),
	})
	return err
}

func (m *RemoteMeta) EnsureTimeline(ctx context.Context, tl model.Timeline, head, base model.OID) error {
	_, err := rpc(ctx, m.Refs, epEnsureTimeline, ensureTimelineReq{
		timelineKey{tl.Repo, tl.Anchor, tl.Name}, string(head), string(base),
	})
	return err
}

func (m *RemoteMeta) SetTimelineBase(ctx context.Context, tl model.Timeline, base model.OID) error {
	_, err := rpc(ctx, m.Refs, epSetTimelineBase, setTimelineBaseReq{
		timelineKey{tl.Repo, tl.Anchor, tl.Name}, string(base),
	})
	return err
}

func (m *RemoteMeta) ListTimelines(ctx context.Context, repo string, anchor model.AnchorPath) ([]model.Timeline, error) {
	out, err := rpc(ctx, m.Refs, epListTimelines, listTimelinesReq{repo, anchor})
	return out.Timelines, err
}

func (m *RemoteMeta) ListAllTimelines(ctx context.Context, repo string) ([]model.Timeline, error) {
	out, err := rpc(ctx, m.Refs, epListAllTimelines, repoReq{repo})
	return out.Timelines, err
}

func (m *RemoteMeta) ListTimelineTips(ctx context.Context, repo string) ([]model.TimelineTip, error) {
	out, err := rpc(ctx, m.Refs, epListTimelineTips, repoReq{repo})
	if err == nil {
		return out.Timelines, nil
	}
	if !answered(err, http.StatusNotFound) {
		return nil, err
	}
	// A refs service from before the endpoint has the answer only the long
	// way: name every timeline, then read each one. Upgrading gateways
	// before refs goes through here until refs follows.
	return m.timelineTipsOneByOne(ctx, repo)
}

func (m *RemoteMeta) timelineTipsOneByOne(ctx context.Context, repo string) ([]model.TimelineTip, error) {
	all, err := m.ListAllTimelines(ctx, repo)
	if err != nil {
		return nil, err
	}
	out := make([]model.TimelineTip, 0, len(all))
	for _, tl := range all {
		st, terr := m.Timeline(ctx, tl)
		if errors.Is(terr, ErrTimelineUnknown) {
			continue // gone between the two reads: it is not in the listing now
		}
		if terr != nil {
			return nil, terr
		}
		out = append(out, model.TimelineTip{Timeline: tl, Head: st.Head, Base: st.Base})
	}
	return out, nil
}

// --- placement ---

func (m *RemoteMeta) SetPlacement(ctx context.Context, repo string, replicas int) error {
	_, err := rpc(ctx, m.Refs, epSetPlacement, setPlacementReq{repo, replicas})
	return err
}

// GetPlacement reads a repo's replica target (0 = cluster default).
func (m *RemoteMeta) GetPlacement(ctx context.Context, repo string) (int, error) {
	out, err := rpc(ctx, m.Refs, epGetPlacement, repoReq{repo})
	return out.Replicas, err
}

// EncodeIdxHeader packs idx bytes into a header value (storage PUT path).
func EncodeIdxHeader(idx []byte) string {
	if len(idx) == 0 {
		return ""
	}
	return base64.StdEncoding.EncodeToString(idx)
}
