package meta

import (
	"context"
	"fmt"
	"strings"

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
	// SetPackGroup records that a pack is the seq-th chunk of the pack named
	// by group — the blocks a pack too large to store whole was cut into
	// (docs/storage/distribution.md §4.2) — with the chunk's copy record:
	// what it copied in from the pack's other chunks, in the cutter's
	// encoding. The pack must be the repository's: a staged one has no row
	// to carry it.
	SetPackGroup(ctx context.Context, repo string, packOID, group model.OID, seq int, copies []byte) error
	// PackGroup lists the chunks of one group in their order, each with its
	// holders and its copy record. A group the repository does not know
	// answers an empty list.
	PackGroup(ctx context.Context, repo string, group model.OID) ([]GroupChunk, error)

	// StagePack places a received pack where every request can read it and
	// no maintenance touches it (docs/storage/distribution.md §5): its
	// holders are recorded and its objects are located, but the pack is not
	// one of the repository's — ListPacks does not name it, so repack,
	// replication and trimming leave it alone — until CommitPack or
	// DropStagedPack settles it. An object the repository already locates
	// keeps its row: a pack that is dropped later must not take a live
	// location with it. staged answers false when the pack was registered
	// outright instead — a refs service from before staging knows no other
	// way, and the caller then settles nothing.
	StagePack(ctx context.Context, repo string, packOID model.OID, objects []model.OID, nodes []string) (staged bool, err error)
	// CommitPack makes a staged pack one of the repository's. Objects of the
	// pack whose row still points at a staged pack take this pack instead —
	// a staged pack can be dropped, and a ref about to land must not name
	// its objects — and rows that point at the repository's own packs stay.
	// owned reports whether any row names the pack afterwards. A pack every
	// object of which the repository already had owns none: the registry
	// keeps nothing of it — not the repository's, no longer staged — and the
	// caller takes its bytes back. A pack that was dropped answers
	// ErrPackNotFound; one committed already is left as it is and owns.
	CommitPack(ctx context.Context, repo string, packOID model.OID, objects []model.OID) (owned bool, err error)
	// DropStagedPack forgets a staged pack: its holders and the object rows
	// that point at it. Those rows name objects no pack of the repository
	// has — CommitPack moved the rest — so nothing left behind loses a
	// location. A pack that is the repository's is refused (ErrPackNotStaged):
	// a ref may name it.
	DropStagedPack(ctx context.Context, repo string, packOID model.OID) error
	// StagedPacks lists the packs staged and not yet committed or dropped.
	StagedPacks(ctx context.Context, repo string) ([]model.OID, error)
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
	// ListTimelineTips is ListAllTimelines with each timeline's state: the
	// heads, bases and markers a view reads, in one call. Order is the
	// same (anchor, then name).
	ListTimelineTips(ctx context.Context, repo string) ([]model.TimelineTip, error)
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
	// GroupOID names the pack this one was cut from, and GroupSeq is its
	// place in that pack; both are zero for a pack stored whole.
	GroupOID model.OID `json:"group_oid,omitempty"`
	GroupSeq int       `json:"group_seq,omitempty"`
}

// GroupChunk is one chunk of a block group as a clone reads it: its place
// in the pack it was cut from, its holders, and what it copied in.
type GroupChunk struct {
	PackOID model.OID `json:"pack_oid"`
	Seq     int       `json:"seq"`
	Nodes   []string  `json:"nodes"`
	Copies  []byte    `json:"copies,omitempty"`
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
	// ErrPackNotStaged: DropStagedPack met a pack that is the repository's.
	ErrPackNotStaged = fmt.Errorf("pack is not staged")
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
