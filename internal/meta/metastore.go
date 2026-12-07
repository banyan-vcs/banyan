package meta

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/banyan-vcs/banyan/internal/metrics"
	"github.com/banyan-vcs/banyan/internal/model"
)

// The single writer's contention gauge (served at /metrics): every CAS
// rejected with non-fast-forward, counted at the CAS implementations so
// every topology (in-process meta, cluster refs) reports it.
var mCASConflicts = metrics.GetCounter("banyan_cas_conflicts_total",
	"ref CAS attempts rejected with non-fast-forward (contention gauge)")

// MetaStore is the central metadata service interface (docs/storage/storage.md §2.1): a
// composite of four role interfaces, each with its own data shape and access
// pattern, so a backend can swap per block later without gitwire noticing.
// M1 in-memory / M2 SQLite implementations are swappable; callers can't tell.
type MetaStore interface {
	RepoRegistry
	PackRegistry
	ObjectIndex
	TimelineStore
	PlacementStore
	HookRegistry
	RepoBlobStore
	PoolRegistry
}

// HookInfo is one registered receive hook (docs/gateway/git-compat.md §7): an HTTP callback
// evaluated by the serving gateway at push time. Configuration lives in the
// metadata plane so every gateway sees the same hooks — no gateway-local
// state in multi-gateway deployments.
type HookInfo struct {
	ID        string   `json:"id"`                   // operator-chosen stable key (upsert by it)
	Dir       string   `json:"dir"`                  // scope: "" = repo level, "lib" = directory subtree
	Events    []string `json:"events"`               // pre-receive | update | post-receive
	URL       string   `json:"url"`                  // callback target (2xx = allow)
	Secret    string   `json:"secret,omitempty"`     // sent as X-Banyan-Hook-Secret
	TimeoutMS int      `json:"timeout_ms,omitempty"` // 0 = default 10s
}

// Valid hook event names.
var HookEvents = map[string]bool{"pre-receive": true, "update": true, "post-receive": true}

type HookRegistry interface {
	// ListHooks returns the repo's registered hooks (docs/gateway/git-compat.md §7).
	ListHooks(ctx context.Context, repo string) ([]HookInfo, error)
	// SetHook upserts one hook by ID. Validates events/ID shape.
	SetHook(ctx context.Context, repo string, h HookInfo) error
	// DeleteHook removes one hook by ID (missing = no-op).
	DeleteHook(ctx context.Context, repo string, id string) error
}

// RepoBlobStore holds opaque per-repo blobs (the gitaly custom-hooks
// tarballs: banyan's hook plane is the HTTP callback registry, but the
// tarball round-trip keeps backup/restore portable).
type RepoBlobStore interface {
	SetRepoBlob(ctx context.Context, repo, key string, data []byte) error
	// GetRepoBlob answers the stored blob; missing = (nil, false, nil).
	GetRepoBlob(ctx context.Context, repo, key string) ([]byte, bool, error)
}

// PoolInfo records one repository↔object-pool relationship (docs/integration/gitaly-compat.md). A
// repository is a member of at most one pool; the member that seeded the
// pool carries Upstream — the pool's origin in GitLab's fork dedup flow.
type PoolInfo struct {
	Member   string // repository name linked to the pool
	Pool     string // pool repository name (an @pools/ relative path)
	Upstream bool   // member is the pool's origin repository
}

// PoolRegistry tracks object-pool membership (gitaly ObjectPoolService).
// banyan has no alternates: linking materializes shared objects into the
// member, and this registry is the durable record of the relationship.
type PoolRegistry interface {
	// LinkPool upserts the member's pool record (one pool per member).
	LinkPool(ctx context.Context, member, pool string, upstream bool) error
	// UnlinkPool drops the member's pool record; missing = no-op.
	UnlinkPool(ctx context.Context, member string) error
	// PoolOf answers the member's pool; ("", false, nil) when unlinked.
	PoolOf(ctx context.Context, member string) (string, bool, error)
	// ListPoolMembers returns every membership record, member-sorted.
	ListPoolMembers(ctx context.Context) ([]PoolInfo, error)
	// DeletePoolRecords drops every record referencing the pool (member
	// records pointing at it and the pool's own upstream entry).
	DeletePoolRecords(ctx context.Context, pool string) error
}

// Valid is the shape every store insists on before it stores a hook: an
// id that is one token, an http(s) url, known events, a clean dir. The
// hooks endpoint asks it first, to answer a bad hook as the caller's.
func (h HookInfo) Valid() error {
	if h.ID == "" || strings.ContainsAny(h.ID, "/\\ ") {
		return fmt.Errorf("hook id must be a non-empty single token")
	}
	if h.URL == "" || !strings.HasPrefix(h.URL, "http://") && !strings.HasPrefix(h.URL, "https://") {
		return fmt.Errorf("hook url must be http(s)")
	}
	for _, seg := range strings.FieldsFunc(h.Dir, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == "." || seg == ".." {
			return fmt.Errorf("hook dir must be a clean directory path")
		}
	}
	if strings.ContainsAny(h.Dir, "\\") || strings.HasPrefix(h.Dir, "/") || strings.HasSuffix(h.Dir, "/") {
		return fmt.Errorf("hook dir must be a clean directory path (no leading/trailing slash)")
	}
	if len(h.Events) == 0 {
		return fmt.Errorf("hook needs at least one event")
	}
	for _, e := range h.Events {
		if !HookEvents[e] {
			return fmt.Errorf("unknown hook event %q", e)
		}
	}
	return nil
}

// RepoRegistry is the repo table.
type RepoRegistry interface {
	CreateRepo(ctx context.Context, repo string, algo model.HashAlgo) error
	GetRepo(ctx context.Context, repo string) (RepoInfo, error)
	// ListRepos enumerates all repos (CLI repo ls / Gitaly RepositoryService).
	ListRepos(ctx context.Context) ([]RepoInfo, error)
	// RenameRepo renames a repository across the registry (docs/storage/storage.md §6):
	// every repo-keyed row moves in one transaction; the immutable StorageID
	// rides along untouched. Storage-layer moves (named addressing) happen
	// BETWEEN BeginRename and this call — see ObjectService.RenameRepo. The
	// flip also lifts any rename fence covering `from`.
	RenameRepo(ctx context.Context, from, to string) error
	// BeginRename installs the rename fence — the write barrier's reject
	// side (docs/storage/storage.md §6b). While the fence stands, every mutating operation
	// touching either name fails with ErrRepoRenaming, so a concurrent push
	// that started under the old name fails cleanly instead of landing a
	// confirmed-but-invisible write under the name that is about to die.
	// The flip (RenameRepo) or AbortRename lifts it; re-running BeginRename
	// is idempotent and re-installs the same fence after a crash.
	BeginRename(ctx context.Context, from, to string) error
	// AbortRename lifts the fence after a failed or abandoned rename
	// (idempotent; a fence that never existed is a no-op).
	AbortRename(ctx context.Context, from, to string) error
	// DeleteRepo drops every repo-keyed row (repos, timelines, packs,
	// pack_nodes, objects, placement, hooks) in one transaction. Storage
	// bytes are reclaimed separately via ObjectService.DeleteRepo. A missing
	// repo is a successful no-op — deletion is idempotent by contract.
	DeleteRepo(ctx context.Context, repo string) error
	// SetForcePush toggles the repo-level force-push switch (docs/gateway/git-compat.md §6a):
	// off (default) keeps the rollback guard; on, a rewind-shaped subtree
	// update lands and rebuilds the woven views from the new source chains.
	SetForcePush(ctx context.Context, repo string, enabled bool) error
	// SetDefaultBranch changes the advertised HEAD symref target (gitaly
	// CreateRepository default-branch semantics).
	SetDefaultBranch(ctx context.Context, repo string, branch string) error
	// SetRepoParent re-homes a repo in the project hierarchy (docs/design/data-model.md §14):
	// parent "" detaches to a root, otherwise parent must exist and the
	// link must neither cycle (repo at or above parent) nor push the chain
	// past MaxRepoDepth levels. Pure registry metadata — names stay
	// single-segment, so git URLs never change.
	SetRepoParent(ctx context.Context, repo string, parent string) error
	// SetRepoDescription sets the repo's display one-liner (empty clears).
	// Pure display metadata (the repository list truncates it); the repo
	// must exist.
	SetRepoDescription(ctx context.Context, repo string, description string) error
	// SetRepoOwner records who owns the repository (docs/design/branch-protection.md
	// §6): the creator on the creation paths, a transfer later. Ownership is
	// the right to protect the repository — it changes no access. An empty
	// owner clears it; the repo must exist.
	SetRepoOwner(ctx context.Context, repo string, owner string) error
}

// PackRegistry is the central pack table: pack → replica nodes. Packs are
// immutable, so registration is INSERT-ONLY and idempotent (first writer
// wins). GetPack/ListPacks serve cross-node pack fetch and repack.
type PackRegistry interface {
	// PutPack registers a new shard: object → (packOID, nodes), and registers the pack.
	PutPack(ctx context.Context, repo string, packOID model.OID, objects []model.OID, nodes []string) error
	GetPack(ctx context.Context, repo string, packOID model.OID) (PackInfo, error)
	ListPacks(ctx context.Context, repo string) ([]PackInfo, error)
	// PackObjects lists the object set of one pack (repack merge input).
	PackObjects(ctx context.Context, repo string, packOID model.OID) ([]model.OID, error)
	// DropPack unregisters a pack and its object locations (repack old-shard
	// cleanup after the replacement is registered). Crash window between
	// registration and drop leaves duplicate locations — still correct, the
	// next repack cleans up.
	DropPack(ctx context.Context, repo string, packOID model.OID) error
	// SetPackNodes atomically replaces a pack's holder set (reconciler
	// holder swap after re-replication / trim — docs/storage/ha.md §8.3). The pack must
	// already be registered.
	SetPackNodes(ctx context.Context, repo string, packOID model.OID, nodes []string) error
}

// PlacementStore is the per-repo replica target (docs/storage/ha.md §3/§6): 0 or a
// missing row means "use the cluster default". R is adjustable at any time;
// the reconciler converges actual holders toward it.
type PlacementStore interface {
	SetPlacement(ctx context.Context, repo string, replicas int) error
	GetPlacement(ctx context.Context, repo string) (int, error)
}

// ObjectIndex is the global object index (distributed lookup entry,
// docs/storage/storage.md §1.3): batch point lookup oid → (pack, node).
type ObjectIndex interface {
	LocateObjects(ctx context.Context, repo string, oids []model.OID) (map[model.OID]ObjectLocation, error)
}

// TimelineStore is the branch ref-map: (repo, anchor, name) → {head, base}.
// CASHead is the sole serialization point for ref updates.
type TimelineStore interface {
	Timeline(ctx context.Context, tl model.Timeline) (model.TimelineState, error)
	// CASHead advances the head via optimistic lock; an expected mismatch
	// returns ErrNonFastForward. An all-zero next deletes the timeline.
	CASHead(ctx context.Context, tl model.Timeline, expected, next model.OID) error
	// EnsureTimeline idempotent init: creates with (head, base) when absent
	// (before a subtree timeline's first push, its head is the projection head; base records the fork point).
	EnsureTimeline(ctx context.Context, tl model.Timeline, head, base model.OID) error
	// SetTimelineBase advances the recorded fork point of an existing
	// timeline (explicit-rebase bookkeeping, docs/design/data-model.md §12: after a subtree
	// sync the local chain sits on the current projection, so the weave's
	// local zone shrinks to exactly the rebased locals). An unknown timeline
	// returns ErrTimelineUnknown.
	SetTimelineBase(ctx context.Context, tl model.Timeline, base model.OID) error
	ListTimelines(ctx context.Context, repo string, anchor model.AnchorPath) ([]model.Timeline, error)
	// ListAllTimelines enumerates every timeline of the repo across anchors
	// (root view materialization input, docs/design/data-model.md §13).
	ListAllTimelines(ctx context.Context, repo string) ([]model.Timeline, error)
}

// RepoStateReader is the read-only repository state the authorization policy
// consults for the protected-branch rule's first-push exception
// (docs/gateway/authorization.md §2b): the repo row names the default
// branch, and a repository with no timeline yet has no commit to protect.
// Consumers type-assert, the way they do for UserStore and MemberStore; a
// metadata plane without it keeps the rule admin-only.
type RepoStateReader interface {
	GetRepo(ctx context.Context, repo string) (RepoInfo, error)
	ListAllTimelines(ctx context.Context, repo string) ([]model.Timeline, error)
}

// RecordOwner reports whether the repository record names user as its
// owner — the record half of the repository-owner question
// (docs/design/branch-protection.md §6); the member ledger answers the
// other half where it is wired. An unknown repository or a read that fails
// answers false.
func RecordOwner(ctx context.Context, rs RepoStateReader, user, repo string) bool {
	if user == "" {
		return false
	}
	info, err := rs.GetRepo(ctx, repo)
	return err == nil && info.Owner != "" && info.Owner == user
}

// ObjectLocation is one global-index location record.
type ObjectLocation struct {
	PackOID model.OID `json:"pack"`
	NodeID  string    `json:"node"`
}

// PackInfo is one central-pack record.
type PackInfo struct {
	PackOID model.OID `json:"pack_oid"`
	Nodes   []string  `json:"nodes"` // holder node IDs, sorted
}

// RepoInfo is repo registration info.
type RepoInfo struct {
	ID            string         `json:"id"`
	Algo          model.HashAlgo `json:"algo"`
	DefaultBranch string         `json:"default_branch"`
	// StorageID is the immutable per-repo storage identity (docs/storage/storage.md §6):
	// hashed addressing derives its opaque on-disk key from it, so renames
	// never move data. Empty only for rows predating the column.
	StorageID string `json:"storage_id,omitempty"`
	// ForcePush is the repo-level force-push switch (docs/gateway/git-compat.md §6a): off
	// (default) keeps the subtree rollback guard; on, rewind-shaped subtree
	// updates land and rebuild the woven views.
	ForcePush bool `json:"force_push,omitempty"`
	// Parent is the project-hierarchy link (docs/design/data-model.md §14): the parent
	// repo's name, empty for a root. Organizational metadata only — a child
	// is a full repository at its own single-segment name, not a namespaced
	// path, so clone URLs and refnames are untouched by the tree.
	Parent string `json:"parent,omitempty"`
	// Description is the free-form one-liner the repository list shows
	// (truncated in the UI). Pure display metadata, never parsed.
	Description string `json:"description,omitempty"`
	// Owner is the repository owner (docs/design/branch-protection.md §6):
	// who created it, or whoever they transferred it to. Empty for
	// repositories that predate the field or were created without an
	// identity. The field grants the right to protect the repository and
	// changes no access. It rides the public JSON and the cluster wire
	// alike, as the contract's `owner`.
	Owner string `json:"owner,omitempty"`
}

// DefaultBranchName answers the advertised default branch: the row's own
// name, or model.DefaultBranch when it never set one.
func (r RepoInfo) DefaultBranchName() string {
	if r.DefaultBranch == "" {
		return model.DefaultBranch
	}
	return r.DefaultBranch
}

// ErrNonFastForward mirrors git push non-fast-forward (docs/design/data-model.md §4.3).
var ErrNonFastForward = fmt.Errorf("non-fast-forward: timeline head moved")

// ErrRepoNotFound / ErrTimelineUnknown / ErrPackNotFound / ErrRepoRenaming.
var (
	ErrRepoNotFound = fmt.Errorf("repo not found")
	// ErrRepoExists: the name is taken — by a repository, or by a rename
	// that has it as its target.
	ErrRepoExists      = fmt.Errorf("repo already exists")
	ErrTimelineUnknown = fmt.Errorf("timeline unknown")
	ErrPackNotFound    = fmt.Errorf("pack not found")
	// ErrRepoRenaming: a rename fence covers this name (docs/storage/storage.md §6b) — the
	// caller retries; pushes surface it as a retryable failure so the client
	// re-negotiates under the settled name.
	ErrRepoRenaming = fmt.Errorf("repo rename in progress")
	// ErrRepoRenamedAway: this name was retired by a completed rename (its
	// tombstone stands) — creating under it would ack pushes into a fresh,
	// disconnected repository. The name recycles when the renamed-to repo is
	// deleted.
	ErrRepoRenamedAway = fmt.Errorf("repo name retired by rename")
	// ErrRepoCycle: the prospective parent link would loop (the repo sits at
	// or above its own parent) — refused before the write.
	ErrRepoCycle = fmt.Errorf("repo parent cycle")
	// ErrRepoDepth: linking under that parent would push the chain past
	// MaxRepoDepth levels.
	ErrRepoDepth = fmt.Errorf("repo nesting too deep")
)

// MaxRepoDepth bounds the project-hierarchy chain (roots sit at level 0, a
// child one deeper). Organizational trees in practice stay single-digit;
// the bound keeps cycle checks and path rendering cheap and deterministic.
const MaxRepoDepth = 16

// ValidateReparent checks a prospective hierarchy link repo→parent before
// the write: parent "" is always legal (detach to root), otherwise parent
// must exist, must not be repo itself, must not sit below repo (cycle), and
// the resulting chain must stay within MaxRepoDepth. parentOf resolves a
// repo's current parent (ok=false: no such repo) — callers hold whatever
// lock or transaction makes the walk consistent with the write.
func ValidateReparent(repo, parent string, parentOf func(name string) (string, bool)) error {
	if parent == "" {
		return nil
	}
	if parent == repo {
		return fmt.Errorf("%w: %s under itself", ErrRepoCycle, repo)
	}
	seen := map[string]bool{repo: true}
	depth := 0
	for cur := parent; cur != ""; {
		if seen[cur] {
			return fmt.Errorf("%w: %s is below %s", ErrRepoCycle, parent, repo)
		}
		seen[cur] = true
		depth++ // cur is one level deeper than its own parent
		next, ok := parentOf(cur)
		if !ok {
			return fmt.Errorf("%w: %s", ErrRepoNotFound, cur)
		}
		cur = next
	}
	// parent sits at level `depth`; repo as its child would be depth+1.
	if depth+1 > MaxRepoDepth {
		return fmt.Errorf("%w: more than %d levels under a root", ErrRepoDepth, MaxRepoDepth)
	}
	return nil
}

// MemoryMetaStore is the single-node in-memory implementation (M1). WAL semantics
// = atomic reads/writes under one mutex; object writes skip the WAL (CAS idempotent); only head/index commits enter it.
type MemoryMetaStore struct {
	mu                        sync.Mutex
	repos                     map[string]RepoInfo
	packs                     map[string]map[model.OID][]string    // repo → packOID → nodes
	packObjs                  map[string]map[model.OID][]model.OID // repo → packOID → objects
	index                     map[string]map[model.OID]ObjectLocation
	timelines                 map[string]map[model.Timeline]model.TimelineState
	placements                map[string]int                                      // repo → replica target (0 = cluster default)
	hooks                     map[string]map[string]HookInfo                      // repo → hook ID → registration
	repoBlobs                 map[string]map[string][]byte                        // repo → blob key → bytes (gitaly custom-hooks)
	pools                     map[string]PoolInfo                                 // member repo → pool record
	renames                   map[string]string                                   // fence: from → to (rename in flight, docs/storage/storage.md §6b)
	retired                   map[string]string                                   // tombstone: from → to (rename completed)
	tokens                    map[string]TokenInfo                                // sha256 → token (docs/gateway/authorization.md §6)
	subtreeRules              map[string]map[string][]string                      // repo → anchor path → allowed users (docs/gateway/authorization.md §8)
	mergeRequests             map[string]map[int64]*MergeRequestInfo              // repo → iid → merge request (docs/design/merge-requests.md)
	mergeRequestNextIID       map[string]int64                                    // repo → last allocated merge request IID
	mergeRequestApprovals     map[string]map[int64]map[string]int64               // repo → iid → user → approved-at
	branchRules               map[string]map[branchRuleKey]BranchRule             // repo → (anchor, branch) → protection rule
	mergeRequestComments      map[string]map[int64]map[int64]*MergeRequestComment // repo → iid → id → discussion entry
	mergeRequestNextCommentID map[string]int64                                    // repo\x00iid → last allocated comment ID
	groups                    map[string]*GroupInfo                               // name → group (docs/design/data-model.md §15)
	repoGroups                map[string]string                                   // repo → group name
	groupMembers              map[string]map[string]*Member                       // group → user → member (docs/design/data-model.md §16)
	repoMembers               map[string]map[string]*Member                       // repo → user → direct member
	sshKeys                   map[string]*SSHKey                                  // fingerprint → user key (§17)
	users                     map[string]*User                                    // name → account (§18)
}

func NewMemoryMetaStore() *MemoryMetaStore {
	return &MemoryMetaStore{
		repos:                     map[string]RepoInfo{},
		packs:                     map[string]map[model.OID][]string{},
		packObjs:                  map[string]map[model.OID][]model.OID{},
		index:                     map[string]map[model.OID]ObjectLocation{},
		timelines:                 map[string]map[model.Timeline]model.TimelineState{},
		placements:                map[string]int{},
		repoBlobs:                 map[string]map[string][]byte{},
		hooks:                     map[string]map[string]HookInfo{},
		tokens:                    map[string]TokenInfo{},
		pools:                     map[string]PoolInfo{},
		renames:                   map[string]string{},
		retired:                   map[string]string{},
		subtreeRules:              map[string]map[string][]string{},
		mergeRequests:             map[string]map[int64]*MergeRequestInfo{},
		mergeRequestNextIID:       map[string]int64{},
		mergeRequestApprovals:     map[string]map[int64]map[string]int64{},
		branchRules:               map[string]map[branchRuleKey]BranchRule{},
		mergeRequestComments:      map[string]map[int64]map[int64]*MergeRequestComment{},
		mergeRequestNextCommentID: map[string]int64{},
		groups:                    map[string]*GroupInfo{},
		groupMembers:              map[string]map[string]*Member{},
		repoMembers:               map[string]map[string]*Member{},
		sshKeys:                   map[string]*SSHKey{},
		users:                     map[string]*User{},
		repoGroups:                map[string]string{},
	}
}

// fenceHit reports whether a rename fence covers the name (either side of an
// in-flight rename). Callers hold m.mu.
func (m *MemoryMetaStore) fenceHit(name string) bool {
	if _, ok := m.renames[name]; ok {
		return true
	}
	for _, to := range m.renames {
		if to == name {
			return true
		}
	}
	return false
}

// fenceErr is the fenced-mutation rejection (callers hold m.mu and have
// already confirmed the hit).
func fenceErr(name string) error {
	return fmt.Errorf("%w: %s", ErrRepoRenaming, name)
}

func (m *MemoryMetaStore) CreateRepo(_ context.Context, repo string, algo model.HashAlgo) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(repo) {
		return fenceErr(repo)
	}
	// Rename tombstone (docs/storage/storage.md §6b): a retired name must not be
	// resurrected — a late push under it would ack into a fresh,
	// disconnected repository.
	if to, ok := m.retired[repo]; ok {
		return fmt.Errorf("%w: %s was renamed to %s", ErrRepoRenamedAway, repo, to)
	}
	if _, exists := m.repos[repo]; exists {
		return fmt.Errorf("%w: %s", ErrRepoExists, repo)
	}
	m.repos[repo] = RepoInfo{ID: repo, Algo: algo, DefaultBranch: "main", StorageID: NewStorageID()}
	return nil
}

// BeginRename installs the fence (docs/storage/storage.md §6b). Fail-fast checks — source
// exists, target free, no overlapping rename — run here so a doomed rename
// never blocks the repo.
func (m *MemoryMetaStore) BeginRename(_ context.Context, from, to string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.repos[from]; !ok {
		return fmt.Errorf("%w: %s", ErrRepoNotFound, from)
	}
	if _, exists := m.repos[to]; exists {
		return fmt.Errorf("%w: %s", ErrRepoExists, to)
	}
	// Idempotent re-install of the SAME fence (rename re-run after a crash);
	// only a DIFFERENT overlapping rename is refused.
	if cur, ok := m.renames[from]; ok {
		if cur == to {
			return nil
		}
		return fenceErr(from + "->" + to)
	}
	for _, dst := range m.renames {
		if dst == from || dst == to {
			return fenceErr(from + "->" + to)
		}
	}
	m.renames[from] = to
	return nil
}

func (m *MemoryMetaStore) AbortRename(_ context.Context, from, to string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.renames[from] == to {
		delete(m.renames, from)
	}
	return nil
}

func (m *MemoryMetaStore) GetRepo(_ context.Context, repo string) (RepoInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	info, ok := m.repos[repo]
	if !ok {
		return RepoInfo{}, fmt.Errorf("%w: %s", ErrRepoNotFound, repo)
	}
	return info, nil
}

func (m *MemoryMetaStore) RenameRepo(_ context.Context, from, to string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	info, ok := m.repos[from]
	if !ok {
		return fmt.Errorf("%w: %s", ErrRepoNotFound, from)
	}
	if _, exists := m.repos[to]; exists {
		return fmt.Errorf("%w: %s", ErrRepoExists, to)
	}
	delete(m.repos, from)
	m.repos[to] = info
	m.packs[to], m.packs[from] = m.packs[from], nil
	delete(m.packs, from)
	m.packObjs[to], m.packObjs[from] = m.packObjs[from], nil
	delete(m.packObjs, from)
	m.index[to], m.index[from] = m.index[from], nil
	delete(m.index, from)
	m.timelines[to], m.timelines[from] = m.timelines[from], nil
	delete(m.timelines, from)
	if p, ok := m.placements[from]; ok {
		m.placements[to] = p
		delete(m.placements, from)
	}
	if h, ok := m.hooks[from]; ok {
		m.hooks[to] = h
		delete(m.hooks, from)
	}
	if r, ok := m.subtreeRules[from]; ok {
		m.subtreeRules[to] = r
		delete(m.subtreeRules, from)
	}
	if b, ok := m.repoBlobs[from]; ok {
		m.repoBlobs[to] = b
		delete(m.repoBlobs, from)
	}
	m.moveRepoRows(from, to)
	// Children follow the renamed parent: the hierarchy link is name-keyed,
	// so the flip retargets it in the same critical section.
	for name, info := range m.repos {
		if info.Parent == from {
			info.Parent = to
			m.repos[name] = info
		}
	}
	if p, ok := m.pools[from]; ok {
		p.Member = to
		m.pools[to] = p
		delete(m.pools, from)
	}
	// The flip retires the fence into a tombstone: mutations under `to` are
	// legal from here, while re-creating `from` stays refused (a late push
	// under the dead name must not ack into a disconnected fresh repo).
	// Tombstones pointing at the old name retarget to the new one — the
	// hazard chain follows the data.
	delete(m.renames, from)
	m.retired[from] = to
	for name, dst := range m.retired {
		if dst == from && name != from {
			m.retired[name] = to
		}
	}
	return nil
}

// DeleteRepo drops every repo-keyed row. Missing = no-op (idempotent).
func (m *MemoryMetaStore) DeleteRepo(_ context.Context, repo string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(repo) {
		return fenceErr(repo)
	}
	// Deleting a parent re-homes its children one level up (to the deleted
	// repo's own parent) — directory semantics, the tree stays connected
	// instead of sprouting roots that point at a vanished name.
	orphanTo := ""
	if info, ok := m.repos[repo]; ok {
		orphanTo = info.Parent
	}
	delete(m.repos, repo)
	for name, info := range m.repos {
		if info.Parent == repo {
			info.Parent = orphanTo
			m.repos[name] = info
		}
	}
	delete(m.packs, repo)
	delete(m.packObjs, repo)
	delete(m.index, repo)
	delete(m.timelines, repo)
	delete(m.placements, repo)
	delete(m.hooks, repo)
	delete(m.repoBlobs, repo)
	delete(m.subtreeRules, repo)
	m.dropRepoRows(repo)
	// A deleted repo leaves its pool (as member) and takes its pool records
	// with it (as pool): members of a vanished pool become unlinked.
	delete(m.pools, repo)
	for member, p := range m.pools {
		if p.Pool == repo {
			delete(m.pools, member)
		}
	}
	// Deletion retires the name for real: tombstones blocking older names
	// (retired into this repo) lift — the recycled name is creatable again.
	delete(m.retired, repo)
	for name, dst := range m.retired {
		if dst == repo {
			delete(m.retired, name)
		}
	}
	return nil
}

// moveRepoRows carries what the optional stores keep by repository name:
// the merge requests with their discussion, approvals and ID counters, the
// branch rules, the group label and the member table. Callers hold m.mu.
// The stored copies name their repository and are rewritten: a merge
// request listed under the new name says so, as it would from SQL.
func (m *MemoryMetaStore) moveRepoRows(from, to string) {
	if mrs, ok := m.mergeRequests[from]; ok {
		for _, mr := range mrs {
			mr.Repo = to
		}
		m.mergeRequests[to] = mrs
		delete(m.mergeRequests, from)
	}
	if n, ok := m.mergeRequestNextIID[from]; ok {
		m.mergeRequestNextIID[to] = n
		delete(m.mergeRequestNextIID, from)
	}
	if approvals, ok := m.mergeRequestApprovals[from]; ok {
		m.mergeRequestApprovals[to] = approvals
		delete(m.mergeRequestApprovals, from)
	}
	if threads, ok := m.mergeRequestComments[from]; ok {
		for _, thread := range threads {
			for _, c := range thread {
				c.Repo = to
			}
		}
		m.mergeRequestComments[to] = threads
		delete(m.mergeRequestComments, from)
	}
	for key, n := range m.mergeRequestNextCommentID {
		if iid, ok := strings.CutPrefix(key, from+"\x00"); ok {
			m.mergeRequestNextCommentID[to+"\x00"+iid] = n
			delete(m.mergeRequestNextCommentID, key)
		}
	}
	if rules, ok := m.branchRules[from]; ok {
		for key, rule := range rules {
			rule.Repo = to
			rules[key] = rule
		}
		m.branchRules[to] = rules
		delete(m.branchRules, from)
	}
	if g, ok := m.repoGroups[from]; ok {
		m.repoGroups[to] = g
		delete(m.repoGroups, from)
	}
	if members, ok := m.repoMembers[from]; ok {
		m.repoMembers[to] = members
		delete(m.repoMembers, from)
	}
}

// dropRepoRows removes what moveRepoRows carries. Callers hold m.mu.
func (m *MemoryMetaStore) dropRepoRows(repo string) {
	delete(m.mergeRequests, repo)
	delete(m.mergeRequestNextIID, repo)
	delete(m.mergeRequestApprovals, repo)
	delete(m.mergeRequestComments, repo)
	for key := range m.mergeRequestNextCommentID {
		if strings.HasPrefix(key, repo+"\x00") {
			delete(m.mergeRequestNextCommentID, key)
		}
	}
	delete(m.branchRules, repo)
	delete(m.repoGroups, repo)
	delete(m.repoMembers, repo)
}

func (m *MemoryMetaStore) ListRepos(_ context.Context) ([]RepoInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]RepoInfo, 0, len(m.repos))
	for _, info := range m.repos {
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (m *MemoryMetaStore) SetForcePush(_ context.Context, repo string, enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(repo) {
		return fenceErr(repo)
	}
	info, ok := m.repos[repo]
	if !ok {
		return fmt.Errorf("%w: %s", ErrRepoNotFound, repo)
	}
	info.ForcePush = enabled
	m.repos[repo] = info
	return nil
}

func (m *MemoryMetaStore) SetDefaultBranch(_ context.Context, repo string, branch string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(repo) {
		return fenceErr(repo)
	}
	info, ok := m.repos[repo]
	if !ok {
		return fmt.Errorf("%w: %s", ErrRepoNotFound, repo)
	}
	info.DefaultBranch = branch
	m.repos[repo] = info
	return nil
}

// SetRepoParent re-homes a repo in the hierarchy (docs/design/data-model.md §14): cycle and
// depth checks run under the same lock as the write, so a concurrent link
// can't slip a loop between validation and commit.
func (m *MemoryMetaStore) SetRepoParent(_ context.Context, repo string, parent string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(repo) {
		return fenceErr(repo)
	}
	if _, ok := m.repos[repo]; !ok {
		return fmt.Errorf("%w: %s", ErrRepoNotFound, repo)
	}
	if err := ValidateReparent(repo, parent, func(name string) (string, bool) {
		info, ok := m.repos[name]
		return info.Parent, ok
	}); err != nil {
		return err
	}
	info := m.repos[repo]
	info.Parent = parent
	m.repos[repo] = info
	return nil
}

// SetRepoDescription sets the display one-liner under the store lock.
func (m *MemoryMetaStore) SetRepoDescription(_ context.Context, repo string, description string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(repo) {
		return fenceErr(repo)
	}
	if _, ok := m.repos[repo]; !ok {
		return fmt.Errorf("%w: %s", ErrRepoNotFound, repo)
	}
	info := m.repos[repo]
	info.Description = description
	m.repos[repo] = info
	return nil
}

// SetRepoOwner records the repository owner under the store lock.
func (m *MemoryMetaStore) SetRepoOwner(_ context.Context, repo string, owner string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(repo) {
		return fenceErr(repo)
	}
	if _, ok := m.repos[repo]; !ok {
		return fmt.Errorf("%w: %s", ErrRepoNotFound, repo)
	}
	info := m.repos[repo]
	info.Owner = owner
	m.repos[repo] = info
	return nil
}

func (m *MemoryMetaStore) ListHooks(_ context.Context, repo string) ([]HookInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []HookInfo
	for _, h := range m.hooks[repo] {
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (m *MemoryMetaStore) SetHook(_ context.Context, repo string, h HookInfo) error {
	if err := h.Valid(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(repo) {
		return fenceErr(repo)
	}
	if _, ok := m.repos[repo]; !ok {
		return fmt.Errorf("%w: %s", ErrRepoNotFound, repo)
	}
	if m.hooks[repo] == nil {
		m.hooks[repo] = map[string]HookInfo{}
	}
	m.hooks[repo][h.ID] = h
	return nil
}

func (m *MemoryMetaStore) DeleteHook(_ context.Context, repo, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(repo) {
		return fenceErr(repo)
	}
	if m.hooks[repo] != nil {
		delete(m.hooks[repo], id)
	}
	return nil
}

func (m *MemoryMetaStore) SetRepoBlob(_ context.Context, repo, key string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(repo) {
		return fenceErr(repo)
	}
	if m.repoBlobs[repo] == nil {
		m.repoBlobs[repo] = map[string][]byte{}
	}
	m.repoBlobs[repo][key] = append([]byte(nil), data...)
	return nil
}

func (m *MemoryMetaStore) GetRepoBlob(_ context.Context, repo, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.repoBlobs[repo][key]
	if !ok {
		return nil, false, nil
	}
	return append([]byte(nil), data...), true, nil
}

func (m *MemoryMetaStore) LinkPool(_ context.Context, member, pool string, upstream bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(member) || m.fenceHit(pool) {
		return fenceErr(member)
	}
	m.pools[member] = PoolInfo{Member: member, Pool: pool, Upstream: upstream}
	return nil
}

func (m *MemoryMetaStore) UnlinkPool(_ context.Context, member string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(member) {
		return fenceErr(member)
	}
	delete(m.pools, member)
	return nil
}

func (m *MemoryMetaStore) PoolOf(_ context.Context, member string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.pools[member]
	return p.Pool, ok, nil
}

func (m *MemoryMetaStore) ListPoolMembers(_ context.Context) ([]PoolInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]PoolInfo, 0, len(m.pools))
	for _, p := range m.pools {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Member < out[j].Member })
	return out, nil
}

func (m *MemoryMetaStore) DeletePoolRecords(_ context.Context, pool string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(pool) {
		return fenceErr(pool)
	}
	for member, p := range m.pools {
		if p.Pool == pool {
			delete(m.pools, member)
		}
	}
	return nil
}

func (m *MemoryMetaStore) PutPack(_ context.Context, repo string, packOID model.OID, objects []model.OID, nodes []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(repo) {
		return fenceErr(repo)
	}
	if _, ok := m.repos[repo]; !ok {
		return fmt.Errorf("%w: %s", ErrRepoNotFound, repo)
	}
	if m.packs[repo] == nil {
		m.packs[repo] = map[model.OID][]string{}
	}
	if m.index[repo] == nil {
		m.index[repo] = map[model.OID]ObjectLocation{}
	}
	m.packs[repo][packOID] = nodes
	if m.packObjs[repo] == nil {
		m.packObjs[repo] = map[model.OID][]model.OID{}
	}
	m.packObjs[repo][packOID] = append([]model.OID(nil), objects...)
	for _, oid := range objects {
		m.index[repo][oid] = ObjectLocation{PackOID: packOID, NodeID: nodes[0]}
	}
	return nil
}

func (m *MemoryMetaStore) LocateObjects(_ context.Context, repo string, oids []model.OID) (map[model.OID]ObjectLocation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[model.OID]ObjectLocation{}
	idx := m.index[repo]
	for _, oid := range oids {
		if loc, ok := idx[oid]; ok {
			out[oid] = loc
		}
	}
	return out, nil
}

func (m *MemoryMetaStore) GetPack(_ context.Context, repo string, packOID model.OID) (PackInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	nodes, ok := m.packs[repo][packOID]
	if !ok {
		return PackInfo{}, fmt.Errorf("%w: %s/%s", ErrPackNotFound, repo, packOID)
	}
	return PackInfo{PackOID: packOID, Nodes: append([]string(nil), nodes...)}, nil
}

func (m *MemoryMetaStore) ListPacks(_ context.Context, repo string) ([]PackInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []PackInfo
	for packOID, nodes := range m.packs[repo] {
		out = append(out, PackInfo{PackOID: packOID, Nodes: append([]string(nil), nodes...)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PackOID < out[j].PackOID })
	return out, nil
}

func (m *MemoryMetaStore) PackObjects(_ context.Context, repo string, packOID model.OID) ([]model.OID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	objs, ok := m.packObjs[repo][packOID]
	if !ok {
		return nil, fmt.Errorf("%w: %s/%s", ErrPackNotFound, repo, packOID)
	}
	return append([]model.OID(nil), objs...), nil
}

func (m *MemoryMetaStore) DropPack(_ context.Context, repo string, packOID model.OID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(repo) {
		return fenceErr(repo)
	}
	if _, ok := m.packs[repo][packOID]; !ok {
		return fmt.Errorf("%w: %s/%s", ErrPackNotFound, repo, packOID)
	}
	delete(m.packs[repo], packOID)
	delete(m.packObjs[repo], packOID)
	for oid, loc := range m.index[repo] {
		if loc.PackOID == packOID {
			delete(m.index[repo], oid)
		}
	}
	return nil
}

func (m *MemoryMetaStore) SetPackNodes(_ context.Context, repo string, packOID model.OID, nodes []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(repo) {
		return fenceErr(repo)
	}
	if _, ok := m.packs[repo][packOID]; !ok {
		return fmt.Errorf("%w: %s/%s", ErrPackNotFound, repo, packOID)
	}
	m.packs[repo][packOID] = append([]string(nil), nodes...)
	for oid, loc := range m.index[repo] {
		if loc.PackOID == packOID && len(nodes) > 0 {
			m.index[repo][oid] = ObjectLocation{PackOID: packOID, NodeID: nodes[0]}
		}
	}
	return nil
}

func (m *MemoryMetaStore) SetPlacement(_ context.Context, repo string, replicas int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(repo) {
		return fenceErr(repo)
	}
	if _, ok := m.repos[repo]; !ok {
		return fmt.Errorf("%w: %s", ErrRepoNotFound, repo)
	}
	m.placements[repo] = replicas
	return nil
}

func (m *MemoryMetaStore) GetPlacement(_ context.Context, repo string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.repos[repo]; !ok {
		return 0, fmt.Errorf("%w: %s", ErrRepoNotFound, repo)
	}
	return m.placements[repo], nil
}

func (m *MemoryMetaStore) Timeline(_ context.Context, tl model.Timeline) (model.TimelineState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.timelines[tl.Repo][tl]; ok {
		return s, nil
	}
	return model.TimelineState{}, ErrTimelineUnknown
}

func (m *MemoryMetaStore) CASHead(_ context.Context, tl model.Timeline, expected, next model.OID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(tl.Repo) {
		return fenceErr(tl.Repo)
	}
	expected = expected.NormalizeZero()
	next = next.NormalizeZero()
	if m.timelines[tl.Repo] == nil {
		m.timelines[tl.Repo] = map[model.Timeline]model.TimelineState{}
	}
	cur := m.timelines[tl.Repo][tl]
	if cur.Head != expected {
		mCASConflicts.With().Inc()
		return ErrNonFastForward
	}
	if next == "" {
		// ref deletion: zeroing the head removes the timeline entry.
		delete(m.timelines[tl.Repo], tl)
		return nil
	}
	m.timelines[tl.Repo][tl] = model.TimelineState{Head: next, Base: cur.Base}
	return nil
}

func (m *MemoryMetaStore) ListTimelines(_ context.Context, repo string, anchor model.AnchorPath) ([]model.Timeline, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []model.Timeline
	for tl := range m.timelines[repo] {
		if tl.Anchor == anchor {
			out = append(out, tl)
		}
	}
	// Map order is random per process — sorted output keeps ref
	// advertisements (and every test reading them) deterministic, matching
	// the SQL backends' ORDER BY name.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Anchor < out[j].Anchor
	})
	return out, nil
}

func (m *MemoryMetaStore) EnsureTimeline(_ context.Context, tl model.Timeline, head, base model.OID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(tl.Repo) {
		return fenceErr(tl.Repo)
	}
	if m.timelines[tl.Repo] == nil {
		m.timelines[tl.Repo] = map[model.Timeline]model.TimelineState{}
	}
	if _, exists := m.timelines[tl.Repo][tl]; exists {
		return nil // already exists (incl. locally committed): don't overwrite
	}
	m.timelines[tl.Repo][tl] = model.TimelineState{Head: head, Base: base}
	return nil
}

func (m *MemoryMetaStore) SetTimelineBase(_ context.Context, tl model.Timeline, base model.OID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(tl.Repo) {
		return fenceErr(tl.Repo)
	}
	st, ok := m.timelines[tl.Repo][tl]
	if !ok {
		return ErrTimelineUnknown
	}
	m.timelines[tl.Repo][tl] = model.TimelineState{Head: st.Head, Base: base}
	return nil
}

func (m *MemoryMetaStore) ListAllTimelines(_ context.Context, repo string) ([]model.Timeline, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []model.Timeline
	for tl := range m.timelines[repo] {
		out = append(out, tl)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Anchor != out[j].Anchor {
			return out[i].Anchor < out[j].Anchor
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}
