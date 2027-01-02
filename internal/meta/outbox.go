// The notification outbox (docs/design/data-model.md §20): the durable
// hand-off between the moment an event happens inside a request and the
// moment the message reaches its sink. A handler that changed state enqueues
// what to tell whom; a worker in the same process delivers with retries. The
// message is rendered at enqueue time, so a rendering change never rewrites
// what is already queued. Rows are ephemeral — the worker purges the
// terminal ones after a week.
package meta

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"gorm.io/gorm"
)

// Outbox statuses.
const (
	OutboxPending = "pending" // waiting for its next attempt
	OutboxSent    = "sent"    // delivered
	OutboxDead    = "dead"    // given up: the sink refused it for good, or a day of trying passed
)

// ErrOutboxUnknown answers lookups and updates of rows that are gone.
var ErrOutboxUnknown = errors.New("outbox item unknown")

// ErrOutboxInvalid is the validation refusal.
var ErrOutboxInvalid = errors.New("invalid outbox item")

// OutboxItem is one queued message. ID is the caller's (a random id — it
// doubles as the deduplication key at sinks that offer one). Sink names
// the configured sink; ReceiveID is the sink's address for one receiver.
type OutboxItem struct {
	ID        string `json:"id"`
	Event     string `json:"event"`
	Repo      string `json:"repo"`
	IID       int64  `json:"iid,omitempty"`
	Sink      string `json:"sink"`
	ReceiveID string `json:"receiveId"`
	MsgType   string `json:"msgType"`
	Payload   string `json:"payload"`
	Attempts  int    `json:"attempts"`
	// NextAttempt is unix seconds; 0 is due at once.
	NextAttempt int64  `json:"nextAttempt"`
	Created     int64  `json:"created"`
	SentAt      int64  `json:"sentAt,omitempty"`
	Status      string `json:"status"`
	LastError   string `json:"lastError,omitempty"`
}

func outboxValid(it OutboxItem) error {
	switch {
	case it.ID == "" || len(it.ID) > 32:
		return fmt.Errorf("%w: id required, at most 32 bytes", ErrOutboxInvalid)
	case it.Event == "" || len(it.Event) > 32:
		return fmt.Errorf("%w: event required, at most 32 bytes", ErrOutboxInvalid)
	case it.Sink == "" || len(it.Sink) > 64:
		return fmt.Errorf("%w: sink required, at most 64 bytes", ErrOutboxInvalid)
	case it.ReceiveID == "" || len(it.ReceiveID) > 128:
		return fmt.Errorf("%w: receiver required, at most 128 bytes", ErrOutboxInvalid)
	case it.MsgType == "" || len(it.MsgType) > 16:
		return fmt.Errorf("%w: message type required, at most 16 bytes", ErrOutboxInvalid)
	case it.Payload == "":
		return fmt.Errorf("%w: payload required", ErrOutboxInvalid)
	}
	return nil
}

// OutboxResult is how one delivery attempt ended: the status the item
// takes next, why it failed ("" when it did not), when its next attempt is
// due (pending only), and the time of the attempt — it stamps sent_at on
// the terminal statuses. Untried says the row was settled without a call
// (its sink had not answered for the row before): the attempt count stays
// what it was.
type OutboxResult struct {
	Status      string
	Error       string
	NextAttempt int64
	At          int64
	Untried     bool
}

// OutboxStore manages the queue. All methods are safe for concurrent use.
// One worker per deployment delivers: nothing here leases rows.
type OutboxStore interface {
	// PutOutbox enqueues one item as pending.
	PutOutbox(ctx context.Context, item OutboxItem) error
	// DueOutbox answers up to limit pending items whose next attempt has
	// come, earliest first.
	DueOutbox(ctx context.Context, now int64, limit int) ([]OutboxItem, error)
	// FinishOutbox records one attempt: the attempt count (unless the
	// result says Untried), the status and its bookkeeping
	// (ErrOutboxUnknown when the row is gone).
	FinishOutbox(ctx context.Context, id string, res OutboxResult) error
	// PurgeOutbox drops terminal rows finished before the given time; it
	// answers the number removed.
	PurgeOutbox(ctx context.Context, before int64) (int64, error)
	// RecentOutbox answers up to limit rows of any status, newest first —
	// the operator's view of the queue (`banyan notify ls`).
	RecentOutbox(ctx context.Context, limit int) ([]OutboxItem, error)
	// RequeueOutbox sends dead rows back to pending — the ones named, or
	// every dead row when ids is empty — due at once, their count cleared
	// and their day (the worker's limit) started again from now. It answers
	// how many went back; a row that is not dead is left alone.
	RequeueOutbox(ctx context.Context, ids []string, now int64) (int64, error)
}

// --- memory implementation ---

func (m *MemoryMetaStore) PutOutbox(_ context.Context, item OutboxItem) error {
	if err := outboxValid(item); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// A queued row starts clean, whatever bookkeeping the caller's copy
	// carries from a previous life (the SQL insert writes the defaults).
	c := item
	c.Status, c.Attempts, c.SentAt, c.LastError = OutboxPending, 0, 0, ""
	m.outbox[item.ID] = &c
	return nil
}

// outboxDueFirst is the order both stores answer DueOutbox in: the row
// whose attempt is due earliest first, then the one that arrived earlier,
// then by id — the SQL store spells it as its ORDER BY.
func outboxDueFirst(a, b OutboxItem) bool {
	if a.NextAttempt != b.NextAttempt {
		return a.NextAttempt < b.NextAttempt
	}
	if a.Created != b.Created {
		return a.Created < b.Created
	}
	return a.ID < b.ID
}

func (m *MemoryMetaStore) DueOutbox(_ context.Context, now int64, limit int) ([]OutboxItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []OutboxItem
	for _, it := range m.outbox {
		if it.Status == OutboxPending && it.NextAttempt <= now {
			out = append(out, *it)
		}
	}
	sort.Slice(out, func(i, j int) bool { return outboxDueFirst(out[i], out[j]) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryMetaStore) FinishOutbox(_ context.Context, id string, res OutboxResult) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	it, ok := m.outbox[id]
	if !ok {
		return fmt.Errorf("%w: %s", ErrOutboxUnknown, id)
	}
	if !res.Untried {
		it.Attempts++
	}
	it.Status = res.Status
	it.LastError = clipOutboxError(res.Error)
	it.NextAttempt = res.NextAttempt
	if res.Status != OutboxPending {
		it.SentAt = res.At
	}
	return nil
}

func (m *MemoryMetaStore) PurgeOutbox(_ context.Context, before int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for id, it := range m.outbox {
		if it.Status != OutboxPending && it.SentAt != 0 && it.SentAt < before {
			delete(m.outbox, id)
			n++
		}
	}
	return n, nil
}

func (m *MemoryMetaStore) RecentOutbox(_ context.Context, limit int) ([]OutboxItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]OutboxItem, 0, len(m.outbox))
	for _, it := range m.outbox {
		out = append(out, *it)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Created != out[j].Created {
			return out[i].Created > out[j].Created
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryMetaStore) RequeueOutbox(_ context.Context, ids []string, now int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	named := make(map[string]bool, len(ids))
	for _, id := range ids {
		named[id] = true
	}
	var n int64
	for id, it := range m.outbox {
		if it.Status != OutboxDead || (len(ids) > 0 && !named[id]) {
			continue
		}
		it.Status, it.Attempts, it.NextAttempt, it.Created, it.SentAt, it.LastError = OutboxPending, 0, 0, now, 0, ""
		n++
	}
	return n, nil
}

// clipOutboxError keeps the recorded reason inside its column as text
// every backend takes. A cut at the width may land mid-character and the
// provider's message may carry a stray byte; either would be refused by
// the update that settles the row, and the row would be tried forever. The
// repair drops what is not a character — a trailing half among it — so it
// never makes the string longer than the cut.
func clipOutboxError(msg string) string {
	if len(msg) > 512 {
		msg = msg[:512]
	}
	return strings.ToValidUTF8(msg, "")
}

// --- SQL implementation (sqlite / mysql / postgres share it) ---

func (s *SQLMetaStore) PutOutbox(ctx context.Context, item OutboxItem) error {
	if err := outboxValid(item); err != nil {
		return err
	}
	return s.orm.WithContext(ctx).Create(&outboxRow{
		ID: item.ID, Event: item.Event, Repo: item.Repo, IID: item.IID, Sink: item.Sink,
		ReceiveID: item.ReceiveID, MsgType: item.MsgType, Payload: item.Payload,
		NextAttempt: item.NextAttempt, CreatedAt: item.Created, Status: OutboxPending,
	}).Error
}

func (s *SQLMetaStore) DueOutbox(ctx context.Context, now int64, limit int) ([]OutboxItem, error) {
	var rows []outboxRow
	err := s.orm.WithContext(ctx).
		Where("status = ? AND next_attempt <= ?", OutboxPending, now).
		Order("next_attempt, created_at, id").Limit(limit).Find(&rows).Error // outboxDueFirst, spelled in SQL
	if err != nil {
		return nil, err
	}
	out := make([]OutboxItem, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.item())
	}
	return out, nil
}

func (s *SQLMetaStore) FinishOutbox(ctx context.Context, id string, res OutboxResult) error {
	changes := map[string]any{
		"status":       res.Status,
		"last_error":   clipOutboxError(res.Error),
		"next_attempt": res.NextAttempt,
	}
	if !res.Untried {
		changes["attempts"] = gorm.Expr("attempts + 1")
	}
	if res.Status != OutboxPending {
		changes["sent_at"] = res.At
	}
	out := s.orm.WithContext(ctx).Model(&outboxRow{}).Where("id = ?", id).Updates(changes)
	if out.Error != nil {
		return out.Error
	}
	if out.RowsAffected == 0 {
		return fmt.Errorf("%w: %s", ErrOutboxUnknown, id)
	}
	return nil
}

func (s *SQLMetaStore) PurgeOutbox(ctx context.Context, before int64) (int64, error) {
	out := s.orm.WithContext(ctx).
		Where("status IN ? AND sent_at != 0 AND sent_at < ?", []string{OutboxSent, OutboxDead}, before).
		Delete(&outboxRow{})
	if out.Error != nil {
		return 0, out.Error
	}
	return out.RowsAffected, nil
}

func (s *SQLMetaStore) RecentOutbox(ctx context.Context, limit int) ([]OutboxItem, error) {
	var rows []outboxRow
	err := s.orm.WithContext(ctx).Order("created_at DESC, id DESC").Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]OutboxItem, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.item())
	}
	return out, nil
}

func (s *SQLMetaStore) RequeueOutbox(ctx context.Context, ids []string, now int64) (int64, error) {
	q := s.orm.WithContext(ctx).Model(&outboxRow{}).Where("status = ?", OutboxDead)
	if len(ids) > 0 {
		q = q.Where("id IN ?", ids)
	}
	out := q.Updates(map[string]any{
		"status": OutboxPending, "attempts": 0, "next_attempt": 0, "created_at": now, "sent_at": 0, "last_error": "",
	})
	if out.Error != nil {
		return 0, out.Error
	}
	return out.RowsAffected, nil
}
