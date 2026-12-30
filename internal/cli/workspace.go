// Thin-workspace state (docs/client/cli.md §2): .banyan/{config,manifest}.json plus a
// content-addressed object cache. No .git, no local history — every history
// question goes to the server; the manifest tree is the only local anchor.
package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/banyan-vcs/banyan/internal/model"
)

const (
	configF   = ".banyan/config.json"
	manifestF = ".banyan/manifest.json"
	cacheDir  = ".banyan/cache"
)

type wsConfig struct {
	Server string   `json:"server"`
	Repo   string   `json:"repo"`
	Sub    string   `json:"sub,omitempty"` // subtree view ("" = root repo)
	Branch string   `json:"branch,omitempty"`
	Sparse []string `json:"sparse,omitempty"` // top-level names materialized (cone)
}

type fileState struct {
	OID  string `json:"oid"`
	Mode string `json:"mode"`
	// Size+Mtime are the stat cache (git index semantics): a tracked file
	// whose size and mtime both match is assumed current — no read, no
	// hash. Stale stats (content unchanged) refresh on the next scan;
	// manifests without them (older CLI) hash once and backfill.
	Size  int64 `json:"size,omitempty"`
	Mtime int64 `json:"mtime,omitempty"`
}

type manifest struct {
	Commit string               `json:"commit"`
	Tree   string               `json:"tree"`
	Files  map[string]fileState `json:"files"`
}

type workspace struct {
	root string
	cfg  wsConfig
	man  manifest
	// statTouched: a scan refreshed stale stat entries (content clean);
	// flushStat persists them so the NEXT scan skips those files entirely.
	statTouched bool
}

// findWorkspace walks up from dir (inclusive) to the enclosing workspace —
// .git-style discovery: every state lives under the workspace's .banyan/
// (never a global registry), and any subdirectory invocation finds it.
// Returns the workspace ROOT (commands resolve paths against it).
func findWorkspace(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		if _, serr := os.Stat(filepath.Join(abs, configF)); serr == nil {
			return abs, nil
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return "", fmt.Errorf("not a banyan workspace (no %s in %s or its parents)", configF, dir)
		}
		abs = parent
	}
}

func loadWorkspace(root string) (*workspace, error) {
	found, err := findWorkspace(root)
	if err != nil {
		return nil, err
	}
	root = found
	cfgRaw, err := os.ReadFile(filepath.Join(root, configF))
	if err != nil {
		return nil, fmt.Errorf("not a banyan workspace (missing %s): %w", configF, err)
	}
	var cfg wsConfig
	if err := json.Unmarshal(cfgRaw, &cfg); err != nil {
		return nil, fmt.Errorf("read %s: %w", configF, err)
	}
	ws := &workspace{root: root, cfg: cfg, man: manifest{Files: map[string]fileState{}}}
	if raw, err := os.ReadFile(filepath.Join(root, manifestF)); err == nil {
		if err := json.Unmarshal(raw, &ws.man); err != nil {
			return nil, fmt.Errorf("read %s: %w", manifestF, err)
		}
	}
	if ws.man.Files == nil {
		ws.man.Files = map[string]fileState{}
	}
	return ws, nil
}

func (w *workspace) save() error {
	for _, p := range []string{configF, manifestF} {
		if err := os.MkdirAll(filepath.Join(w.root, filepath.Dir(p)), 0o755); err != nil {
			return err
		}
	}
	cfgRaw, err := json.MarshalIndent(w.cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(w.root, configF), cfgRaw, 0o644); err != nil {
		return err
	}
	w.statTouched = false
	return w.saveManifest()
}

// saveManifest writes the manifest alone — the stat cache refresh path
// (flushStat) persists scan-learned size/mtime without touching config.
func (w *workspace) saveManifest() error {
	if err := os.MkdirAll(filepath.Join(w.root, filepath.Dir(manifestF)), 0o755); err != nil {
		return err
	}
	manRaw, err := json.MarshalIndent(w.man, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(w.root, manifestF), manRaw, 0o644)
}

// flushStat persists refreshed stat entries after a scan found them
// content-clean (best-effort: a failed write only costs a re-hash).
func (w *workspace) flushStat() {
	if !w.statTouched {
		return
	}
	if err := w.saveManifest(); err == nil {
		w.statTouched = false
	}
}

// statCurrent: size and mtime both match the manifest's cached stat —
// the file is assumed current, no read and no hash (git's racily-clean
// tradeoff: a same-size write landing inside the FS mtime granularity
// reads as clean; content addressing catches it on the next real change).
func statCurrent(fs fileState, info os.FileInfo) bool {
	return fs.Size == info.Size() && fs.Mtime == info.ModTime().UnixNano()
}

// wsClient builds a client with the workspace's cached server
// capabilities attached (the multi-version contract, docs/client/cli.md
// §4.4): proto-2 fast paths check it before using themselves.
func wsClient(ws *workspace) *client {
	c := newClient(ws.cfg.Server)
	c.attachCaps(ws.root)
	return c
}

// --- object cache (blobs + trees, content-addressed, freely prunable) ---
//
// Layout: sharded by the oid's first two hex chars (.banyan/cache/ab/ab…)
// — a 100K-object workspace keeps every directory small and lookups fast
// (the original flat layout degraded, painfully so on NTFS). Reads fall
// back to the legacy flat path once and migrate the entry on hit.

func (w *workspace) cachePath(oid string) string {
	return filepath.Join(w.root, cacheDir, oid[:2], oid)
}

func (w *workspace) cachePut(oid string, data []byte) {
	if oid == "" || len(oid) < 2 {
		return
	}
	p := w.cachePath(oid)
	if _, err := os.Stat(p); err == nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, data, 0o644)
}

func (w *workspace) cacheGet(oid string) ([]byte, bool) {
	b, err := os.ReadFile(w.cachePath(oid))
	if err == nil {
		return b, true
	}
	// Legacy flat entry: read it once, migrate it to the sharded layout.
	if flat, ferr := os.ReadFile(filepath.Join(w.root, cacheDir, oid)); ferr == nil {
		w.cachePut(oid, flat)
		_ = os.Remove(filepath.Join(w.root, cacheDir, oid))
		return flat, true
	}
	return nil, false
}

// defaultCacheMaxBytes bounds the cache: correctness NEVER depends on it
// (every entry re-fetches on demand), but an unbounded "freely prunable"
// cache nobody prunes just grows — clone sweeps past this line.
const defaultCacheMaxBytes = 1 << 30

// pruneCache evicts oldest-mtime entries until the cache fits maxBytes.
// Returns the bytes removed. Live-set safety: eviction only costs a
// re-fetch — the stat cache and the manifest never reference cache state.
func (w *workspace) pruneCache(maxBytes int64) int64 {
	root := filepath.Join(w.root, cacheDir)
	type entry struct {
		path  string
		size  int64
		mtime int64
	}
	var total int64
	var entries []entry
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		total += info.Size()
		entries = append(entries, entry{p, info.Size(), info.ModTime().UnixNano()})
		return nil
	})
	if total <= maxBytes {
		return 0
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].mtime < entries[j].mtime })
	var removed int64
	for _, e := range entries {
		if total <= maxBytes {
			break
		}
		if os.Remove(e.path) == nil {
			removed += e.size
			total -= e.size
		}
	}
	return removed
}

// blobHash is the git blob OID (content addressing is the workspace's
// integrity contract — status compares hashes, never timestamps).
func blobHash(data []byte) string {
	return string(model.ObjectOID(model.BlobType, data, model.SHA1))
}

// --- status scan (offline: manifest vs working copy) ---

type status struct {
	Modified  []string // tracked, content differs
	Deleted   []string // tracked, file missing
	Untracked []string // on disk, not tracked (inside materialized scope)
}

func (s *status) dirty() bool { return len(s.Modified)+len(s.Deleted) > 0 }

func (w *workspace) scan() (*status, error) {
	st := &status{}
	for path, fs := range w.man.Files {
		full := filepath.Join(w.root, filepath.FromSlash(path))
		// Stat-cache fast path: unchanged size+mtime skips the read and
		// the hash — status/commit/pull preambles drop from O(total
		// bytes) to O(tracked files) once the manifest carries stats.
		if info, serr := os.Stat(full); serr == nil && statCurrent(fs, info) {
			continue
		}
		data, err := os.ReadFile(full)
		if err != nil {
			if os.IsNotExist(err) {
				st.Deleted = append(st.Deleted, path)
			}
			continue
		}
		if blobHash(data) != fs.OID {
			st.Modified = append(st.Modified, path)
			continue
		}
		// Content clean, stat stale (a touch, or a first scan against an
		// older stat-less manifest): learn the fresh stat.
		info, ierr := os.Stat(full)
		if ierr != nil {
			continue
		}
		w.man.Files[path] = fileState{OID: fs.OID, Mode: fs.Mode, Size: info.Size(), Mtime: info.ModTime().UnixNano()}
		w.statTouched = true
	}
	trackedScope := func(rel string) bool {
		if len(w.cfg.Sparse) == 0 {
			return true
		}
		if !strings.Contains(rel, "/") {
			return true // root-level files always materialize
		}
		for _, s := range w.cfg.Sparse {
			if strings.HasPrefix(rel, s+"/") {
				return true
			}
		}
		return false
	}
	err := filepath.WalkDir(w.root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".banyan" || d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(w.root, p)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if _, tracked := w.man.Files[rel]; tracked {
			return nil
		}
		if !trackedScope(rel) {
			return nil
		}
		st.Untracked = append(st.Untracked, rel)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, list := range []*[]string{&st.Modified, &st.Deleted, &st.Untracked} {
		sort.Strings(*list)
	}
	return st, nil
}

// --- tree walking over (response → cache → server) sources ---

// treeSource resolves tree/blob bytes for the materialization walk: objects
// from a fetch response first, then the local cache, then a per-object GET.
type treeSource struct {
	ws     *workspace
	client *client
	trees  map[string][]byte
	blobs  map[string][]byte
}

func (t *treeSource) tree(oid string) (*model.Tree, error) {
	raw, ok := t.trees[oid]
	if !ok {
		raw, ok = t.ws.cacheGet(oid)
	}
	if !ok {
		var err error
		raw, err = t.client.getObject(t.ws.cfg.Repo, oid)
		if err != nil {
			return nil, fmt.Errorf("tree %s: %w", oid, err)
		}
		t.ws.cachePut(oid, raw)
	}
	return model.DecodeTree(raw)
}

func (t *treeSource) blob(oid string) ([]byte, error) {
	if raw, ok := t.blobs[oid]; ok {
		return raw, nil
	}
	if raw, ok := t.ws.cacheGet(oid); ok {
		return raw, nil
	}
	raw, err := t.client.getObject(t.ws.cfg.Repo, oid)
	if err != nil {
		return nil, fmt.Errorf("blob %s: %w", oid, err)
	}
	t.ws.cachePut(oid, raw)
	return raw, nil
}

// collectFiles walks a tree and builds the tracked-file map for a scope —
// no disk writes, no blob fetches (pull diffs the maps first; blob bytes
// are only fetched for files actually written). scope semantics: root-level
// files always, directories only when listed (cone, docs/client/cli.md clone --sparse).
func (w *workspace) collectFiles(t *treeSource, treeOID string, sparse []string) (files map[string]fileState, err error) {
	ph := prog.startCount("walking tree", "walked", "trees", -1)
	defer ph.end(&err)
	files = map[string]fileState{}
	inScope := func(name string, isDir bool) bool {
		if len(sparse) == 0 {
			return true
		}
		if !isDir {
			return true
		}
		for _, s := range sparse {
			if s == name {
				return true
			}
		}
		return false
	}
	var walk func(oid, prefix string) error
	walk = func(oid, prefix string) error {
		ph.add(1)
		tree, err := t.tree(oid)
		if err != nil {
			return err
		}
		for _, e := range tree.Entries {
			rel := e.Name
			if prefix != "" {
				rel = prefix + "/" + e.Name
			}
			if e.IsDir {
				if prefix == "" && !inScope(e.Name, true) {
					continue
				}
				if err := walk(string(e.Target), rel); err != nil {
					return err
				}
				continue
			}
			if e.Mode == "160000" { // gitlink: submodules are not materialized
				continue
			}
			files[rel] = fileState{OID: string(e.Target), Mode: e.Mode}
		}
		return nil
	}
	if err := walk(treeOID, ""); err != nil {
		return nil, err
	}
	return files, nil
}

// writeTracked materializes one tracked file (mkdir + fetch blob + write)
// and returns the fileState with the fresh stat — the caller stores it so
// the next scan's stat cache starts warm.
func (w *workspace) writeTracked(t *treeSource, rel string, fs fileState) (fileState, error) {
	data, err := t.blob(fs.OID)
	if err != nil {
		return fs, err
	}
	dst := filepath.Join(w.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fs, err
	}
	mode := os.FileMode(0o644)
	if fs.Mode == "100755" {
		mode = 0o755
	}
	if err := os.WriteFile(dst, data, mode); err != nil {
		return fs, err
	}
	out := fileState{OID: fs.OID, Mode: fs.Mode, Size: int64(len(data))}
	if info, serr := os.Stat(dst); serr == nil {
		out.Mtime = info.ModTime().UnixNano()
	}
	return out, nil
}

// materializeAll writes every collected file (clone path) through the
// bounded worker pool — a big clone's wall clock stops being one
// goroutine's serial small writes (docs/operations/performance.md §9 E).
func (w *workspace) materializeAll(t *treeSource, files map[string]fileState) error {
	names := make([]string, 0, len(files))
	for rel := range files {
		names = append(names, rel)
	}
	sort.Strings(names)
	return w.writeParallel(t, names, files)
}

// writeParallel materializes names through a bounded pool. treeSource is
// safe for concurrent use: the response maps are read-only past fetch,
// cacheGet is a file read, and the HTTP client is a connection pool.
// First error wins; the pool drains before returning.
func (w *workspace) writeParallel(t *treeSource, names []string, files map[string]fileState) error {
	ph := prog.startCount("writing files", "wrote", "files", int64(len(names)))
	defer ph.done()
	workers := runtime.NumCPU()
	if workers > 8 {
		workers = 8
	}
	if workers < 2 {
		workers = 2
	}
	var mu sync.Mutex
	var firstErr error
	var wg sync.WaitGroup
	jobs := make(chan string)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for rel := range jobs {
				mu.Lock()
				stop := firstErr != nil
				mu.Unlock()
				if stop {
					continue
				}
				fs, err := w.writeTracked(t, rel, files[rel])
				ph.add(1)
				mu.Lock()
				if err != nil {
					if firstErr == nil {
						firstErr = err
					}
				} else {
					files[rel] = fs
				}
				mu.Unlock()
			}
		}()
	}
	for _, n := range names {
		jobs <- n
	}
	close(jobs)
	wg.Wait()
	return firstErr
}
