// The worker delivers the outbox (docs/design/data-model.md §20): every
// Interval it takes the due rows, sends each through the sink the row
// names, and settles it — sent; waiting with a later time, when the
// failure was transient and the row is not yet a day old; or dead, when
// the sink refused for good or the day has passed. Terminal rows older
// than a week are dropped, at most once an hour. One worker per
// deployment: nothing leases rows, and a second would send everything
// twice.
package notify

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/banyan-vcs/banyan/internal/feishu"
	"github.com/banyan-vcs/banyan/internal/meta"
)

// maxAge is how long the worker keeps trying a row whose sink keeps
// failing in ways a retry may mend — the network, a 5xx, a rate limit. An
// outage costs the queue its day, not a count of attempts: a row is dead
// once a day has passed since it was queued, however few or many attempts
// that held. The reason recorded says so.
const maxAge = 24 * time.Hour

// purgeAge is how long a terminal row stays for `banyan notify ls`.
const purgeAge = 7 * 24 * time.Hour

// backoff answers how long the n-th failed attempt waits before the next:
// half a minute, doubling, never more than ten minutes.
func backoff(attempts int) time.Duration {
	if attempts < 1 || attempts > 5 { // 30s, 1m, 2m, 4m, 8m; beyond that the cap
		return 10 * time.Minute
	}
	return 30 * time.Second << (attempts - 1)
}

// Worker polls the outbox and delivers.
type Worker struct {
	Outbox meta.OutboxStore
	Sinks  []Sink
	// Interval is the time between polls (default 2s).
	Interval time.Duration
	// Batch is the most rows one poll takes (default 50).
	Batch int
	// Pace is the least time between two messages to one receiver within
	// a poll (default 250ms) — the provider's rate limit per receiver.
	Pace time.Duration
	// PurgeEvery is how often settled rows older than a week are dropped
	// (default an hour; the first poll purges at once). The purge is a
	// write over the whole queue, and a row only becomes due for it a
	// week after it settled.
	PurgeEvery time.Duration
	Now        func() time.Time
	Sleep      func(d time.Duration)
	Log        func(format string, args ...any)

	purgedAt time.Time
}

// Run polls until the context ends — at once, then every Interval.
func (w *Worker) Run(ctx context.Context) error {
	interval := w.Interval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	w.Poll(ctx)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			w.Poll(ctx)
		}
	}
}

// Poll is the loop's body: one purge, then every due row through its sink.
// It answers how many rows the poll took.
func (w *Worker) Poll(ctx context.Context) int {
	sinks := w.sinkMap()
	now := w.now()
	if w.purgeDue(now) {
		if n, err := w.Outbox.PurgeOutbox(ctx, now.Add(-purgeAge).Unix()); err != nil {
			w.logf("notify: purge: %v", err)
		} else {
			w.purgedAt = now // a failed purge is tried again at the next poll
			if n > 0 {
				w.logf("notify: purged %d settled rows older than a week", n)
			}
		}
	}
	due, err := w.Outbox.DueOutbox(ctx, now.Unix(), w.batch())
	if err != nil {
		w.logf("notify: reading the due rows: %v", err)
		return 0
	}
	// A sink that did not answer for one row will not answer for the next
	// in the same breath: the rest of its rows take the same failed
	// attempt without a call. One outage then costs one call per poll,
	// and the rows behind it — this sink's, or another sink's — are not
	// held up behind a timeout each.
	down := map[string]bool{}
	skipped := map[string]int{}
	last := map[string]time.Time{}
	for _, item := range due {
		if ctx.Err() != nil {
			break // the process is stopping: the rows wait as they are
		}
		if down[item.Sink] {
			skipped[item.Sink]++
			w.settle(ctx, item, &transientError{Err: &sinkDown{sink: item.Sink}})
			continue
		}
		sink := sinks[item.Sink]
		if sink == nil {
			w.settle(ctx, item, errors.New("no such sink: the configuration no longer names it"))
			continue
		}
		w.wait(ctx, last, item.ReceiveID)
		if ctx.Err() != nil {
			break // stopped while the pace held: the row waits as it is, untried
		}
		last[item.ReceiveID] = w.now()
		attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := sink.Deliver(attempt, item)
		cancel()
		w.settle(ctx, item, err)
		if unreachable(err) {
			down[item.Sink] = true
		}
	}
	for sink, n := range skipped {
		w.logf("notify: %s did not answer: %d more of its rows wait, untried", sink, n)
	}
	return len(due)
}

// purgeDue answers whether this poll purges: the first one does, and then
// one every PurgeEvery counted from the last that succeeded (Poll notes it).
func (w *Worker) purgeDue(now time.Time) bool {
	every := w.PurgeEvery
	if every <= 0 {
		every = time.Hour
	}
	return w.purgedAt.IsZero() || now.Sub(w.purgedAt) >= every
}

// sinkDown marks a row that was not tried because its sink did not answer
// for the row before it in the same poll: a transient failure by rule.
type sinkDown struct{ sink string }

func (e *sinkDown) Error() string {
	return e.sink + " did not answer for the row before; not tried"
}

// unreachable says whether a delivery failed because the sink's side did
// not answer at all — the network, or a 5xx — as against a refusal.
func unreachable(err error) bool {
	var te *transientError
	return errors.As(err, &te) && errors.Is(te.Err, feishu.Platform.Unreachable)
}

func (w *Worker) settle(ctx context.Context, item meta.OutboxItem, err error) {
	now := w.now().Unix()
	res := meta.OutboxResult{At: now}
	var te *transientError
	var skipped *sinkDown
	switch {
	case err == nil:
		res.Status = meta.OutboxSent
	case errors.As(err, &te):
		res.Error = err.Error()
		// A row not tried — its sink was down for the row before — keeps
		// its count: the outage is not its doing.
		res.Untried = errors.As(err, &skipped)
		// A row queued without its time has no age to run out of.
		if age := now - item.Created; item.Created > 0 && age >= int64(maxAge/time.Second) {
			res.Status = meta.OutboxDead
			res.Error = "a day of trying: " + err.Error()
			w.logf("notify: %s dead after %dh: %v", rowName(item), age/3600, err)
		} else {
			res.Status = meta.OutboxPending
			wait := backoff(item.Attempts + 1)
			res.NextAttempt = now + int64(wait/time.Second)
			if !res.Untried {
				w.logf("notify: %s: %v; attempt %d in %s", rowName(item), err, item.Attempts+1, wait)
			}
		}
	default:
		res.Status = meta.OutboxDead
		res.Error = err.Error()
		w.logf("notify: %s dead: %v", rowName(item), err)
	}
	if ferr := w.Outbox.FinishOutbox(ctx, item.ID, res); ferr != nil {
		w.logf("notify: settling %s: %v", item.ID, ferr)
	}
}

// wait keeps two messages to one receiver at least Pace apart.
func (w *Worker) wait(ctx context.Context, last map[string]time.Time, receiver string) {
	pace := w.Pace
	if pace <= 0 {
		pace = 250 * time.Millisecond
	}
	if last[receiver].IsZero() {
		return
	}
	d := pace - w.now().Sub(last[receiver])
	if d <= 0 {
		return
	}
	if w.Sleep != nil {
		w.Sleep(d)
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (w *Worker) sinkMap() map[string]Sink {
	out := make(map[string]Sink, len(w.Sinks))
	for _, sink := range w.Sinks {
		out[sink.Name()] = sink
	}
	return out
}

func (w *Worker) batch() int {
	if w.Batch <= 0 {
		return 50
	}
	return w.Batch
}

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Worker) logf(format string, args ...any) {
	if w.Log != nil {
		w.Log(format, args...)
		return
	}
	log.Printf(format, args...)
}
