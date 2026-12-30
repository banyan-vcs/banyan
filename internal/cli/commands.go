package cli

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/banyan-vcs/banyan/internal/cliproto"
	"github.com/banyan-vcs/banyan/internal/gitdelta"
)

// Exit codes (docs/client/cli.md §5): 0 ok / 1 conflict / 2 server or usage error / 3 network.
func cmdErr(stderr io.Writer, err error) int {
	prog.stopped(stderr) // the phase the command was in, when one had shown
	switch e := err.(type) {
	case *apiError:
		fmt.Fprintln(stderr, "error:", err)
		if isConflictErr(e) {
			return 1
		}
		return 2
	case *netError:
		fmt.Fprintln(stderr, "network error:", err)
		return 3
	}
	fmt.Fprintln(stderr, "error:", err)
	return 2
}

func usageErr(stderr io.Writer, format string, args ...any) int {
	fmt.Fprintf(stderr, "error: "+format+"\n", args...)
	return 2
}

// parseCloneURL splits a git-style /r/... URL into server base, repo and
// subtree path (both /tree/<p> and legacy //<p> forms, docs/gateway/git-compat.md §1).
// The URL's userinfo (http://alice:demo@host/...) comes back too — the
// client authenticates with it instead of dropping it (docs/client/cli.md §4.5).
func parseCloneURL(raw string) (base, repo, sub, user, pass string, err error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", "", "", "", fmt.Errorf("bad URL %q: %w", raw, err)
	}
	if u.Scheme == "" || u.Host == "" {
		return "", "", "", "", "", fmt.Errorf("bad URL %q: want http(s)://host/r/<repo>[/tree/<path>]", raw)
	}
	if u.User != nil {
		user = u.User.Username()
		pass, _ = u.User.Password()
	}
	p := strings.TrimPrefix(u.Path, "/r/")
	switch {
	case strings.Contains(p, "/tree/"):
		i := strings.Index(p, "/tree/")
		repo = strings.TrimSuffix(p[:i], ".git")
		sub = "/" + strings.TrimPrefix(p[i+len("/tree/"):], "/")
	case strings.Contains(p, "//"):
		i := strings.Index(p, "//")
		repo = strings.TrimSuffix(p[:i], ".git")
		sub = "/" + p[i+2:]
	default:
		repo = strings.TrimSuffix(p, ".git")
	}
	if repo == "" || strings.Contains(repo, "/") {
		return "", "", "", "", "", fmt.Errorf("bad repo in URL %q", raw)
	}
	return u.Scheme + "://" + u.Host, repo, sub, user, pass, nil
}

func defaultAuthor() (name, email string) {
	name = os.Getenv("USER")
	if name == "" {
		name = os.Getenv("USERNAME")
	}
	if name == "" {
		name = "banyan"
	}
	return name, name + "@banyan.local"
}

// --- clone: minimal download — view tree + checkout blobs, never history ---

func newCloneCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var sparseCSV, branch string
	cmd := &cobra.Command{
		Use:   "clone <url>[/tree/<dir>] [dir]",
		Short: "minimal clone — view tree + checkout blobs, never history",
		Args:  cobra.RangeArgs(1, 2),
		RunE: cmdRunArgs(func(args []string) int {
			dir := ""
			if len(args) == 2 {
				dir = args[1]
			}
			return runClone(*wsRoot, args[0], dir, sparseCSV, branch, stdout, stderr)
		}),
	}
	cmd.Flags().StringVar(&sparseCSV, "sparse", "", "comma-separated subtree filter (download only these paths)")
	cmd.Flags().StringVarP(&branch, "branch", "b", "", "branch to fetch (default: the repo's default)")
	return cmd
}

func runClone(wsRoot, rawurl, dir, sparseCSV, branch string, stdout, stderr io.Writer) int {
	base, repo, sub, user, pass, err := parseCloneURL(rawurl)
	if err != nil {
		return usageErr(stderr, "%v", err)
	}
	if dir == "" {
		dir = repo
		if segs := strings.Split(strings.Trim(sub, "/"), "/"); sub != "" && segs[0] != "" {
			dir = segs[len(segs)-1]
		}
	}
	var sparse []string
	if sparseCSV != "" {
		for _, s := range strings.Split(sparseCSV, ",") {
			if s = strings.TrimSpace(s); s != "" {
				sparse = append(sparse, s)
			}
		}
	}

	c := newClient(base)
	c.setBasic(user, pass) // URL credentials ride when present (login sessions otherwise)
	res, err := c.fetchTrees(repo, sub, branch, "", sparse)
	if err != nil {
		return cmdErr(stderr, err)
	}
	backfillPending(&workspace{root: dir}, c, repo, res.Pending)
	// clone carries no haveTree — the server never deltifies a first fetch;
	// deltas are the pull lane's win.
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return cmdErr(stderr, err)
	}
	ws := &workspace{root: dir, cfg: wsConfig{Server: base, Repo: repo, Sub: sub, Branch: res.Branch, Sparse: sparse},
		man: manifest{Commit: res.Head, Tree: res.Tree, Files: map[string]fileState{}}}
	for oid, raw := range res.Trees {
		ws.cachePut(oid, raw)
	}
	for oid, raw := range res.Blobs {
		ws.cachePut(oid, raw)
	}
	src := &treeSource{ws: ws, client: c, trees: res.Trees, blobs: res.Blobs}
	files, err := ws.collectFiles(src, res.Tree, sparse)
	if err != nil {
		return cmdErr(stderr, err)
	}
	ws.man.Files = files
	if err := ws.materializeAll(src, files); err != nil {
		return cmdErr(stderr, err)
	}
	if err := ws.save(); err != nil {
		return cmdErr(stderr, err)
	}
	c.attachCaps(dir) // persist the capability cache for every later command
	if removed := ws.pruneCache(defaultCacheMaxBytes); removed > 0 {
		fmt.Fprintf(stderr, "cache pruned %.1f MiB (cap 1 GiB)\n", float64(removed)/(1<<20))
	}
	fmt.Fprintf(stdout, "cloned %s%s (branch %s, %d files, head %s)%s\n", repo, sub, res.Branch, len(files), short(res.Head), prog.suffix())
	return 0
}

// --- status: offline manifest vs working copy ---

func newStatusCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "manifest vs worktree (offline)",
		Args:  cobra.NoArgs,
		RunE:  cmdRun(func() int { return runStatus(*wsRoot, stdout, stderr) }),
	}
}

func runStatus(wsRoot string, stdout, stderr io.Writer) int {
	ws, err := loadWorkspace(wsRoot)
	if err != nil {
		return cmdErr(stderr, err)
	}
	st, err := ws.scan()
	if err != nil {
		return cmdErr(stderr, err)
	}
	ws.flushStat() // learn content-clean stats so the next scan skips them
	for _, p := range st.Modified {
		fmt.Fprintf(stdout, "M  %s\n", p)
	}
	for _, p := range st.Deleted {
		fmt.Fprintf(stdout, "D  %s\n", p)
	}
	for _, p := range st.Untracked {
		fmt.Fprintf(stdout, "?? %s\n", p)
	}
	if st.dirty() || len(st.Untracked) > 0 {
		fmt.Fprintf(stdout, "(%d modified, %d deleted, %d untracked)\n", len(st.Modified), len(st.Deleted), len(st.Untracked))
	} else {
		fmt.Fprintln(stdout, "clean")
	}
	return 0
}

// --- commit: scan → upload new blobs → server-side assembly (docs/client/cli.md §4.2) ---

func newCommitCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var message, name, email string
	cmd := &cobra.Command{
		Use:   "commit -m <message> [--name n] [--email e]",
		Short: "scan → upload → server-side assembly",
		Args:  cobra.NoArgs,
		RunE:  cmdRun(func() int { return runCommit(*wsRoot, message, name, email, stdout, stderr) }),
	}
	cmd.Flags().StringVarP(&message, "message", "m", "", "commit message (required)")
	cmd.Flags().StringVar(&name, "name", "", "author name (default: $USER)")
	cmd.Flags().StringVar(&email, "email", "", "author email (default: <name>@banyan.local)")
	return cmd
}

func runCommit(wsRoot, message, name, email string, stdout, stderr io.Writer) int {
	if message == "" {
		return usageErr(stderr, "commit: -m <message> required")
	}
	ws, err := loadWorkspace(wsRoot)
	if err != nil {
		return cmdErr(stderr, err)
	}
	st, err := ws.scan()
	if err != nil {
		return cmdErr(stderr, err)
	}
	if !st.dirty() && len(st.Untracked) == 0 {
		fmt.Fprintln(stdout, "nothing to commit, working tree clean")
		return 0
	}

	var changes []map[string]any
	var uploads []cliproto.ObjectRecord
	uploaded := map[string]bool{}
	upload := func(path string, data []byte, mode string) {
		oid := blobHash(data)
		changes = append(changes, map[string]any{"path": path, "blob": oid, "mode": mode})
		if !uploaded[oid] {
			uploaded[oid] = true
			uploads = append(uploads, cliproto.ObjectRecord{OID: oid, Type: "blob", Data: data})
		}
	}
	// The changed files are read whole before anything is sent; the phase
	// counts them and the bytes read on this machine. A commit of removes
	// only reads nothing, so it opens no phase.
	reads := noPhase
	if toRead := int64(len(st.Modified) + len(st.Untracked)); toRead > 0 {
		reads = prog.startCount("reading changes", "read", "files", toRead)
	}
	for _, p := range st.Modified {
		data, err := os.ReadFile(filepath.Join(ws.root, filepath.FromSlash(p)))
		if err != nil {
			reads.done()
			return cmdErr(stderr, err)
		}
		reads.add(1)
		reads.seeBytes(int64(len(data)))
		mode := ws.man.Files[p].Mode
		if mode == "" {
			mode = "100644"
		}
		upload(p, data, mode)
	}
	for _, p := range st.Untracked {
		full := filepath.Join(ws.root, filepath.FromSlash(p))
		data, err := os.ReadFile(full)
		if err != nil {
			reads.done()
			return cmdErr(stderr, err)
		}
		reads.add(1)
		reads.seeBytes(int64(len(data)))
		mode := "100644"
		if info, serr := os.Stat(full); serr == nil && info.Mode().Perm()&0o111 != 0 {
			mode = "100755"
		}
		upload(p, data, mode)
	}
	reads.done()
	for _, p := range st.Deleted {
		changes = append(changes, map[string]any{"path": p, "delete": true})
	}

	c := wsClient(ws)
	if len(uploads) > 0 {
		if err := c.putObjects(ws.cfg.Repo, uploads); err != nil {
			return cmdErr(stderr, err)
		}
	}
	if name == "" {
		defName, defEmail := defaultAuthor()
		name = defName
		if email == "" {
			email = defEmail
		}
	}
	res, err := c.commit(ws.cfg.Repo, ws.cfg.Sub, ws.cfg.Branch, ws.man.Commit, message, name, email, changes)
	if err != nil {
		if isConflictErr(err) {
			fmt.Fprintln(stderr, "conflict: base moved — run `banyan pull`, then retry")
			fmt.Fprintln(stderr, "error:", err)
			return 1
		}
		return cmdErr(stderr, err)
	}

	// Update the manifest from the local change list (server confirmed head+tree).
	for _, ch := range changes {
		path, _ := ch["path"].(string)
		if del, _ := ch["delete"].(bool); del {
			delete(ws.man.Files, path)
			continue
		}
		oid, mode := ch["blob"].(string), ch["mode"].(string)
		nfs := fileState{OID: oid, Mode: mode}
		if data, derr := os.ReadFile(filepath.Join(ws.root, filepath.FromSlash(path))); derr == nil && blobHash(data) == oid {
			nfs.Size = int64(len(data))
			if info, serr := os.Stat(filepath.Join(ws.root, filepath.FromSlash(path))); serr == nil {
				nfs.Mtime = info.ModTime().UnixNano()
			}
		}
		ws.man.Files[path] = nfs
	}
	ws.man.Commit, ws.man.Tree = res.Head, res.Tree
	if err := ws.save(); err != nil {
		return cmdErr(stderr, err)
	}
	fmt.Fprintf(stdout, "committed %s (%d changes)%s\n", short(res.Head), len(changes), prog.suffix())
	return 0
}

// --- pull: server-side tree-diff — the download equals the checkout difference ---

func newPullCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "pull",
		Short: "server tree-diff increment",
		Args:  cobra.NoArgs,
		RunE:  cmdRun(func() int { return runPull(*wsRoot, stdout, stderr) }),
	}
}

func runPull(wsRoot string, stdout, stderr io.Writer) int {
	ws, err := loadWorkspace(wsRoot)
	if err != nil {
		return cmdErr(stderr, err)
	}
	st, err := ws.scan()
	if err != nil {
		return cmdErr(stderr, err)
	}
	if st.dirty() {
		fmt.Fprintf(stderr, "conflict: working tree has local changes (commit or revert first):\n")
		for _, p := range st.Modified {
			fmt.Fprintf(stderr, "  M %s\n", p)
		}
		for _, p := range st.Deleted {
			fmt.Fprintf(stderr, "  D %s\n", p)
		}
		return 1
	}
	return pullCore(ws, st, wsClient(ws), stdout, stderr)
}

// pullCore materializes the current view head over the manifest tree
// (docs/client/cli.md §4.1): server-side tree-diff ("the download equals the checkout
// difference"), the untracked-overwrite guard, then a hard checkout of the
// delta. Shared by pull and sync — sync always finishes with the
// materialization of whatever head it produced.
func pullCore(ws *workspace, st *status, c *client, stdout, stderr io.Writer) int {
	res, err := c.fetchTrees(ws.cfg.Repo, ws.cfg.Sub, ws.cfg.Branch, ws.man.Tree, nil)
	if err != nil {
		return cmdErr(stderr, err)
	}
	resolveDeltas(ws, c, ws.cfg.Repo, res)           // bases live in the previous checkout's cache
	backfillPending(ws, c, ws.cfg.Repo, res.Pending) // big changed blobs ride batch frames
	if res.Head == ws.man.Commit && res.Tree == ws.man.Tree {
		fmt.Fprintln(stdout, "Already up to date.")
		return 0
	}
	for oid, raw := range res.Trees {
		ws.cachePut(oid, raw)
	}
	for oid, raw := range res.Blobs {
		ws.cachePut(oid, raw)
	}
	src := &treeSource{ws: ws, client: c, trees: res.Trees, blobs: res.Blobs}
	newFiles, err := ws.collectFiles(src, res.Tree, ws.cfg.Sparse)
	if err != nil {
		return cmdErr(stderr, err)
	}
	// Unchanged files keep their learned stat — the scan cache survives
	// pulls instead of re-hashing the whole tree next time.
	for p, nf := range newFiles {
		if of, ok := ws.man.Files[p]; ok && of.OID == nf.OID && of.Mode == nf.Mode {
			newFiles[p] = of
		}
	}

	untracked := map[string]bool{}
	for _, p := range st.Untracked {
		untracked[p] = true
	}
	var changed, added []string
	for p, nf := range newFiles {
		if of, ok := ws.man.Files[p]; !ok {
			added = append(added, p)
		} else if of.OID != nf.OID {
			changed = append(changed, p)
		}
	}
	var deleted []string
	for p := range ws.man.Files {
		if _, ok := newFiles[p]; !ok {
			deleted = append(deleted, p)
		}
	}
	sort.Strings(changed)
	sort.Strings(added)
	sort.Strings(deleted)
	for _, p := range append(append([]string{}, changed...), added...) {
		if untracked[p] {
			fmt.Fprintf(stderr, "conflict: incoming change would overwrite untracked file:\n  %s\n", p)
			return 1
		}
	}

	if len(changed)+len(added) > 0 {
		writes := append(append([]string{}, changed...), added...)
		if err := ws.writeParallel(src, writes, newFiles); err != nil {
			return cmdErr(stderr, err)
		}
	}
	for _, p := range deleted {
		if err := os.Remove(filepath.Join(ws.root, filepath.FromSlash(p))); err != nil && !os.IsNotExist(err) {
			return cmdErr(stderr, err)
		}
	}
	ws.man.Files = newFiles
	ws.man.Commit, ws.man.Tree = res.Head, res.Tree
	if err := ws.save(); err != nil {
		return cmdErr(stderr, err)
	}
	fmt.Fprintf(stdout, "updated to %s (%d changed, %d added, %d deleted)%s\n", short(res.Head), len(changed), len(added), len(deleted), prog.suffix())
	return 0
}

// --- log, cat, show, diff and blame live in history.go: answered by the
// server, in a workspace or with -R alone (docs/client/cli.md §5b) ---

// --- fetch-objects: machine backfill into the cache ---

func newFetchObjectsCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "fetch-objects <oid>...",
		Short: "backfill objects into the cache",
		Args:  cobra.MinimumNArgs(1),
		RunE: cmdRunArgs(func(args []string) int {
			return runFetchObjects(*wsRoot, args, stdout, stderr)
		}),
	}
}

func runFetchObjects(wsRoot string, oids []string, stdout, stderr io.Writer) int {
	ws, err := loadWorkspace(wsRoot)
	if err != nil {
		return cmdErr(stderr, err)
	}
	c := wsClient(ws)
	ph := prog.startCount("fetching objects", "fetched", "objects", int64(len(oids)))
	defer ph.done()
	fetched := 0
	if got, err := c.getObjectsBatch(ws.cfg.Repo, oids); err == nil {
		for oid, data := range got {
			ws.cachePut(oid, data)
			fetched++
			ph.add(1)
			ph.addBytes(int64(len(data)))
		}
	}
	for _, oid := range oids { // whatever the batch missed (or an old server)
		if _, ok := ws.cacheGet(oid); ok {
			continue
		}
		data, err := c.getObject(ws.cfg.Repo, oid)
		if err != nil {
			return cmdErr(stderr, err)
		}
		ws.cachePut(oid, data)
		fetched++
		ph.add(1)
		ph.addBytes(int64(len(data)))
	}
	fmt.Fprintf(stdout, "fetched %d objects%s\n", fetched, prog.suffix())
	return 0
}

// --- gc: prune the object cache to a byte cap ---

func newGCCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	maxMB := 1024
	cmd := &cobra.Command{
		Use:   "gc",
		Short: "prune the object cache to a byte cap (default 1024 MiB)",
		Args:  cobra.NoArgs,
		RunE:  cmdRun(func() int { return runGC(*wsRoot, maxMB, stdout, stderr) }),
	}
	cmd.Flags().IntVar(&maxMB, "max-mb", 1024, "cache cap in MiB (the legacy -max-mb spelling still parses)")
	return cmd
}

func runGC(wsRoot string, maxMB int, stdout, stderr io.Writer) int {
	if maxMB < 0 {
		return usageErr(stderr, "gc: -max-mb wants a non-negative number")
	}
	ws, err := loadWorkspace(wsRoot)
	if err != nil {
		return cmdErr(stderr, err)
	}
	removed := ws.pruneCache(int64(maxMB) << 20)
	fmt.Fprintf(stdout, "pruned %.1f MiB (cap %d MiB)\n", float64(removed)/(1<<20), maxMB)
	return 0
}

// --- branch, tag, repo and group live in refs.go and repos.go: over the
// REST contract, with no workspace needed (docs/client/cli.md §5b) ---

func short(oid string) string {
	if len(oid) > 8 {
		return oid[:8]
	}
	return oid
}

// backfillPending batch-fetches a fetch response's pending blobs (the
// >inlineLimit ones, docs/operations/performance.md §9 D) into the
// workspace cache BEFORE the materialization walk: chunks of oids ride
// parallel connections as zlib frames instead of one serial GET each.
// Best-effort by design — anything missing here still flows through the
// treeSource per-oid path, which reports failures with context.
func backfillPending(ws *workspace, c *client, repo string, pending []string) {
	const workers = 4
	const chunk = 256
	if len(pending) == 0 || (c.caps != nil && !c.caps.has("objects-batch")) {
		return // a known-old server: skip straight to the per-oid path
	}
	ph := prog.startCount("fetching large blobs", "fetched large blobs", "objects", int64(len(pending)))
	defer ph.done()
	var wg sync.WaitGroup
	for i := 0; i < len(pending); i += chunk * workers {
		for w := 0; w < workers && i+w*chunk < len(pending); w++ {
			lo := i + w*chunk
			hi := lo + chunk
			if hi > len(pending) {
				hi = len(pending)
			}
			wg.Add(1)
			go func(oids []string) {
				defer wg.Done()
				got, err := c.getObjectsBatch(repo, oids)
				if err != nil {
					return // the per-oid path takes over
				}
				for oid, data := range got {
					ws.cachePut(oid, data)
					ph.add(1)
					ph.addBytes(int64(len(data)))
				}
			}(pending[lo:hi])
		}
		wg.Wait()
	}
}

// resolveDeltas folds v2 delta records into plain blobs before any
// consumer reads res: the base comes from the response itself or the
// workspace cache (the client provably held it — that's why the server
// deltified), the result is hash-verified against the target oid, and any
// miss falls back to fetching the whole blob. Content addressing stays the
// contract; the delta is purely a transfer optimization.
func resolveDeltas(ws *workspace, c *client, repo string, res *fetchTreesResponse) {
	if len(res.Deltas) == 0 {
		res.Deltas = nil
		return
	}
	ph := prog.startCount("resolving deltas", "resolved", "deltas", int64(len(res.Deltas)))
	defer ph.done()
	for oid, d := range res.Deltas {
		ph.add(1)
		base, ok := res.Blobs[d.Base]
		if !ok {
			base, ok = ws.cacheGet(d.Base)
		}
		if !ok {
			if fetched, ferr := c.getObject(repo, d.Base); ferr == nil {
				base = fetched
			}
		}
		content := []byte(nil)
		if base != nil {
			if applied, aerr := gitdelta.Apply(base, d.Delta); aerr == nil && len(applied) == d.Size {
				content = applied
			}
		}
		if content == nil || blobHash(content) != oid {
			if whole, werr := c.getObject(repo, oid); werr == nil {
				content = whole
			} else {
				continue // the treeSource walk surfaces the miss with context
			}
		}
		res.Blobs[oid] = content
	}
	res.Deltas = nil
}
