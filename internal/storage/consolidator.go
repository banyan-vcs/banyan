package storage

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"
)

// consolidator coordinates background pack consolidation with in-flight
// clone-shaped serves (docs/operations/performance.md §3b 合笼): per-repo
// mutual exclusion, coalescing reruns, and serve-hold quiescence.
type consolidator struct {
	mu        sync.Mutex
	inFlight  map[string]bool
	scheduled map[string]bool // a scheduler goroutine is alive for the repo
	rerun     map[string]bool // a flush arrived while it ran → rerun once
	serveHold map[string]int  // in-flight clone-shaped serves (consolidate quiescence)
}

func newConsolidator() *consolidator {
	return &consolidator{
		inFlight:  map[string]bool{},
		scheduled: map[string]bool{},
		rerun:     map[string]bool{},
		serveHold: map[string]int{},
	}
}

func (c *consolidator) tryStart(repo string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inFlight[repo] {
		return false
	}
	c.inFlight[repo] = true
	return true
}

func (c *consolidator) finish(repo string) {
	c.mu.Lock()
	delete(c.inFlight, repo)
	c.mu.Unlock()
}

func (c *consolidator) trySchedule(repo string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.scheduled[repo] || c.serveHold[repo] > 0 {
		c.rerun[repo] = true
		return false
	}
	c.scheduled[repo] = true
	return true
}

func (c *consolidator) nextOrStop(repo string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rerun[repo] {
		delete(c.rerun, repo)
		return true
	}
	delete(c.scheduled, repo)
	return false
}

func (c *consolidator) hold(repo string) {
	c.mu.Lock()
	c.serveHold[repo]++
	c.mu.Unlock()
}

func (c *consolidator) release(repo string) (rearm bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.serveHold[repo]--
	if c.serveHold[repo] > 0 || !c.rerun[repo] {
		return false
	}
	delete(c.rerun, repo)
	return true
}

func (c *consolidator) isAlone(repo string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.serveHold[repo] <= 1
}

func (c *consolidator) clearRerun(repo string) {
	c.mu.Lock()
	delete(c.rerun, repo)
	c.mu.Unlock()
}

// scheduleConsolidate runs repo consolidations on a coalescing scheduler:
// while one round is in flight, later triggers only mark a rerun — the
// running round predates their flush, and dropping it (the first cut's
// busy-and-drop) left the repository stuck at two packs when a clone's own
// materialization raced the post-push round. A live serve hold defers the
// spawn instead (ServeHold/ServeRelease): a merge racing the walk that
// triggered it both contends the meta lock under the enumeration and
// invalidates its location cache mid-stride (发现⑤'s diag dump caught the
// serve blocked in Prefetch→LocateObjects on a registerAndSwap→PutPack of
// 329K objects the clone itself had scheduled).
func (s *ObjectService) scheduleConsolidate(repo string) {
	if !s.consol.trySchedule(repo) {
		return
	}
	go func() {
		for {
			res, cerr := s.Consolidate(context.Background(), repo)
			switch {
			case cerr != nil && !errors.Is(cerr, errConsolidateBusy):
				log.Printf("consolidate %s: %v", repo, cerr)
			case res.PacksAfter < res.PacksBefore:
				log.Printf("consolidate %s: %d → %d packs, %d objects, %d → %d bytes (delta=%v)",
					repo, res.PacksBefore, res.PacksAfter, res.Objects, res.BytesBefore, res.BytesAfter, res.Delta)
			}
			if !s.consol.nextOrStop(repo) {
				return
			}
		}
	}()
}

// ServeHold marks one in-flight clone-shaped serve for the repo: scheduled
// consolidations defer (see scheduleConsolidate) so a background merge
// never contends the meta lock or invalidates the location cache under a
// live walk. Pair every hold with ServeRelease.
func (s *ObjectService) ServeHold(repo string) {
	s.consol.hold(repo)
}

// ServeRelease drops one serve hold; the last one out re-arms the deferred
// consolidation if any flush arrived while the serve ran.
func (s *ObjectService) ServeRelease(repo string) {
	if s.consol.release(repo) {
		s.scheduleConsolidate(repo)
	}
}

// ConsolidateIfIdle merges the repo's pending packs INLINE when the caller
// is the only serve in flight and more than one pack exists — the missing
// link between quiescence and the single-pack rung (发现⑤ follow-up): a
// push right before a clone leaves [mega pack, push pack, synth pack], the
// clone's own hold defers the background merge, SinglePackCover misses,
// and the whole serve falls into the un-indexed walk (20+ minutes at
// git.git scale, measured). The loop CONVERGES to one pack (or gives up on
// a genuinely unmergeable shape): each append-merge rewrites the dominant
// pack whole — tens of seconds at 444MiB — and the advertisement's own
// materialization may flush another synth pack mid-wait, so a fixed short
// busy-wait raced exactly that at flagship scale. Budget: 5 minutes —
// still an order under the walk it prevents. No-op unless AutoConsolidate
// is on (tests stay deterministic).
func (s *ObjectService) ConsolidateIfIdle(ctx context.Context, repo string) {
	if !s.AutoConsolidate || !s.consol.isAlone(repo) {
		return
	}
	start := time.Now()
	waited := false
	deadline := start.Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return
		}
		packs, err := s.Meta.ListPacks(ctx, repo)
		if err != nil || len(packs) < 2 {
			break
		}
		res, cerr := s.Consolidate(ctx, repo)
		if errors.Is(cerr, errConsolidateBusy) {
			waited = true
			time.Sleep(200 * time.Millisecond)
			continue
		}
		if cerr != nil {
			log.Printf("consolidate %s (inline before serve): %v", repo, cerr)
			break
		}
		if res.PacksAfter >= res.PacksBefore {
			break // nothing mergeable (cap/shape): the ladder proceeds as-is
		}
	}
	// The inline rounds folded whatever a deferred trigger was waiting for.
	s.consol.clearRerun(repo)
	if waited {
		log.Printf("consolidate %s (inline before serve): converged in %s behind a running round", repo, time.Since(start).Round(time.Millisecond))
	}
}
