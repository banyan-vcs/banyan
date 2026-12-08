package storage

import (
	"bytes"
	"context"
	"log"
	"sync"

	"github.com/banyan-vcs/banyan/internal/model"
)

// synthObject is a server-synthesized object (not from push), e.g. a subtree projection commit.
type synthObject struct {
	Type model.ObjectType
	Data []byte
}

// synthStore owns the in-memory synthetic object table and its refcounted
// persistence batch buffer (docs/operations/performance.md P0-2, B3).
type synthStore struct {
	mu   sync.Mutex
	objs map[string]map[model.OID]synthObject

	batchMu  sync.Mutex
	batchDep map[string]int
	batchBuf map[string]map[model.OID]synthObject
}

func newSynthStore() *synthStore {
	return &synthStore{
		objs:     map[string]map[model.OID]synthObject{},
		batchDep: map[string]int{},
		batchBuf: map[string]map[model.OID]synthObject{},
	}
}

func (st *synthStore) get(repo string, oid model.OID) (synthObject, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	so, ok := st.objs[repo][oid]
	return so, ok
}

func (st *synthStore) markKnown(repo string, oids []model.OID, out map[model.OID]bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if m := st.objs[repo]; m != nil {
		for _, oid := range oids {
			if _, ok := m[oid]; ok {
				out[oid] = true
			}
		}
	}
}

func (st *synthStore) markPlacements(repo string, oids []model.OID, out map[model.OID]model.OID) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if m := st.objs[repo]; m != nil {
		for _, oid := range oids {
			if _, ok := m[oid]; ok {
				out[oid] = ""
			}
		}
	}
}

// put records the synthetic in memory and, when a batch is open, buffers it
// for deferred persistence. Returns (alreadyExisted, deferredToBatch).
func (st *synthStore) put(repo string, oid model.OID, t model.ObjectType, data []byte) (existed, deferred bool) {
	st.mu.Lock()
	if st.objs[repo] == nil {
		st.objs[repo] = map[model.OID]synthObject{}
	}
	_, existed = st.objs[repo][oid]
	st.objs[repo][oid] = synthObject{Type: t, Data: data}
	st.mu.Unlock()
	if existed {
		return true, false
	}
	st.batchMu.Lock()
	deferred = st.batchDep[repo] > 0
	if deferred {
		if st.batchBuf[repo] == nil {
			st.batchBuf[repo] = map[model.OID]synthObject{}
		}
		st.batchBuf[repo][oid] = synthObject{Type: t, Data: data}
	}
	st.batchMu.Unlock()
	return false, deferred
}

func (st *synthStore) beginBatch(repo string) {
	st.batchMu.Lock()
	st.batchDep[repo]++
	st.batchMu.Unlock()
}

func (st *synthStore) endBatch(repo string) (shouldFlush bool) {
	st.batchMu.Lock()
	defer st.batchMu.Unlock()
	if st.batchDep[repo] <= 0 {
		return false
	}
	st.batchDep[repo]--
	return st.batchDep[repo] == 0
}

func (st *synthStore) takeBatch(repo string) map[model.OID]synthObject {
	st.batchMu.Lock()
	defer st.batchMu.Unlock()
	buf := st.batchBuf[repo]
	delete(st.batchBuf, repo)
	return buf
}

// PutSynthetic materializes a server-synthesized object (idempotent:
// content-addressed). Write-through persists the object so timeline heads
// referencing synthetics (adoption merges, thin commits, projections)
// survive a restart — inside a synth batch (BeginSynthBatch) the
// persistence defers and the whole batch lands as one pack at flush
// (docs/operations/performance.md P0-2); the in-memory table always updates immediately, so
// same-process reads (the fold's own ReplaceSubtree) see the object at
// once. Re-materialization dedups via the in-memory table; pack CAS keeps
// re-ingest idempotent. Per-object fragments are repack's consolidation job
// (docs/storage/storage.md §5, M3).
func (s *ObjectService) PutSynthetic(repo string, oid model.OID, t model.ObjectType, data []byte) {
	if existed, deferred := s.synths.put(repo, oid, t, data); existed || deferred {
		return
	}
	s.persistSynthOne(repo, oid, t, data)
}

// BeginSynthBatch defers synthetic persistence for this repo (refcounted:
// nested view materializations compose into one batch).
func (s *ObjectService) BeginSynthBatch(repo string) {
	s.synths.beginBatch(repo)
}

// EndSynthBatch closes one BeginSynthBatch level; the final close flushes
// the remaining buffer as one pack.
func (s *ObjectService) EndSynthBatch(repo string) {
	if s.synths.endBatch(repo) {
		s.flushSynthBatch(repo)
	}
}

// FlushSynthBatch persists buffered synthetics now without changing the
// batch depth: the durability point before a timeline head CAS —
// registration is the fact, so a committed head must never reference
// objects that only exist in this process's memory (cluster: other
// gateways would miss them). The error answer is the caller's gate: write
// paths must abort the following CAS; read-path weave anchors may log and
// defer (their synthetics are deterministically re-derivable).
func (s *ObjectService) FlushSynthBatch(repo string) error {
	return s.flushSynthBatch(repo)
}

func (s *ObjectService) flushSynthBatch(repo string) error {
	buf := s.synths.takeBatch(repo)
	if len(buf) == 0 {
		return nil
	}
	var blobs, trees, commits map[model.OID][]byte
	ensure := func() {
		if blobs == nil {
			blobs = map[model.OID][]byte{}
			trees = map[model.OID][]byte{}
			commits = map[model.OID][]byte{}
		}
	}
	for oid, so := range buf {
		ensure()
		switch so.Type {
		case model.BlobType:
			blobs[oid] = so.Data
		case model.TreeType:
			trees[oid] = so.Data
		default:
			commits[oid] = so.Data
		}
	}
	var pack bytes.Buffer
	if err := EncodePack(&pack, blobs, trees, commits, nil); err != nil {
		log.Printf("synth batch %s: encode: %v (per-object fallback)", repo, err)
		return s.persistSynthEach(repo, buf)
	}
	if _, err := s.IngestPack(context.Background(), repo, pack.Bytes()); err != nil {
		log.Printf("synth batch %s: persist: %v (per-object fallback)", repo, err)
		return s.persistSynthEach(repo, buf)
	}
	// The batch just became a pack of its own, beside the push pack: clone
	// closures now span both and whole-pack direct serving is gone until
	// they merge. Schedule the consolidation (coalescing — a flush arriving
	// mid-round triggers one rerun, never a dropped last state). Opt-in via
	// AutoConsolidate so tests stay deterministic.
	if s.AutoConsolidate {
		s.scheduleConsolidate(repo)
	}
	return nil
}

func (s *ObjectService) persistSynthEach(repo string, buf map[model.OID]synthObject) error {
	var firstErr error
	for oid, so := range buf {
		if err := s.persistSynthOne(repo, oid, so.Type, so.Data); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *ObjectService) persistSynthOne(repo string, oid model.OID, t model.ObjectType, data []byte) error {
	var blobs, trees, commits map[model.OID][]byte
	switch t {
	case model.BlobType:
		blobs = map[model.OID][]byte{oid: data}
	case model.TreeType:
		trees = map[model.OID][]byte{oid: data}
	default:
		commits = map[model.OID][]byte{oid: data}
	}
	var buf bytes.Buffer
	if err := EncodePack(&buf, blobs, trees, commits, nil); err != nil {
		log.Printf("synth %s/%s: encode: %v (memory-only)", repo, oid, err)
		return err
	}
	if _, err := s.IngestPack(context.Background(), repo, buf.Bytes()); err != nil {
		log.Printf("synth %s/%s: persist: %v (memory-only)", repo, oid, err)
		return err
	}
	return nil
}
