package meta

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/banyan-vcs/banyan/internal/model"
)

// The in-memory store. banyand falls back to it when no metadata backend
// is configured, the integration tests and the bench run on it, and it is
// one backend of the matrix the conformance battery is held against —
// every method here has a twin in the SQL store.

// MemoryMetaStore is the single-node in-memory implementation (M1). WAL semantics
// = atomic reads/writes under one mutex; object writes skip the WAL (CAS idempotent); only head/index commits enter it.
type MemoryMetaStore struct {
	mu                        sync.Mutex
	repos                     map[string]RepoInfo
	packs                     map[string]map[model.OID][]string    // repo → packOID → nodes
	packObjs                  map[string]map[model.OID][]model.OID // repo → packOID → objects
	packGroups                map[string]map[model.OID]packGroup   // repo → packOID → the pack it was cut from
	staged                    map[string]map[model.OID][]string    // repo → staged packOID → nodes (not yet the repository's)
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
	identities                map[string]*Identity                                // provider\x00external id → binding (§19)
	outbox                    map[string]*OutboxItem                              // id → queued notification (§20)
}

func NewMemoryMetaStore() *MemoryMetaStore {
	return &MemoryMetaStore{
		repos:                     map[string]RepoInfo{},
		packs:                     map[string]map[model.OID][]string{},
		packObjs:                  map[string]map[model.OID][]model.OID{},
		packGroups:                map[string]map[model.OID]packGroup{},
		staged:                    map[string]map[model.OID][]string{},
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
		identities:                map[string]*Identity{},
		outbox:                    map[string]*OutboxItem{},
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
	m.packGroups[to], m.packGroups[from] = m.packGroups[from], nil
	delete(m.packGroups, from)
	m.staged[to], m.staged[from] = m.staged[from], nil
	delete(m.staged, from)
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
	delete(m.packGroups, repo)
	delete(m.staged, repo)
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
	// Queued notifications name their repository so a later lookup finds
	// them; the message inside was rendered at enqueue time and stays.
	for _, it := range m.outbox {
		if it.Repo == from {
			it.Repo = to
		}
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
	for id, it := range m.outbox {
		if it.Repo == repo {
			delete(m.outbox, id)
		}
	}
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
	// The same refusal as the SQL store: a pack nobody holds could never be
	// read back, and the object index has no node to name for it.
	if len(nodes) == 0 {
		return fmt.Errorf("putpack %s/%s: no nodes", repo, packOID)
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
		nodes, ok = m.staged[repo][packOID] // readable like any other until it is settled
	}
	if !ok {
		return PackInfo{}, fmt.Errorf("%w: %s/%s", ErrPackNotFound, repo, packOID)
	}
	return m.packInfo(repo, packOID, nodes), nil
}

// packInfo is a live pack's record, its group included. The caller holds
// the lock.
func (m *MemoryMetaStore) packInfo(repo string, packOID model.OID, nodes []string) PackInfo {
	info := PackInfo{PackOID: packOID, Nodes: append([]string(nil), nodes...)}
	if g, ok := m.packGroups[repo][packOID]; ok {
		info.GroupOID, info.GroupSeq = g.group, g.seq
	}
	return info
}

func (m *MemoryMetaStore) ListPacks(_ context.Context, repo string) ([]PackInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []PackInfo
	for packOID, nodes := range m.packs[repo] {
		out = append(out, m.packInfo(repo, packOID, nodes))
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
	delete(m.packGroups[repo], packOID)
	for oid, loc := range m.index[repo] {
		if loc.PackOID == packOID {
			delete(m.index[repo], oid)
		}
	}
	return nil
}

// packGroup is a stored pack's place in the larger pack it was cut from,
// and what it copied in from the pack's other chunks.
type packGroup struct {
	group  model.OID
	seq    int
	copies []byte
}

func (m *MemoryMetaStore) SetPackGroup(_ context.Context, repo string, packOID, group model.OID, seq int, copies []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(repo) {
		return fenceErr(repo)
	}
	if _, ok := m.packs[repo][packOID]; !ok {
		return fmt.Errorf("%w: %s/%s", ErrPackNotFound, repo, packOID)
	}
	if m.packGroups[repo] == nil {
		m.packGroups[repo] = map[model.OID]packGroup{}
	}
	m.packGroups[repo][packOID] = packGroup{group: group, seq: seq, copies: copies}
	return nil
}

func (m *MemoryMetaStore) PackGroup(_ context.Context, repo string, group model.OID) ([]GroupChunk, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []GroupChunk
	for packOID, g := range m.packGroups[repo] {
		if g.group != group {
			continue
		}
		out = append(out, GroupChunk{PackOID: packOID, Seq: g.seq, Copies: g.copies,
			Nodes: append([]string(nil), m.packs[repo][packOID]...)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, nil
}

// StagePack, CommitPack and DropStagedPack are a received pack's quarantine
// (docs/storage/distribution.md §5): the same rules as the SQL store, where
// a staged pack is holders without a pack row.
func (m *MemoryMetaStore) StagePack(_ context.Context, repo string, packOID model.OID, objects []model.OID, nodes []string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(repo) {
		return false, fenceErr(repo)
	}
	if _, ok := m.repos[repo]; !ok {
		return false, fmt.Errorf("%w: %s", ErrRepoNotFound, repo)
	}
	if len(nodes) == 0 {
		return false, fmt.Errorf("stagepack %s/%s: no nodes", repo, packOID)
	}
	if m.staged[repo] == nil {
		m.staged[repo] = map[model.OID][]string{}
	}
	if m.index[repo] == nil {
		m.index[repo] = map[model.OID]ObjectLocation{}
	}
	m.staged[repo][packOID] = append([]string(nil), nodes...)
	for _, oid := range objects {
		if _, ok := m.index[repo][oid]; !ok { // an object already located keeps its row
			m.index[repo][oid] = ObjectLocation{PackOID: packOID, NodeID: nodes[0]}
		}
	}
	return true, nil
}

func (m *MemoryMetaStore) CommitPack(_ context.Context, repo string, packOID model.OID, objects []model.OID) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(repo) {
		return false, fenceErr(repo)
	}
	nodes, stagedNow := m.staged[repo][packOID]
	if !stagedNow {
		// Committed before (the same bytes pushed twice): idempotent, as
		// the pack row is in the SQL store.
		var live bool
		nodes, live = m.packs[repo][packOID]
		if !live || len(nodes) == 0 {
			return false, fmt.Errorf("%w: %s/%s: the staged pack is gone", ErrPackNotFound, repo, packOID)
		}
	}
	for _, oid := range objects {
		// A row at a staged pack takes this one; a row at a live pack stays.
		if loc, has := m.index[repo][oid]; !has || m.isStaged(repo, loc.PackOID) {
			m.index[repo][oid] = ObjectLocation{PackOID: packOID, NodeID: nodes[0]}
		}
	}
	delete(m.staged[repo], packOID)
	if !stagedNow {
		return true, nil
	}
	owned := false
	for _, loc := range m.index[repo] {
		owned = owned || loc.PackOID == packOID
	}
	if !owned {
		// The repository already had every object: nothing names the pack.
		// It is not the repository's, and no longer staged.
		return false, nil
	}
	if m.packs[repo] == nil {
		m.packs[repo] = map[model.OID][]string{}
	}
	if m.packObjs[repo] == nil {
		m.packObjs[repo] = map[model.OID][]model.OID{}
	}
	m.packs[repo][packOID] = nodes
	m.packObjs[repo][packOID] = append([]model.OID(nil), objects...)
	return true, nil
}

// isStaged reports whether a pack is staged and not the repository's. The
// caller holds the lock.
func (m *MemoryMetaStore) isStaged(repo string, packOID model.OID) bool {
	if _, live := m.packs[repo][packOID]; live {
		return false
	}
	_, ok := m.staged[repo][packOID]
	return ok
}

func (m *MemoryMetaStore) DropStagedPack(_ context.Context, repo string, packOID model.OID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenceHit(repo) {
		return fenceErr(repo)
	}
	if _, live := m.packs[repo][packOID]; live {
		return fmt.Errorf("%w: %s/%s", ErrPackNotStaged, repo, packOID)
	}
	delete(m.staged[repo], packOID)
	for oid, loc := range m.index[repo] {
		if loc.PackOID == packOID {
			delete(m.index[repo], oid)
		}
	}
	return nil
}

func (m *MemoryMetaStore) StagedPacks(_ context.Context, repo string) ([]model.OID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []model.OID
	for packOID := range m.staged[repo] {
		out = append(out, packOID)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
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

func (m *MemoryMetaStore) ListTimelineTips(_ context.Context, repo string) ([]model.TimelineTip, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []model.TimelineTip
	for tl, st := range m.timelines[repo] {
		out = append(out, model.TimelineTip{Timeline: tl, Head: st.Head, Base: st.Base})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Anchor != out[j].Anchor {
			return out[i].Anchor < out[j].Anchor
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}
