package meta

// merge request + branch-rule store conformance (docs/design/merge-requests.md): the
// same battery on every backend, per the swappability contract. The IID
// allocation and the optimistic TransitionMergeRequest gate are the two behaviors the
// merge path leans on — both must be identical across mem/sqlite/mysql/pg.
import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	gmysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

func TestMergeRequestStoreConformance(t *testing.T) {
	for name, o := range metaOpeners() {
		t.Run(name, func(t *testing.T) {
			ms, done := o(t)
			defer done()
			st, ok := ms.(MergeRequestStore)
			if !ok {
				t.Fatalf("backend %s does not implement MergeRequestStore", name)
			}
			ctx := context.Background()

			// --- IID allocation: per repo, monotonic ---
			m1, err := st.CreateMergeRequest(ctx, MergeRequestInfo{Repo: "r", Title: "one", Source: "feat", Target: "main",
				State: MergeRequestStateOpen, Author: "alice", SourceHead: "a1", CreatedAt: 1, UpdatedAt: 1})
			if err != nil || m1.IID != 1 {
				t.Fatalf("create 1: iid=%d err=%v", m1.IID, err)
			}
			m2, err := st.CreateMergeRequest(ctx, MergeRequestInfo{Repo: "r", Title: "two", Source: "feat2", Target: "main",
				State: MergeRequestStateOpen, Author: "bob", SourceHead: "b1", CreatedAt: 2, UpdatedAt: 2})
			if err != nil || m2.IID != 2 {
				t.Fatalf("create 2: iid=%d err=%v", m2.IID, err)
			}
			other, err := st.CreateMergeRequest(ctx, MergeRequestInfo{Repo: "r2", Title: "other", Source: "x", Target: "main",
				State: MergeRequestStateOpen, Author: "carol", SourceHead: "c1", CreatedAt: 3, UpdatedAt: 3})
			if err != nil || other.IID != 1 {
				t.Fatalf("create other repo: iid=%d err=%v", other.IID, err)
			}

			// Invalid input bounces before any write.
			if _, err := st.CreateMergeRequest(ctx, MergeRequestInfo{Repo: "r", Source: "same", Target: "same", State: MergeRequestStateOpen, Author: "a", Title: "t"}); err == nil {
				t.Fatal("source == target must be rejected")
			}

			// --- lookup ---
			got, err := st.MergeRequestByIID(ctx, "r", 1)
			if err != nil || got.Title != "one" || got.Author != "alice" {
				t.Fatalf("by iid: %+v err=%v", got, err)
			}
			if _, err := st.MergeRequestByIID(ctx, "r", 99); !errors.Is(err, ErrMergeRequestUnknown) {
				t.Fatalf("unknown mergeRequest: %v", err)
			}

			// --- listing: state filter, newest IID first ---
			list, err := st.ListMergeRequests(ctx, "r", MergeRequestStateOpen)
			if err != nil || len(list) != 2 || list[0].IID != 2 || list[1].IID != 1 {
				t.Fatalf("list open: %+v err=%v", list, err)
			}
			if list, err = st.ListMergeRequests(ctx, "r", ""); err != nil || len(list) != 2 {
				t.Fatalf("list all: %+v err=%v", list, err)
			}

			// --- optimistic transition: one racer wins ---
			merged, err := st.TransitionMergeRequest(ctx, "r", 1, MergeRequestStateOpen, func(m *MergeRequestInfo) {
				m.State = MergeRequestStateMerged
				m.MergeCommit = "mc1"
				m.MergedBy = "carol"
				m.UpdatedAt = 9
			})
			if err != nil || merged.MergeCommit != "mc1" || merged.MergedBy != "carol" {
				t.Fatalf("merge transition: %+v err=%v", merged, err)
			}
			if _, err := st.TransitionMergeRequest(ctx, "r", 1, MergeRequestStateOpen, func(m *MergeRequestInfo) { m.State = MergeRequestStateMerged }); !errors.Is(err, ErrMergeRequestState) {
				t.Fatalf("second merge must lose the race: %v", err)
			}
			if _, err := st.TransitionMergeRequest(ctx, "r", 404, MergeRequestStateOpen, func(m *MergeRequestInfo) {}); !errors.Is(err, ErrMergeRequestUnknown) {
				t.Fatalf("unknown transition: %v", err)
			}
			// Reopen keeps the IID forever (shareable URLs).
			if _, err := st.TransitionMergeRequest(ctx, "r", 1, MergeRequestStateMerged, func(m *MergeRequestInfo) { m.State = MergeRequestStateClosed }); err != nil {
				t.Fatalf("close after merge: %v", err)
			}

			// --- approvals ---
			if err := st.AddApproval(ctx, "r", 2, "carol", 5); err != nil {
				t.Fatalf("approve: %v", err)
			}
			if err := st.AddApproval(ctx, "r", 2, "bob", 4); err != nil {
				t.Fatalf("approve 2: %v", err)
			}
			if err := st.AddApproval(ctx, "r", 2, "carol", 6); err != nil { // idempotent upsert
				t.Fatalf("re-approve: %v", err)
			}
			users, err := st.ListApprovals(ctx, "r", 2)
			if err != nil || len(users) != 2 || users[0] != "bob" || users[1] != "carol" {
				t.Fatalf("approvals: %v err=%v", users, err)
			}
			if err := st.RemoveApproval(ctx, "r", 2, "bob"); err != nil {
				t.Fatalf("un-approve: %v", err)
			}
			if err := st.RemoveApproval(ctx, "r", 2, "bob"); err != nil { // idempotent
				t.Fatalf("un-approve again: %v", err)
			}
			if users, err = st.ListApprovals(ctx, "r", 2); err != nil || len(users) != 1 || users[0] != "carol" {
				t.Fatalf("approvals after removal: %v err=%v", users, err)
			}
			if err := st.AddApproval(ctx, "r", 99, "x", 1); !errors.Is(err, ErrMergeRequestUnknown) {
				t.Fatalf("approve unknown mergeRequest: %v", err)
			}

			// --- concurrent creation: the IID allocation is serialized under
			// the store's own lock — every racer gets a distinct, positive IID
			// (the SQL store exercises its unique-key retry here). ---
			const racers = 8
			var wg sync.WaitGroup
			iids := make([]int64, racers)
			rerrs := make([]error, racers)
			for i := 0; i < racers; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					m, err := st.CreateMergeRequest(ctx, MergeRequestInfo{Repo: "race", Title: "r", Source: fmt.Sprintf("s%d", i),
						Target: "main", State: MergeRequestStateOpen, Author: "a", CreatedAt: 1, UpdatedAt: 1})
					iids[i], rerrs[i] = m.IID, err
				}(i)
			}
			wg.Wait()
			seen := map[int64]bool{}
			for i := 0; i < racers; i++ {
				if rerrs[i] != nil {
					t.Fatalf("racer %d: %v", i, rerrs[i])
				}
				if iids[i] < 1 || seen[iids[i]] {
					t.Fatalf("racer %d: iid %d invalid or duplicated", i, iids[i])
				}
				seen[iids[i]] = true
			}
		})
	}
}

// A loser of the MAX+1 race rests before its next try: the bound doubles
// with the tries already lost and never passes the ceiling.
func TestMergeRequestRetrySpread(t *testing.T) {
	for lost, want := range map[int]time.Duration{
		0: time.Millisecond, 1: 2 * time.Millisecond, 5: 32 * time.Millisecond,
		6: mergeRequestRetryCeiling, 40: mergeRequestRetryCeiling,
		// counts a shift would carry round the integer stay at the ceiling
		59: mergeRequestRetryCeiling, 63: mergeRequestRetryCeiling, 100: mergeRequestRetryCeiling,
	} {
		if got := mergeRequestRetrySpread(lost); got != want {
			t.Fatalf("spread after %d lost: %v, want %v", lost, got, want)
		}
	}
	// Both ways out of a rest return — on its own, and at once on a dead
	// context (the bound itself is the spread's, asserted above).
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	mergeRequestPause(context.Background(), 4)
	mergeRequestPause(ctx, 20)
	if took := time.Since(start); took > time.Second {
		t.Fatalf("rests took %v", took)
	}
}

// The allocation protocol both creators run: a try that lost the race is run
// again after a rest, a failure that is not the protocol's own is the
// caller's at once, and a spent budget is an error that names the last cause.
// Driven with injected failures — the sqlite leg never loses a race, so the
// conformance battery alone leaves the retry path to the MySQL and
// PostgreSQL legs.
func TestMergeRequestAllocateTriesAgainAfterALostRace(t *testing.T) {
	lost := map[string]error{
		"unique key":       gorm.ErrDuplicatedKey,
		"mysql deadlock":   &gmysql.MySQLError{Number: 1213},
		"mysql lock wait":  &gmysql.MySQLError{Number: 1205},
		"pg deadlock":      &pgconn.PgError{Code: "40P01"},
		"pg serialization": &pgconn.PgError{Code: "40001"},
		"pg unique":        &pgconn.PgError{Code: "23505"},
	}
	for name, cause := range lost {
		// one, two and three lost rounds before the try that lands
		for lostTries := 1; lostTries <= 3; lostTries++ {
			calls := 0
			err := mergeRequestAllocate(context.Background(), "iid", mergeRequestCreateTries, func() error {
				calls++
				if calls <= lostTries {
					return cause
				}
				return nil
			})
			if err != nil || calls != lostTries+1 {
				t.Fatalf("%s, %d lost: err=%v after %d tries", name, lostTries, err, calls)
			}
		}
	}

	// a failure that is not the protocol's own is the caller's, at once
	boom := errors.New("connection reset by peer")
	calls := 0
	err := mergeRequestAllocate(context.Background(), "iid", mergeRequestCreateTries, func() error {
		calls++
		return boom
	})
	if !errors.Is(err, boom) || calls != 1 {
		t.Fatalf("a foreign failure: err=%v after %d tries", err, calls)
	}

	// the budget spent: the count and the last cause
	last := &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}
	calls = 0
	err = mergeRequestAllocate(context.Background(), "comment id", mergeRequestCommentCreateTries, func() error {
		calls++
		return last
	})
	if err == nil ||
		!strings.Contains(err.Error(), fmt.Sprintf("merge request comment id allocation raced %d times, last:", mergeRequestCommentCreateTries)) ||
		!strings.Contains(err.Error(), "SQLSTATE 40P01") || calls != mergeRequestCommentCreateTries {
		t.Fatalf("budget spent: err=%v after %d tries", err, calls)
	}

	// a dead context ends every rest: this budget goes in no time at all
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	calls = 0
	err = mergeRequestAllocate(ctx, "iid", 256, func() error {
		calls++
		return gorm.ErrDuplicatedKey
	})
	if err == nil || calls != 256 || time.Since(start) > 2*time.Second {
		t.Fatalf("rests outlived the context: err=%v after %d tries in %v", err, calls, time.Since(start))
	}
}
