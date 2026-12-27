package storage

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/banyan-vcs/banyan/internal/model"
)

// LocalShardStore is the M1 local-disk shard store:
// <root>/<repo>/packs/<first two oid hex>/pack-<oid>.pack + .idx (git idx v2).
// The <repo> path segment is the STORAGE KEY (docs/storage/storage.md §6): the repo name
// itself under named addressing, an opaque @hashed/… path under hashed.
type LocalShardStore struct {
	Root string

	// idxMemo caches decoded pack indexes for the single-object read path
	// (docs/operations/performance.md P1-1): a pack is content-addressed
	// and immutable, so its idx never changes — but decoding it afresh on
	// every GetObject made each object read cost O(idx bytes) (the
	// real-sample bench: a 4K-commit repo's view materialization re-decoded
	// a 780KB idx tens of thousands of times and a cold clone never
	// finished). Entries are shared strictly read-only after decode; packs
	// deleted by GC leave a harmless memory-only entry until eviction.
	idxMu  sync.Mutex
	idxLRU *byteLRU[idxKey, *PackIndex]

	// gates holds one read-write lock per storage key (gate): the writes
	// under a key against the two operations that take its directory away.
	gateMu sync.Mutex
	gates  map[string]*sync.RWMutex
}

// gate is a storage key's read-write lock. Every write under the key holds
// it shared for the write's length; DeleteRepo and RenameRepo, which take
// the key's whole directory, hold it exclusive. A removal that walks a
// tree a writer is still dropping files into fails — "directory not empty"
// on Linux — and that writer is no stranger: a push answers before the
// view warm-up it triggered has landed its materialization, so a
// repository removed right after a push met exactly that. A writer that
// starts after the removal recreates the directory under a key the
// registry no longer resolves; the sweep reclaims it (docs/storage/ha.md
// §8.7). Readers take nothing: on Linux an open file does not hold its
// directory, and a read that outlives its repository fails on its own.
func (l *LocalShardStore) gate(key string) *sync.RWMutex {
	l.gateMu.Lock()
	defer l.gateMu.Unlock()
	if l.gates == nil {
		l.gates = map[string]*sync.RWMutex{}
	}
	g := l.gates[key]
	if g == nil {
		g = &sync.RWMutex{}
		l.gates[key] = g
	}
	return g
}

// idxKey identifies one decoded index: the pack it belongs to (immutable
// content) plus the oid width the decode assumed.
type idxKey struct {
	repo string
	pack model.OID
	algo model.HashAlgo
}

// idxCacheMaxBytes bounds the decoded-idx memory. The most recent entry is
// always kept even past the bound — the biggest idx is exactly the one the
// per-object path keeps hitting (git.git-scale: one idx ≈ tens of MiB for
// 400K+ objects).
const idxCacheMaxBytes = 128 << 20

// idxEstimate approximates a decoded index's footprint: per object an oid
// string, one map entry in two maps, and the order slot.
func idxEstimate(pi *PackIndex) int64 {
	return int64(len(pi.OIDOrder))*128 + 4096
}

// idxCached returns the decoded pack index for (repo, pack), reading and
// decoding the file at most once per cache lifetime. Concurrent first
// readers race harmlessly — content-addressed input decodes to identical
// output, and the loser's decode is discarded.
func (l *LocalShardStore) idxCached(repo string, packOID model.OID, algo model.HashAlgo) (*PackIndex, error) {
	k := idxKey{repo: repo, pack: packOID, algo: algo}
	l.idxMu.Lock()
	if l.idxLRU != nil {
		if pi, ok := l.idxLRU.Get(k); ok {
			l.idxMu.Unlock()
			return pi, nil
		}
	}
	l.idxMu.Unlock()

	idxRaw, err := os.ReadFile(l.idxPath(repo, packOID))
	if err != nil {
		return nil, fmt.Errorf("%w: idx of %s: %v", model.ErrObjectNotFound, packOID, err)
	}
	pi, err := DecodeIdx(idxRaw, algo)
	if err != nil {
		return nil, err
	}
	sz := idxEstimate(pi)

	l.idxMu.Lock()
	defer l.idxMu.Unlock()
	if l.idxLRU == nil {
		l.idxLRU = newByteLRU[idxKey, *PackIndex](true)
	}
	if prev, ok := l.idxLRU.Get(k); ok { // lost the race: keep the winner's
		return prev, nil
	}
	l.idxLRU.Put(k, pi, sz, idxCacheMaxBytes, nil)
	return pi, nil
}

func NewLocalShardStore(root string) *LocalShardStore { return &LocalShardStore{Root: root} }

func (l *LocalShardStore) packPath(repo string, packOID model.OID) string {
	s := string(packOID)
	return filepath.Join(l.Root, repo, "packs", s[:2], "pack-"+s+".pack")
}

func (l *LocalShardStore) idxPath(repo string, packOID model.OID) string {
	s := string(packOID)
	return filepath.Join(l.Root, repo, "packs", s[:2], "pack-"+s+".idx")
}

// landAtomic writes bytes to their final path via tmp+rename: a crash
// mid-write can never truncate a pack that is already registered (the
// same-ID re-write is the idempotent-retry window ReceivePack has always
// closed on the cluster wire — this brings the local paths to parity).
func landAtomic(p string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".put-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
		return werr
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}

// PutPack persists raw pack bytes and idx v2 (pack only when idx is empty).
func (l *LocalShardStore) PutPack(repo string, packOID model.OID, packBytes, idxBytes []byte) error {
	g := l.gate(repo)
	g.RLock()
	defer g.RUnlock()
	if err := landAtomic(l.packPath(repo, packOID), packBytes); err != nil {
		return err
	}
	if len(idxBytes) > 0 {
		return landAtomic(l.idxPath(repo, packOID), idxBytes)
	}
	return nil
}

// PutIdx lands a pack's idx beside the pack (the local backend's
// PutPackIdx: an idx the caller wrote itself).
func (l *LocalShardStore) PutIdx(repo string, packOID model.OID, idxBytes []byte) error {
	g := l.gate(repo)
	g.RLock()
	defer g.RUnlock()
	return landAtomic(l.idxPath(repo, packOID), idxBytes)
}

// GetPackBytes reads raw pack bytes, trailer-verified: a bad disk surfaces
// as a checksum error here (there is no second replica to fall through to
// on the local backend — the caller sees a precise failure, not a
// mid-decode mystery).
func (l *LocalShardStore) GetPackBytes(repo string, packOID model.OID) ([]byte, error) {
	raw, err := os.ReadFile(l.packPath(repo, packOID))
	if err != nil {
		return nil, err
	}
	if verr := verifyPackBytes(packOID, raw); verr != nil {
		return nil, verr
	}
	return raw, nil
}

// PutPackStream lands the pack from a reader with one streaming copy (the
// large-push ingest path — the whole pack never materializes in memory).
// size cross-checks the copy when positive; the landing is tmp+rename (a
// crash mid-write can never truncate a registered pack); idx lands after
// the pack so a crash mid-write leaves at most a pack without its idx.
func (l *LocalShardStore) PutPackStream(repo string, packOID model.OID, size int64, open func() (io.ReadCloser, error), idxBytes []byte) error {
	g := l.gate(repo)
	g.RLock()
	defer g.RUnlock()
	p := l.packPath(repo, packOID)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	src, err := open()
	if err != nil {
		return err
	}
	defer src.Close()
	tmp, err := os.CreateTemp(filepath.Dir(p), ".put-*")
	if err != nil {
		return err
	}
	n, cerr := io.Copy(tmp, src)
	werr := tmp.Close()
	if cerr == nil {
		cerr = werr
	}
	if cerr == nil && size > 0 && n != size {
		cerr = fmt.Errorf("put %s: short copy %d/%d", packOID, n, size)
	}
	if cerr != nil {
		_ = os.Remove(tmp.Name())
		return cerr
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if len(idxBytes) > 0 {
		return landAtomic(l.idxPath(repo, packOID), idxBytes)
	}
	return nil
}

// ReceivePack lands a pack from a request-body stream (storenode PUT): one
// streaming copy into a temp file with the trailer verified by a trailing
// hash window (SpoolVerifiedCopy), an OID identity check, then an atomic
// rename — the whole pack never transits memory. size cross-checks the copy
// when positive (a set Content-Length).
func (l *LocalShardStore) ReceivePack(repo string, packOID model.OID, size int64, r io.Reader, idxBytes []byte) error {
	g := l.gate(repo)
	g.RLock()
	defer g.RUnlock()
	p := l.packPath(repo, packOID)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".recv-*")
	if err != nil {
		return err
	}
	n, sum, ok, cerr := SpoolVerifiedCopy(tmp, r, algoOfPackOID(packOID))
	tcErr := tmp.Close()
	if cerr == nil && !ok {
		cerr = fmt.Errorf("pack checksum mismatch")
	}
	if cerr == nil && sum != string(packOID) {
		cerr = fmt.Errorf("pack checksum mismatch (got %s want %s)", sum, packOID)
	}
	if cerr == nil && size > 0 && n != size {
		cerr = fmt.Errorf("put %s: short copy %d/%d", packOID, n, size)
	}
	if cerr == nil {
		cerr = tcErr
	}
	if cerr != nil {
		_ = os.Remove(tmp.Name())
		return cerr
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if len(idxBytes) > 0 {
		return landAtomic(l.idxPath(repo, packOID), idxBytes)
	}
	return nil
}

// ReceiveIdx lands a pack's idx from a request-body stream (storenode PUT
// /internal/pack/idx): one streaming copy into a temp file, never held
// whole in memory — a multi-GB pack's idx is tens of MiB. The idx must
// name the pack beside it, and that pack must already be there: an idx is
// only ever landed after its pack, so one that arrives alone is a caller's
// mistake and not a file to keep. size cross-checks the copy when positive.
func (l *LocalShardStore) ReceiveIdx(repo string, packOID model.OID, size int64, r io.Reader) error {
	g := l.gate(repo)
	g.RLock()
	defer g.RUnlock()
	if _, err := os.Stat(l.packPath(repo, packOID)); err != nil {
		return fmt.Errorf("idx %s: pack not landed", packOID)
	}
	p := l.idxPath(repo, packOID)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".put-*")
	if err != nil {
		return err
	}
	n, cerr := io.Copy(tmp, r)
	if cerr == nil && size > 0 && n != size {
		cerr = fmt.Errorf("idx %s: short copy %d/%d", packOID, n, size)
	}
	width := algoOfPackOID(packOID).RawWidth()
	tail := make([]byte, 2*width)
	if cerr == nil && n < int64(8+256*4)+int64(len(tail)) {
		cerr = fmt.Errorf("idx %s: truncated (%d bytes)", packOID, n)
	}
	if cerr == nil {
		_, cerr = tmp.ReadAt(tail, n-int64(len(tail)))
	}
	packRaw, derr := hex.DecodeString(string(packOID))
	if cerr == nil && (derr != nil || !bytes.Equal(tail[:width], packRaw)) {
		cerr = fmt.Errorf("idx %s: trailer does not name the pack", packOID)
	}
	if cerr == nil {
		cerr = tmp.Close()
	} else {
		_ = tmp.Close()
	}
	if cerr != nil {
		_ = os.Remove(tmp.Name())
		return cerr
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}

// OpenIdx opens a pack's idx for streaming (storenode GET /internal/pack/idx:
// the copy a replica makes). A missing idx is the file error.
func (l *LocalShardStore) OpenIdx(repo string, packOID model.OID) (*os.File, int64, error) {
	f, err := os.Open(l.idxPath(repo, packOID))
	if err != nil {
		return nil, 0, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	return f, st.Size(), nil
}

// ReadIdx is a pack's idx as bytes; a missing idx is the file error.
func (l *LocalShardStore) ReadIdx(repo string, packOID model.OID) ([]byte, error) {
	return os.ReadFile(l.idxPath(repo, packOID))
}

// BuildIdx is the idx a holder writes for itself (docs/storage/distribution.md
// §4.2 step 2): one pass over the pack it holds takes every object's hash,
// offset and crc, and the idx v2 lands beside the pack. An idx already there
// is the idx — a pack is immutable, so is its idx — and is answered without
// a pass. The pass must find the pack's own checksum at its end: a file
// that is not the pack it is named after gets no idx.
func (l *LocalShardStore) BuildIdx(repo string, packOID model.OID) ([]byte, error) {
	g := l.gate(repo)
	g.RLock()
	defer g.RUnlock()
	if idx, err := os.ReadFile(l.idxPath(repo, packOID)); err == nil {
		return idx, nil
	}
	p := l.packPath(repo, packOID)
	st, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	idx, err := indexPackFile(p, st.Size(), algoOfPackOID(packOID))
	if err != nil {
		return nil, fmt.Errorf("pack %s: %w", packOID, err)
	}
	if idx.packOID != packOID {
		return nil, fmt.Errorf("pack %s: checksum mismatch (got %s)", packOID, idx.packOID)
	}
	if idx.idxBytes == nil {
		return nil, fmt.Errorf("pack %s: no idx could be written", packOID)
	}
	return idx.idxBytes, landAtomic(l.idxPath(repo, packOID), idx.idxBytes)
}

// OpenPack opens the pack file for streaming (storenode GET, exact-pack
// serve): disk → response without a memory transit.
func (l *LocalShardStore) OpenPack(repo string, packOID model.OID) (*os.File, int64, error) {
	f, err := os.Open(l.packPath(repo, packOID))
	if err != nil {
		return nil, 0, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	return f, st.Size(), nil
}

// PackFileSize stats a pack without opening it (size probes for the
// whole-pack memoize guard).
func (l *LocalShardStore) PackFileSize(repo string, packOID model.OID) (int64, error) {
	st, err := os.Stat(l.packPath(repo, packOID))
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// DeletePack removes the pack and idx files from disk (repack old-shard
// cleanup; missing files are tolerated — CAS re-ingest may have skipped writes).
func (l *LocalShardStore) DeletePack(repo string, packOID model.OID) {
	g := l.gate(repo)
	g.RLock()
	defer g.RUnlock()
	_ = os.Remove(l.packPath(repo, packOID))
	_ = os.Remove(l.idxPath(repo, packOID))
}

// RenameRepo moves the whole repo directory (named addressing, docs/storage/storage.md §6):
// a missing source is a successful no-op (idempotent re-runs), an existing
// target is refused — a merge would need byte-level reconciliation.
func (l *LocalShardStore) RenameRepo(from, to string) error {
	// Both keys exclusive, in name order: two renames crossing the same
	// pair never wait on each other.
	first, second := from, to
	if first > second {
		first, second = second, first
	}
	ga, gb := l.gate(first), l.gate(second)
	ga.Lock()
	defer ga.Unlock()
	if gb != ga {
		gb.Lock()
		defer gb.Unlock()
	}
	src := filepath.Join(l.Root, from)
	if _, err := os.Stat(src); os.IsNotExist(err) {
		return nil
	}
	dst := filepath.Join(l.Root, to)
	if _, err := os.Stat(dst); err == nil {
		return fmt.Errorf("rename %s: target %s already exists", from, to)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.Rename(src, dst)
}

// DeleteRepo removes the repo's whole storage directory. A missing directory
// is a successful no-op (deletion is idempotent by contract). Storage KEYS
// may be multi-segment under hashed addressing (@hashed/<2>/<2>/<32>), so
// the guard rejects traversal, not nesting.
func (l *LocalShardStore) DeleteRepo(repo string) error {
	if !validKeyPath(repo) {
		return fmt.Errorf("delete %s: repo must be a clean relative path", repo)
	}
	g := l.gate(repo)
	g.Lock()
	defer g.Unlock()
	return os.RemoveAll(filepath.Join(l.Root, repo))
}

// validKeyPath accepts clean relative storage keys: no traversal, no
// absolute paths, no drive letters, no backslashes (named mode is a single
// segment; hashed mode nests @hashed/<2>/<2>/<32>).
func validKeyPath(key string) bool {
	if key == "" || key == "." || strings.ContainsAny(key, `\\`) || filepath.IsAbs(key) {
		return false
	}
	for _, seg := range strings.FieldsFunc(key, func(r rune) bool { return r == '/' }) {
		if seg == "" || seg == "." || seg == ".." || strings.Contains(seg, ":") {
			return false
		}
	}
	return true
}

// NodePackEntry is one pack file a node reports to the fleet sweep: the pack
// OID and the file's mtime — the sweep's in-flight protection input — and
// whether the idx sits beside it (the sweep's repair input).
type NodePackEntry struct {
	OID model.OID `json:"oid"`
	// ModUnix is the pack file's mtime (seconds); 0 when unavailable.
	ModUnix int64 `json:"mtime"`
	// HasIdx says whether pack-<oid>.idx is beside the pack: a copy
	// without it reads whole and costs a failed single-object read first.
	HasIdx bool `json:"has_idx"`
}

// ListRepoPacks enumerates the pack files under one storage key (fleet
// sweep input, docs/storage/ha.md §8.7): every pack-<oid>.pack under packs/<h2>/ with
// its mtime. The sweep diffs this against the central registry; idx files
// ride their pack's decision (DeletePack removes both).
func (l *LocalShardStore) ListRepoPacks(repo string) ([]NodePackEntry, error) {
	if !validKeyPath(repo) {
		return nil, fmt.Errorf("list %s: repo must be a clean relative path", repo)
	}
	var out []NodePackEntry
	root := filepath.Join(l.Root, repo, "packs")
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil // missing key or unreadable shard: empty report
		}
		name := d.Name()
		const p = "pack-"
		if !strings.HasPrefix(name, p) || !strings.HasSuffix(name, ".pack") {
			return nil // tmp files are CleanTmp's, idx files ride the pack
		}
		oid := strings.TrimSuffix(strings.TrimPrefix(name, p), ".pack")
		e := NodePackEntry{OID: model.OID(oid)}
		if info, serr := d.Info(); serr == nil {
			e.ModUnix = info.ModTime().Unix()
		}
		_, ierr := os.Stat(l.idxPath(repo, e.OID))
		e.HasIdx = ierr == nil
		out = append(out, e)
		return nil
	})
	return out, nil
}

// ListKeys enumerates the storage keys present on this node (fleet sweep
// input): every directory tree that contains a packs/ store — a single
// level under named addressing, four under hashed. A key the registry no
// longer resolves is either a deleted repo (hashed keeps its key; named
// keeps its directory) or a rename laggard — the sweep's whole-key phase.
func (l *LocalShardStore) ListKeys() ([]string, error) {
	var out []string
	// walk finds any dir containing a "packs" child, up to the hashed depth.
	var walk func(dir, key string, depth int) error
	walk = func(dir, key string, depth int) error {
		if depth > 4 {
			return nil
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil // root missing: nothing to sweep
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			sub := filepath.Join(dir, e.Name())
			subKey := e.Name()
			if key != "" {
				subKey = key + "/" + e.Name()
			}
			if _, err := os.Stat(filepath.Join(sub, "packs")); err == nil {
				out = append(out, subKey)
				continue // a key dir never nests another key
			}
			if err := walk(sub, subKey, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(l.Root, "", 1); err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

// CleanTmp removes crashed-landing leftovers (.put-* and .recv-* tmp files from
// landAtomic/PutPackStream/ReceivePack aborts) older than minAge. Returns count
// and reclaimed bytes. A tmp file is never referenced — only age gates it.
func (l *LocalShardStore) CleanTmp(repo string, minAge time.Duration) (int, int64, error) {
	if !validKeyPath(repo) {
		return 0, 0, fmt.Errorf("clean %s: repo must be a clean relative path", repo)
	}
	g := l.gate(repo)
	g.RLock()
	defer g.RUnlock()
	removed, reclaimed := 0, int64(0)
	cutoff := time.Now().Add(-minAge)
	root := filepath.Join(l.Root, repo, "packs")
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasPrefix(name, ".put-") && !strings.HasPrefix(name, ".recv-") {
			return nil
		}
		info, serr := d.Info()
		if serr != nil || info.ModTime().After(cutoff) {
			return nil // young tmp: a landing may be in flight
		}
		if rmErr := os.Remove(path); rmErr == nil {
			removed++
			reclaimed += info.Size()
		}
		return nil
	})
	return removed, reclaimed, nil
}

// GetObject extracts one object from a stored pack via its idx v2 (docs/operations/performance.md
// P1-1): header parse at the located offset + delta-chain inflate, reading
// the pack FILE in windows — a multi-hundred-MB pack costs O(object)
// memory, never O(pack). A missing or unusable idx surfaces as an error —
// callers fall back to the whole-pack path.
func (l *LocalShardStore) GetObject(repo string, packOID, oid model.OID, algo model.HashAlgo) (model.ObjectType, []byte, error) {
	pi, err := l.idxCached(repo, packOID, algo)
	if err != nil {
		return "", nil, err
	}
	f, err := os.Open(l.packPath(repo, packOID))
	if err != nil {
		return "", nil, fmt.Errorf("%w: pack %s: %v", model.ErrObjectNotFound, packOID, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", nil, err
	}
	return ExtractObjectAt(f, st.Size(), pi, algo, oid)
}
