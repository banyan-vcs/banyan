// Merge requests in the metadata plane (docs/design/merge-requests.md). The
// merge request ledger is cluster state: any gateway with the metadata
// answers, and the reader (the JSON API, the merge path) sits in the same
// process as the writer — no snapshot sync, no cache to kick. MergeRequestStore
// follows TokenRegistry: deliberately NOT part of the MetaStore composite;
// consumers type-assert (meta.(MergeRequestStore)) so remote-meta gateways
// compile unchanged. The branch protection rules live next door
// (branchrules.go).
package meta

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"time"

	gmysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/banyan-vcs/banyan/internal/model"
)

// merge request states: open → merged (terminal, the merge commit is recorded) or
// open → closed → open (reopen; the IID is never reused either way).
const (
	MergeRequestStateOpen   = "open"
	MergeRequestStateMerged = "merged"
	MergeRequestStateClosed = "closed"
)

// ErrMergeRequestUnknown answers lookups of merge requests that do not exist.
var ErrMergeRequestUnknown = errors.New("merge request unknown")

// ErrMergeRequestState is the optimistic-guard failure: the transition expected a
// different state (a concurrent merge/close got there first).
var ErrMergeRequestState = errors.New("merge request state changed")

// ErrMergeRequestInvalid marks store-level validation refusals — client-input
// problems, not server faults, so the JSON surface translates them to
// INVALID_ARG rather than INTERNAL.
var ErrMergeRequestInvalid = errors.New("invalid merge request")

// MergeRequestInfo is one merge request. Identity is (Repo, IID) — the IID is
// allocated per repository, monotonic, and never reused, so merged and
// closed requests keep shareable URLs forever.
type MergeRequestInfo struct {
	Repo        string `json:"repo"`
	IID         int64  `json:"iid" gorm:"column:iid"` // IID would snake-case to "i_id" (the registered trap)
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Source      string `json:"source"` // source branch name
	Target      string `json:"target"` // target branch name
	// Anchor is the directory both branches are read at: "/" for the root
	// repository, a path such as /lib for a subtree's merge request
	// (docs/design/subtree-parity.md §4). Rows predating the column read
	// as "/".
	Anchor      string `json:"anchor"`
	State       string `json:"state"`        // open | merged | closed
	Author      string `json:"author"`       // opening identity (id.User)
	SourceHead  string `json:"source_head"`  // source tip at open time
	MergeCommit string `json:"merge_commit"` // set when merged
	MergedBy    string `json:"merged_by"`    // merging identity, set when merged
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
}

func (m MergeRequestInfo) Valid() error {
	if m.Repo == "" || m.Author == "" {
		return fmt.Errorf("%w: repo and author required", ErrMergeRequestInvalid)
	}
	if m.Anchor != "" && m.Anchor != "/" {
		if _, err := model.ParseAnchorPath(m.Anchor); err != nil {
			return fmt.Errorf("%w: anchor: %v", ErrMergeRequestInvalid, err)
		}
	}
	if m.Source == "" || m.Target == "" || m.Source == m.Target {
		return fmt.Errorf("%w: distinct source and target branches required", ErrMergeRequestInvalid)
	}
	if m.Title == "" {
		return fmt.Errorf("%w: title required", ErrMergeRequestInvalid)
	}
	if m.State != MergeRequestStateOpen && m.State != MergeRequestStateMerged && m.State != MergeRequestStateClosed {
		return fmt.Errorf("%w: state must be open|merged|closed", ErrMergeRequestInvalid)
	}
	return nil
}

// MergeRequestStore manages the merge-request ledger. All methods are safe for
// concurrent use; CreateMergeRequest allocates the per-repo IID under the store's
// serialization (retrying the rare unique-key race), and TransitionMergeRequest is
// the optimistic state gate two racing merges cannot both pass.
type MergeRequestStore interface {
	// CreateMergeRequest stores a new open merge request, filling IID. The caller sets
	// timestamps; the store validates and serializes.
	CreateMergeRequest(ctx context.Context, m MergeRequestInfo) (MergeRequestInfo, error)
	// MergeRequestByIID answers one merge request (ErrMergeRequestUnknown otherwise).
	MergeRequestByIID(ctx context.Context, repo string, iid int64) (MergeRequestInfo, error)
	// ListMergeRequests answers the repo's merge requests, newest IID first; state "" = all.
	ListMergeRequests(ctx context.Context, repo, state string) ([]MergeRequestInfo, error)
	// TransitionMergeRequest applies patch under an optimistic guard: the update
	// lands only when the row's current state is `from` (ErrMergeRequestState
	// otherwise; ErrMergeRequestUnknown for a missing row). patch mutates the stored
	// copy — state, merge_commit, merged_by, timestamps — before the write.
	TransitionMergeRequest(ctx context.Context, repo string, iid int64, from string, patch func(*MergeRequestInfo)) (MergeRequestInfo, error)
	// AddApproval records one approval (idempotent upsert).
	AddApproval(ctx context.Context, repo string, iid int64, user string, at int64) error
	// RemoveApproval drops one approval (idempotent).
	RemoveApproval(ctx context.Context, repo string, iid int64, user string) error
	// ListApprovals answers the merge request's approvers, sorted by name.
	ListApprovals(ctx context.Context, repo string, iid int64) ([]string, error)
	// ListApprovalDetails answers the approvers WITH their timestamps —
	// the discussion timeline's event rows (approval is an event, not just
	// a count), sorted by name.
	ListApprovalDetails(ctx context.Context, repo string, iid int64) ([]MergeRequestApproval, error)
}

// MergeRequestApproval is one recorded approval with its timestamp (the timeline's
// event shape; ListApprovals stays the count-only view the merge gate reads).
type MergeRequestApproval struct {
	User string `json:"user"`
	At   int64  `json:"at"`
}

// --- memory implementation ---

func (m *MemoryMetaStore) CreateMergeRequest(_ context.Context, in MergeRequestInfo) (MergeRequestInfo, error) {
	if in.Anchor == "" {
		in.Anchor = "/" // the root repository, as the column's default says
	}
	if err := in.Valid(); err != nil {
		return MergeRequestInfo{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mergeRequests[in.Repo] == nil {
		m.mergeRequests[in.Repo] = map[int64]*MergeRequestInfo{}
	}
	m.mergeRequestNextIID[in.Repo]++
	in.IID = m.mergeRequestNextIID[in.Repo]
	m.mergeRequests[in.Repo][in.IID] = &in
	return in, nil
}

func (m *MemoryMetaStore) MergeRequestByIID(_ context.Context, repo string, iid int64) (MergeRequestInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mergeRequest, ok := m.mergeRequests[repo][iid]
	if !ok {
		return MergeRequestInfo{}, fmt.Errorf("%w: %s!%d", ErrMergeRequestUnknown, repo, iid)
	}
	return *mergeRequest, nil
}

func (m *MemoryMetaStore) ListMergeRequests(_ context.Context, repo, state string) ([]MergeRequestInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]MergeRequestInfo, 0, len(m.mergeRequests[repo]))
	for _, mergeRequest := range m.mergeRequests[repo] {
		if state == "" || mergeRequest.State == state {
			out = append(out, *mergeRequest)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].IID > out[j].IID })
	return out, nil
}

func (m *MemoryMetaStore) TransitionMergeRequest(_ context.Context, repo string, iid int64, from string, patch func(*MergeRequestInfo)) (MergeRequestInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mergeRequest, ok := m.mergeRequests[repo][iid]
	if !ok {
		return MergeRequestInfo{}, fmt.Errorf("%w: %s!%d", ErrMergeRequestUnknown, repo, iid)
	}
	if mergeRequest.State != from {
		return MergeRequestInfo{}, fmt.Errorf("%w: %s!%d is %s, expected %s", ErrMergeRequestState, repo, iid, mergeRequest.State, from)
	}
	patch(mergeRequest)
	if err := mergeRequest.Valid(); err != nil {
		return MergeRequestInfo{}, err
	}
	return *mergeRequest, nil
}

func (m *MemoryMetaStore) AddApproval(_ context.Context, repo string, iid int64, user string, at int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mergeRequests[repo][iid]; !ok {
		return fmt.Errorf("%w: %s!%d", ErrMergeRequestUnknown, repo, iid)
	}
	if m.mergeRequestApprovals[repo] == nil {
		m.mergeRequestApprovals[repo] = map[int64]map[string]int64{}
	}
	if m.mergeRequestApprovals[repo][iid] == nil {
		m.mergeRequestApprovals[repo][iid] = map[string]int64{}
	}
	m.mergeRequestApprovals[repo][iid][user] = at
	return nil
}

func (m *MemoryMetaStore) RemoveApproval(_ context.Context, repo string, iid int64, user string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mergeRequestApprovals[repo] != nil && m.mergeRequestApprovals[repo][iid] != nil {
		delete(m.mergeRequestApprovals[repo][iid], user)
	}
	return nil
}

func (m *MemoryMetaStore) ListApprovals(_ context.Context, repo string, iid int64) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mergeRequests[repo][iid]; !ok {
		return nil, fmt.Errorf("%w: %s!%d", ErrMergeRequestUnknown, repo, iid)
	}
	users := make([]string, 0, len(m.mergeRequestApprovals[repo][iid]))
	for u := range m.mergeRequestApprovals[repo][iid] {
		users = append(users, u)
	}
	sort.Strings(users)
	return users, nil
}

func (m *MemoryMetaStore) ListApprovalDetails(_ context.Context, repo string, iid int64) ([]MergeRequestApproval, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mergeRequests[repo][iid]; !ok {
		return nil, fmt.Errorf("%w: %s!%d", ErrMergeRequestUnknown, repo, iid)
	}
	out := make([]MergeRequestApproval, 0, len(m.mergeRequestApprovals[repo][iid]))
	for u, at := range m.mergeRequestApprovals[repo][iid] {
		out = append(out, MergeRequestApproval{User: u, At: at})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].User < out[j].User })
	return out, nil
}

// --- SQL implementation (sqlite / mysql / postgres share it) ---

// mergeRequestCreateTries bounds the CreateMergeRequest allocation retry. IID allocation is
// MAX+1 under write serialization, so every retryable failure is a
// concurrent mint that won the race or the lock contention it provokes —
// under bursty contention (eight creators at once, the conformance matrix)
// each loser needs one try per round it loses. The count is the backstop;
// mergeRequestPause is what takes a loser out of the contention.
const mergeRequestCreateTries = 32

// mergeRequestRetryBase and mergeRequestRetryCeiling bound the rest a loser
// takes before its next try: a random spell under the base, doubled once
// per try already lost, never past the ceiling — the spell outgrows a
// try's few round trips within a handful of losses.
const (
	mergeRequestRetryBase    = time.Millisecond
	mergeRequestRetryCeiling = 40 * time.Millisecond
)

// mergeRequestRetrySpread is the upper bound of the rest after lost tries.
// The shift stops at six — past the ceiling on its own — so no count can
// carry it round the integer.
func mergeRequestRetrySpread(lost int) time.Duration {
	return min(mergeRequestRetryBase<<min(lost, 6), mergeRequestRetryCeiling)
}

// mergeRequestPause rests before the next try, for a random spell under
// mergeRequestRetrySpread(lost); ctx ends the rest early. On InnoDB the
// locking read of an empty range is a gap lock, which every creator of
// that range holds at once, and each insert into the range then waits for
// the others' locks — deadlocks, and the rolled-back ones were back at
// once in the same wait. A loser that rests is out of it.
func mergeRequestPause(ctx context.Context, lost int) {
	timer := time.NewTimer(time.Duration(rand.Int64N(int64(mergeRequestRetrySpread(lost)))))
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// mergeRequestAllocationRetryable reports whether a failed CreateMergeRequest try was the
// allocation protocol's own collision and can simply run again: the lost
// MAX+1 race (unique key) or the MVCC lock contention it provokes —
// MySQL deadlock 1213 / lock-wait 1205, PostgreSQL deadlock 40P01 /
// serialization 40001 (the pg unique violation 23505 joins belt-and-braces;
// the translator already maps it to ErrDuplicatedKey).
func mergeRequestAllocationRetryable(err error) bool {
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	var my *gmysql.MySQLError
	if errors.As(err, &my) && (my.Number == 1213 || my.Number == 1205) {
		return true
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "40P01", "40001", "23505":
			return true
		}
	}
	return false
}

// mergeRequestAllocate runs one MAX+1 allocation: a try, and when the try lost
// the race or met the lock contention it provokes, a rest and another try,
// until one succeeds or the tries run out. Both creators go through it, so
// the two cannot drift apart. A failure that is not the protocol's own is
// the caller's at once; a spent budget is an error naming the last cause.
func mergeRequestAllocate(ctx context.Context, what string, tries int, try func() error) error {
	var last error
	for n := 0; n < tries; n++ {
		err := try()
		if err == nil {
			return nil
		}
		if !mergeRequestAllocationRetryable(err) {
			return err
		}
		// lost the MAX+1 race or the lock contention it provokes; recompute,
		// after a rest — back at once is back into the same wait
		last = err
		mergeRequestPause(ctx, n)
	}
	return fmt.Errorf("merge request %s allocation raced %d times, last: %v", what, tries, last)
}

func (s *SQLMetaStore) CreateMergeRequest(ctx context.Context, in MergeRequestInfo) (MergeRequestInfo, error) {
	if in.Anchor == "" {
		in.Anchor = "/" // the root repository, as the column's default says
	}
	if err := in.Valid(); err != nil {
		return MergeRequestInfo{}, err
	}
	err := mergeRequestAllocate(ctx, "iid", mergeRequestCreateTries, func() error {
		var iid int64
		return s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// The highest IID is read under the row lock: two creations in
			// one repo take their numbers in turn.
			q := s.locked(txq(tx).Model(&mergeRequestRow{}).Select("iid").
				Where("repo = ?", in.Repo)).Order("iid DESC").Limit(1)
			if err := q.Scan(&iid).Error; err != nil {
				return err
			}
			in.IID = iid + 1
			return txq(tx).Create(&mergeRequestRow{MergeRequestInfo: in}).Error
		})
	})
	if err != nil {
		return MergeRequestInfo{}, err
	}
	return in, nil
}

func (s *SQLMetaStore) MergeRequestByIID(ctx context.Context, repo string, iid int64) (MergeRequestInfo, error) {
	var row mergeRequestRow
	err := s.orm.WithContext(ctx).Where("repo = ? AND iid = ?", repo, iid).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return MergeRequestInfo{}, fmt.Errorf("%w: %s!%d", ErrMergeRequestUnknown, repo, iid)
	}
	if err != nil {
		return MergeRequestInfo{}, err
	}
	return row.MergeRequestInfo, nil
}

func (s *SQLMetaStore) ListMergeRequests(ctx context.Context, repo, state string) ([]MergeRequestInfo, error) {
	q := s.orm.WithContext(ctx).Model(&mergeRequestRow{}).Where("repo = ?", repo)
	if state != "" {
		q = q.Where("state = ?", state)
	}
	var rows []mergeRequestRow
	if err := q.Order("iid DESC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]MergeRequestInfo, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.MergeRequestInfo)
	}
	return out, nil
}

func (s *SQLMetaStore) TransitionMergeRequest(ctx context.Context, repo string, iid int64, from string, patch func(*MergeRequestInfo)) (MergeRequestInfo, error) {
	var out MergeRequestInfo
	err := s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		q := txq(tx).Where("repo = ? AND iid = ?", repo, iid)
		q = s.locked(q)
		var row mergeRequestRow
		if err := q.Take(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: %s!%d", ErrMergeRequestUnknown, repo, iid)
			}
			return err
		}
		if row.MergeRequestInfo.State != from {
			return fmt.Errorf("%w: %s!%d is %s, expected %s", ErrMergeRequestState, repo, iid, row.MergeRequestInfo.State, from)
		}
		patch(&row.MergeRequestInfo)
		if err := row.MergeRequestInfo.Valid(); err != nil {
			return err
		}
		out = row.MergeRequestInfo
		return txq(tx).Model(&mergeRequestRow{}).Where("repo = ? AND iid = ?", repo, iid).Updates(row.MergeRequestInfo.updates()).Error
	})
	if err != nil {
		return MergeRequestInfo{}, err
	}
	return out, nil
}

func (s *SQLMetaStore) AddApproval(ctx context.Context, repo string, iid int64, user string, at int64) error {
	if _, err := s.MergeRequestByIID(ctx, repo, iid); err != nil {
		return err
	}
	// Upsert by composite key: re-approving moves the timestamp, both legal.
	return s.orm.WithContext(ctx).Clauses(clause.OnConflict{UpdateAll: true}).
		Create(&mergeRequestApprovalRow{Repo: repo, IID: iid, Username: user, ApprovedAt: at}).Error
}

func (s *SQLMetaStore) RemoveApproval(ctx context.Context, repo string, iid int64, user string) error {
	return s.orm.WithContext(ctx).
		Where("repo = ? AND iid = ? AND username = ?", repo, iid, user).
		Delete(&mergeRequestApprovalRow{}).Error
}

func (s *SQLMetaStore) ListApprovals(ctx context.Context, repo string, iid int64) ([]string, error) {
	if _, err := s.MergeRequestByIID(ctx, repo, iid); err != nil {
		return nil, err
	}
	var rows []mergeRequestApprovalRow
	if err := s.orm.WithContext(ctx).Model(&mergeRequestApprovalRow{}).
		Where("repo = ? AND iid = ?", repo, iid).Order("username").Find(&rows).Error; err != nil {
		return nil, err
	}
	users := make([]string, 0, len(rows))
	for _, r := range rows {
		users = append(users, r.Username)
	}
	return users, nil
}

func (s *SQLMetaStore) ListApprovalDetails(ctx context.Context, repo string, iid int64) ([]MergeRequestApproval, error) {
	if _, err := s.MergeRequestByIID(ctx, repo, iid); err != nil {
		return nil, err
	}
	var rows []mergeRequestApprovalRow
	if err := s.orm.WithContext(ctx).Model(&mergeRequestApprovalRow{}).
		Where("repo = ? AND iid = ?", repo, iid).Order("username").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]MergeRequestApproval, 0, len(rows))
	for _, r := range rows {
		out = append(out, MergeRequestApproval{User: r.Username, At: r.ApprovedAt})
	}
	return out, nil
}
