package meta

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/banyan-vcs/banyan/internal/model"
)

// dueIDs flattens a due page to its ids, in order.
func dueIDs(items []OutboxItem) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.ID)
	}
	return out
}

// TestOutboxStore runs the queue against every backend the matrix has: what
// is due and in what order, how an attempt is settled, and the purge.
func TestOutboxStore(t *testing.T) {
	for name, open := range metaOpeners() {
		store, done := open(t)
		queue, ok := store.(OutboxStore)
		if !ok {
			done()
			t.Skipf("%s carries no outbox", name)
		}
		t.Run(name, func(t *testing.T) {
			defer done()
			ctx := context.Background()
			put := func(id string, next int64) OutboxItem {
				t.Helper()
				it := OutboxItem{
					ID: id, Event: "mr.created", Repo: "proj", IID: 3, Sink: "feishu:bot", ReceiveID: "ou_1",
					MsgType: "interactive", Payload: `{"for":"` + id + `"}`, NextAttempt: next, Created: 10,
					// Bookkeeping from an earlier life is not the row's.
					Attempts: 9, SentAt: 9, Status: OutboxDead, LastError: "old",
				}
				if err := queue.PutOutbox(ctx, it); err != nil {
					t.Fatalf("put %s: %v", id, err)
				}
				return it
			}
			put("c", 5)
			put("a", 5)
			first := put("b", 0)
			put("later", 1000)

			// Due: pending rows whose time has come — at once for 0 —
			// earliest first, then by creation and id; the page is bounded.
			due, err := queue.DueOutbox(ctx, 10, 10)
			if err != nil || !slices.Equal(dueIDs(due), []string{"b", "a", "c"}) {
				t.Fatalf("due at 10 = %v, %v; want b, a, c", dueIDs(due), err)
			}
			if due, err = queue.DueOutbox(ctx, 10, 2); err != nil || !slices.Equal(dueIDs(due), []string{"b", "a"}) {
				t.Errorf("due with limit 2 = %v, %v; want b, a", dueIDs(due), err)
			}
			if due, err = queue.DueOutbox(ctx, 4, 10); err != nil || !slices.Equal(dueIDs(due), []string{"b"}) {
				t.Errorf("due at 4 = %v, %v; want b", dueIDs(due), err)
			}
			want := first
			want.Status, want.Attempts, want.SentAt, want.LastError = OutboxPending, 0, 0, ""
			if due[0] != want {
				t.Errorf("a fresh row = %+v, want %+v", due[0], want)
			}

			// A failed attempt keeps the row pending with a later time.
			if err := queue.FinishOutbox(ctx, "b", OutboxResult{Status: OutboxPending, Error: "rate limited", NextAttempt: 60}); err != nil {
				t.Fatalf("settle b: %v", err)
			}
			if due, err = queue.DueOutbox(ctx, 10, 10); err != nil || !slices.Equal(dueIDs(due), []string{"a", "c"}) {
				t.Fatalf("due after a retry was scheduled = %v, %v; want a, c", dueIDs(due), err)
			}
			// a and c never left the queue, so at 60 all three are due and
			// b comes last: its new time is the latest.
			if due, err = queue.DueOutbox(ctx, 60, 10); err != nil || !slices.Equal(dueIDs(due), []string{"a", "c", "b"}) {
				t.Fatalf("due at 60 = %v, %v; want a, c, b", dueIDs(due), err)
			}
			if b := due[2]; b.Attempts != 1 || b.LastError != "rate limited" || b.NextAttempt != 60 || b.SentAt != 0 {
				t.Errorf("b after one failed attempt = %+v", b)
			}
			// A settle without a call — the sink was down for the row before
			// — moves the time and keeps the count.
			if err := queue.FinishOutbox(ctx, "b", OutboxResult{Status: OutboxPending, Error: "not tried", NextAttempt: 60, Untried: true}); err != nil {
				t.Fatalf("settle b untried: %v", err)
			}
			if due, err = queue.DueOutbox(ctx, 60, 10); err != nil || len(due) != 3 || due[2].ID != "b" {
				t.Fatalf("due at 60 after an untried settle = %v, %v; want a, c, b", dueIDs(due), err)
			}
			if b := due[2]; b.Attempts != 1 || b.LastError != "not tried" || b.NextAttempt != 60 {
				t.Errorf("b after a settle without a call = %+v, want the count it had", b)
			}

			// A settled row leaves the queue for good, stamped with when.
			if err := queue.FinishOutbox(ctx, "a", OutboxResult{Status: OutboxSent, At: 20}); err != nil {
				t.Fatalf("settle a: %v", err)
			}
			if err := queue.FinishOutbox(ctx, "c", OutboxResult{Status: OutboxDead, Error: "230013", At: 21}); err != nil {
				t.Fatalf("settle c: %v", err)
			}
			if due, err = queue.DueOutbox(ctx, 100, 10); err != nil || !slices.Equal(dueIDs(due), []string{"b"}) {
				t.Fatalf("due at 100 = %v, %v; want b alone", dueIDs(due), err)
			}
			if err := queue.FinishOutbox(ctx, "b", OutboxResult{Status: OutboxSent, At: 70}); err != nil {
				t.Fatalf("settle b: %v", err)
			}
			if due, err = queue.DueOutbox(ctx, 100, 10); err != nil || len(due) != 0 {
				t.Errorf("due after everything settled = %v, %v; want nothing", dueIDs(due), err)
			}
			if err := queue.FinishOutbox(ctx, "zzz", OutboxResult{Status: OutboxSent, At: 1}); !errors.Is(err, ErrOutboxUnknown) {
				t.Errorf("settle an unknown row: %v, want ErrOutboxUnknown", err)
			}

			// The operator's view lists every status, newest first — by
			// creation, then id — bounded like the queue, and a dead row
			// keeps its reason in it.
			if recent, err := queue.RecentOutbox(ctx, 10); err != nil || !slices.Equal(dueIDs(recent), []string{"later", "c", "b", "a"}) {
				t.Errorf("recent = %v, %v; want later, c, b, a", dueIDs(recent), err)
			} else if recent[1].Status != OutboxDead || recent[1].LastError != "230013" || recent[2].Status != OutboxSent {
				t.Errorf("the listing carries each row's state: c = %+v, b = %+v", recent[1], recent[2])
			}
			if recent, err := queue.RecentOutbox(ctx, 2); err != nil || !slices.Equal(dueIDs(recent), []string{"later", "c"}) {
				t.Errorf("recent with limit 2 = %v, %v; want later, c", dueIDs(recent), err)
			}

			// The purge takes terminal rows finished before its cutoff —
			// delivered and dead alike — and nothing that still waits.
			if n, err := queue.PurgeOutbox(ctx, 50); err != nil || n != 2 {
				t.Errorf("purge before 50 = %d, %v; want 2 (a at 20, c at 21)", n, err)
			}
			if n, err := queue.PurgeOutbox(ctx, 50); err != nil || n != 0 {
				t.Errorf("purge again = %d, %v; want 0", n, err)
			}
			if n, err := queue.PurgeOutbox(ctx, 1000); err != nil || n != 1 {
				t.Errorf("purge before 1000 = %d, %v; want 1 (b at 70; later still waits)", n, err)
			}
			if due, err = queue.DueOutbox(ctx, 1000, 10); err != nil || !slices.Equal(dueIDs(due), []string{"later"}) {
				t.Errorf("due at 1000 = %v, %v; want later — a pending row is never purged", dueIDs(due), err)
			}

			// A reason longer than its column is cut at the width without
			// splitting a character, and a stray byte is not stored: what
			// is left is text every backend takes.
			long := strings.Repeat("超", 300) + "\xff\xfe"
			if err := queue.FinishOutbox(ctx, "later", OutboxResult{Status: OutboxDead, Error: long, At: 2000}); err != nil {
				t.Fatalf("settle later with a long reason: %v", err)
			}
			if recent, err := queue.RecentOutbox(ctx, 1); err != nil || len(recent) != 1 {
				t.Fatalf("recent = %v, %v", recent, err)
			} else if r := recent[0].LastError; r != strings.Repeat("超", 170) || !utf8.ValidString(r) {
				t.Errorf("the reason reads back as %d bytes, valid text=%t; want 170 characters", len(r), utf8.ValidString(r))
			}
			for want, reason := range map[string]string{
				"":      strings.Repeat("\xff", 600), // stray bytes never reach the column
				"code ": "code \xff",
			} {
				if err := queue.FinishOutbox(ctx, "later", OutboxResult{Status: OutboxDead, Error: reason, At: 2001}); err != nil {
					t.Fatalf("settle later with %q: %v", reason, err)
				}
				if recent, err := queue.RecentOutbox(ctx, 1); err != nil || recent[0].LastError != want || !utf8.ValidString(recent[0].LastError) {
					t.Errorf("%d stray bytes read back as %d bytes, want %d: %q", len(reason), len(recent[0].LastError), len(want), recent[0].LastError)
				}
			}

			// Dead rows go back on request: the named ones, due at once,
			// their count and their day started over; a row that is not
			// dead — waiting, or gone — is left alone, and so is a dead row
			// nobody named. later dies here with a reason and a stale retry
			// time, as a row the worker gave up on might.
			if err := queue.FinishOutbox(ctx, "later", OutboxResult{Status: OutboxDead, Error: "230013", NextAttempt: 900, At: 440}); err != nil {
				t.Fatalf("settle later dead once more: %v", err)
			}
			for _, id := range []string{"p", "q"} {
				if err := queue.PutOutbox(ctx, OutboxItem{ID: id, Event: "test", Sink: "s", ReceiveID: "r", MsgType: "text", Payload: "{}", Created: 10}); err != nil {
					t.Fatalf("put %s: %v", id, err)
				}
			}
			if err := queue.FinishOutbox(ctx, "q", OutboxResult{Status: OutboxDead, Error: "230013", At: 450}); err != nil {
				t.Fatalf("settle q dead: %v", err)
			}
			if n, err := queue.RequeueOutbox(ctx, []string{"later", "p", "a", "zzz"}, 500); err != nil || n != 1 {
				t.Fatalf("requeue later, p, a and zzz = %d, %v; want 1", n, err)
			}
			if due, err = queue.DueOutbox(ctx, 500, 10); err != nil || len(due) != 2 {
				t.Fatalf("after the requeue due = %v, %v; want p and later — q is dead and unnamed", dueIDs(due), err)
			}
			byID := map[string]OutboxItem{}
			for _, it := range due {
				byID[it.ID] = it
			}
			if l, p := byID["later"], byID["p"]; l.Attempts != 0 || l.Created != 500 || l.LastError != "" || l.SentAt != 0 || p.Created != 10 {
				t.Errorf("requeued = %+v, untouched = %+v; want a clean row queued at 500 and p as it was", l, p)
			}
			if err := queue.FinishOutbox(ctx, "later", OutboxResult{Status: OutboxDead, Error: "230013", At: 501}); err != nil {
				t.Fatalf("settle later again: %v", err)
			}
			// No id names every dead row — later and q; once they are
			// back, none is left.
			if n, err := queue.RequeueOutbox(ctx, nil, 600); err != nil || n != 2 {
				t.Errorf("requeue every dead row = %d, %v; want 2", n, err)
			}
			if n, err := queue.RequeueOutbox(ctx, nil, 600); err != nil || n != 0 {
				t.Errorf("requeue again = %d, %v; want 0", n, err)
			}
		})
	}
}

// TestOutboxDueOrderTiesByCreation: two rows due at the same moment answer
// in the order they arrived, whichever store holds them — the earlier one
// first even when its id sorts later.
func TestOutboxDueOrderTiesByCreation(t *testing.T) {
	for name, open := range metaOpeners() {
		store, done := open(t)
		queue, ok := store.(OutboxStore)
		if !ok {
			done()
			t.Skipf("%s carries no outbox", name)
		}
		t.Run(name, func(t *testing.T) {
			defer done()
			ctx := context.Background()
			for _, it := range []OutboxItem{
				{ID: "x", Event: "mr.created", Sink: "s", ReceiveID: "r", MsgType: "text", Payload: "{}", NextAttempt: 5, Created: 20},
				{ID: "z", Event: "mr.created", Sink: "s", ReceiveID: "r", MsgType: "text", Payload: "{}", NextAttempt: 5, Created: 10},
				{ID: "y", Event: "mr.created", Sink: "s", ReceiveID: "r", MsgType: "text", Payload: "{}", NextAttempt: 5, Created: 10},
			} {
				if err := queue.PutOutbox(ctx, it); err != nil {
					t.Fatalf("put %s: %v", it.ID, err)
				}
			}
			due, err := queue.DueOutbox(ctx, 10, 10)
			if err != nil || !slices.Equal(dueIDs(due), []string{"y", "z", "x"}) {
				t.Errorf("due = %v, %v; want y, z, x — creation before id", dueIDs(due), err)
			}
		})
	}
}

// TestOutboxFollowsRepo: the queue names its repository, so a rename moves
// its rows and a delete drops them, as every repo-keyed table does.
func TestOutboxFollowsRepo(t *testing.T) {
	for name, open := range metaOpeners() {
		m, done := open(t)
		queue, ok := m.(OutboxStore)
		if !ok {
			done()
			t.Skipf("%s carries no outbox", name)
		}
		t.Run(name, func(t *testing.T) {
			defer done()
			ctx := context.Background()
			if err := m.CreateRepo(ctx, "r1", model.SHA1); err != nil {
				t.Fatalf("create: %v", err)
			}
			if err := queue.PutOutbox(ctx, OutboxItem{ID: "k1", Event: "mr.created", Repo: "r1", Sink: "s", ReceiveID: "ou_1", MsgType: "text", Payload: "p"}); err != nil {
				t.Fatalf("put: %v", err)
			}
			if err := m.RenameRepo(ctx, "r1", "r2"); err != nil {
				t.Fatalf("rename: %v", err)
			}
			due, err := queue.DueOutbox(ctx, 10, 10)
			if err != nil || len(due) != 1 || due[0].Repo != "r2" {
				t.Fatalf("after a rename = %+v, %v; want the row under r2", due, err)
			}
			if err := m.DeleteRepo(ctx, "r2"); err != nil {
				t.Fatalf("delete: %v", err)
			}
			if due, err = queue.DueOutbox(ctx, 10, 10); err != nil || len(due) != 0 {
				t.Errorf("after a delete = %+v, %v; want nothing", due, err)
			}
		})
	}
}

// TestOutboxValidation: the shapes the queue refuses.
func TestOutboxValidation(t *testing.T) {
	m := NewMemoryMetaStore()
	ctx := context.Background()
	good := OutboxItem{ID: "k", Event: "mr.created", Sink: "s", ReceiveID: "ou_1", MsgType: "text", Payload: "p"}
	for name, mutate := range map[string]func(*OutboxItem){
		"no id":           func(it *OutboxItem) { it.ID = "" },
		"id too long":     func(it *OutboxItem) { it.ID = strings.Repeat("i", 33) },
		"no event":        func(it *OutboxItem) { it.Event = "" },
		"event too long":  func(it *OutboxItem) { it.Event = strings.Repeat("e", 33) },
		"no sink":         func(it *OutboxItem) { it.Sink = "" },
		"sink too long":   func(it *OutboxItem) { it.Sink = strings.Repeat("s", 65) },
		"no receiver":     func(it *OutboxItem) { it.ReceiveID = "" },
		"receiver long":   func(it *OutboxItem) { it.ReceiveID = strings.Repeat("r", 129) },
		"no message type": func(it *OutboxItem) { it.MsgType = "" },
		"type too long":   func(it *OutboxItem) { it.MsgType = strings.Repeat("m", 17) },
		"no payload":      func(it *OutboxItem) { it.Payload = "" },
	} {
		it := good
		mutate(&it)
		if err := m.PutOutbox(ctx, it); !errors.Is(err, ErrOutboxInvalid) {
			t.Errorf("%s: %v, want ErrOutboxInvalid", name, err)
		}
	}
}
