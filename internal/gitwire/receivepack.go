package gitwire

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// serveReceivePack serves push (docs/gateway/git-compat.md §5, write path docs/storage/storage.md §4).
//
// v1 session (mirrors receive-pack.c):
//
//	client POST body:
//	  <old> <new> <refname> [caps]     ← ref command lines, capabilities trail the first one
//	  ...
//	  flush
//	  packfile bytes (delete-only pushes carry no pack section)
//	server:
//	  ① pack validation and ingest (chunked CAS, not disassembled)
//	  ② verify the new head is in the pack and is a commit
//	  ③ head CAS (all-zero old = create, all-zero new = delete; failure reports non-fast-forward)
//	  ④ report-status receipt
func (s *Server) serveReceivePack(w http.ResponseWriter, r *http.Request, vr VirtualRepo) {
	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	w.Header().Set("Cache-Control", "no-cache")

	id, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	vr.GL = glIdentityFromHeaders(r.Header)
	// Demo-friendly: auto-create the repo when pushing to a missing repo —
	// the creation itself requires the push permission under authorization.
	if _, err := s.Meta.GetRepo(r.Context(), vr.Repo); err != nil {
		if s.Auth != nil && !s.Auth.CanPush(id, vr.Repo, string(vr.Sub), "") {
			http.Error(w, "permission denied", http.StatusForbidden)
			return
		}
		if err := s.Meta.CreateRepo(r.Context(), vr.Repo, s.Algo); err != nil {
			http.Error(w, "create repo: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.noteRepoOwner(r.Context(), id, vr.Repo)
		log.Printf("receive-pack: auto-created repo %q (object-format=%d)", vr.Repo, s.Algo)
	}
	// The pack answers the question its discovery did (mayDiscover): a client
	// that skips the advertisement and posts here meets the same refusal.
	if !s.mayDiscover(id, vr) {
		http.Error(w, "permission denied", http.StatusForbidden)
		return
	}

	br := bodyReader(r, 256*1024)
	out := newBufWriter(w)
	if err := s.finishPush(r.Context(), id, br, out, vr); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	_ = out.Flush()
}

// noteRepoOwner records who created a repository by pushing to it
// (docs/design/branch-protection.md §6): the first push names its author as
// the repository owner, so a developer can protect the repository they
// opened. The dev plane has no identity and the console-fronted topology
// vouches as a service — neither records. A failed write leaves the
// repository without an owner, the state every older repository is in; it
// is logged, not pushed back at the client.
func (s *Server) noteRepoOwner(ctx context.Context, id auth.Identity, repo string) {
	if s.Auth == nil || id.Anonymous() || auth.ConsoleFronted(s.Auth) {
		return
	}
	if err := s.Meta.SetRepoOwner(ctx, repo, id.User); err != nil {
		log.Printf("receive-pack: repo %q created without an owner: %v", repo, err)
	}
}

// writeNG reports one declined ref in the report-status receipt.
func writeNG(out *bufWriter, name, why string) {
	_ = WritePacket(out, []byte("ng "+name+" "+why+"\n"))
}

// declineReceipt is the report-status shape of a push refused as a whole:
// "unpack ok", then every ref declined by one reason (the pre-receive
// contract — receive-pack.c answers "unpack ok" and per-ref ng lines).
func declineReceipt(out *bufWriter, updates []refUpdate, reason string) {
	_ = WritePacket(out, []byte("unpack ok\n"))
	for _, u := range updates {
		writeNG(out, u.Name, reason)
	}
	_ = WriteFlush(out)
}

// unpackFailReceipt is the receipt for a failure before any ref was
// considered: the reason rides the unpack line itself, every ref echoes it.
func unpackFailReceipt(out *bufWriter, updates []refUpdate, why string) {
	_ = WritePacket(out, []byte("unpack "+why+"\n"))
	for _, u := range updates {
		writeNG(out, u.Name, why)
	}
	_ = WriteFlush(out)
}

// errClientHungUp is the no-op session: the client closed the channel
// before commanding anything. The push ends there — no receipt, no policy
// gate, no hook.
var errClientHungUp = errors.New("client hung up before commanding anything")

// readPushCommands reads the negotiate phase: ref command lines until the
// flush, then the negotiated push options (one pkt-line each + flush, the
// -o of git push, protocol-capabilities.txt "push-options") when the
// client asked for them. A client that hangs up before commanding anything
// is the no-op session receive-pack(1) exits cleanly on; it is reported as
// errClientHungUp so the caller ends the push the same way.
func readPushCommands(br *bufio.Reader) (updates []refUpdate, pushOptions []string, err error) {
	sawFlush := false
	clientWantsPushOptions := false
	for !sawFlush {
		line, flush, err := ReadPacketText(br)
		if err != nil {
			if err == io.EOF && len(updates) == 0 {
				return nil, nil, errClientHungUp
			}
			return nil, nil, fmt.Errorf("read ref commands: %w", err)
		}
		if flush {
			sawFlush = true
			break
		}
		// The capability block trails the first command line as "\x00<caps>"; truncate before parsing.
		cmd, caps, _ := strings.Cut(line, "\x00")
		if caps != "" && strings.Contains(" "+caps+" ", " push-options ") {
			clientWantsPushOptions = true
		}
		fields := strings.Fields(cmd)
		if len(fields) != 3 {
			return nil, nil, fmt.Errorf("malformed ref update: %s", line)
		}
		updates = append(updates, refUpdate{
			Old:  model.OID(fields[0]).NormalizeZero(),
			New:  model.OID(fields[1]).NormalizeZero(),
			Name: fields[2],
		})
	}
	if !clientWantsPushOptions {
		return updates, nil, nil
	}
	for {
		opt, flush, err := ReadPacketText(br)
		if err != nil {
			return nil, nil, fmt.Errorf("read push options: %w", err)
		}
		if flush {
			break
		}
		if opt != "" {
			pushOptions = append(pushOptions, opt)
		}
	}
	return updates, pushOptions, nil
}

// finishPush serves the receive-pack data phase shared by smart HTTP and the
// SSH transport (docs/gateway/git-compat.md §5, write path docs/storage/storage.md §4), in
// receive-pack.c's order: negotiate (ref commands + push options) →
// receive (pack spool + streaming ingest) → policy (platform gate +
// pre-receive hooks) → apply (per-ref validation + head CAS) → report
// (post-receive receipt). A non-nil error is a pre-report protocol failure.
func (s *Server) finishPush(ctx context.Context, id auth.Identity, br *bufio.Reader, out *bufWriter, vr VirtualRepo) error {
	updates, pushOpts, err := readPushCommands(br)
	if err == errClientHungUp {
		// Client hung up before commanding anything — receive-pack(1)
		// exits cleanly on the no-op session; so do we.
		return nil
	}
	if err != nil {
		return err
	}
	// Push options ride the post-receive payload for the platform to act on
	// (GitLab: merge_request.create, ci.skip, …).
	vr.PushOptions = append(vr.PushOptions, pushOpts...)
	fail := func(why string) { unpackFailReceipt(out, updates, why) }

	// Pack section: after the flush until body end (empty for delete-only
	// pushes). The body streams straight to a spool file — one small window
	// through the request, never the whole pack in memory — with the pack
	// trailer verified by a trailing-window hash as the bytes fly past.
	var spoolPath string
	var spoolSize int64
	if peek, _ := br.Peek(1); len(peek) > 0 {
		path, size, serr := s.spoolPack(br)
		if serr != nil {
			fail("pack spool: " + serr.Error())
			return nil
		}
		spoolPath, spoolSize = path, size
		defer os.Remove(spoolPath)
	}

	// The pack is placed and readable, and staged rather than already the
	// repository's (docs/storage/distribution.md §5): the gates below, and
	// the hooks they run, read its objects through requests of their own. It
	// becomes the repository's right before the first ref that lands, and a
	// push none of whose refs land takes it back — git's quarantine.
	var staged *storage.StagedPack
	if spoolPath != "" {
		p, serr := s.Objects.StagePackFile(ctx, vr.Repo, spoolPath, spoolSize)
		if serr != nil {
			fail("ingest: " + serr.Error())
			return nil
		}
		staged = p
	}

	hookBytes, declined := s.pushPolicyGate(ctx, id, vr, updates, spoolSize, staged, out)
	if declined {
		s.takeBack(ctx, vr, staged)
		return nil
	}

	// Per-ref validation + head CAS. Branch rules are judged per ref; the
	// gate's inputs are read once here.
	gate := s.loadPushRules(ctx, id, vr)
	applied := s.applyPushUpdates(ctx, id, vr, updates, hookBytes, gate, out, staged)
	if len(applied) == 0 {
		s.takeBack(ctx, vr, staged)
	}

	s.reportPush(ctx, id, vr, hookBytes, applied)
	_ = WriteFlush(out)
	return nil
}

// land commits the push's staged pack: the ref about to be written names
// its objects, and they must be the repository's first. Nothing to do for
// a push with no pack (deletions) or one already landed.
func landStaged(ctx context.Context, staged *storage.StagedPack) error {
	if staged == nil {
		return nil
	}
	return staged.Commit(ctx)
}

// takeBack drops the staged pack of a push that landed nothing.
func (s *Server) takeBack(ctx context.Context, vr VirtualRepo, staged *storage.StagedPack) {
	if staged == nil {
		return
	}
	if err := staged.Drop(ctx); err != nil {
		// The registry still stages it: the sweep's stale-staging pass
		// collects it (docs/storage/ha.md §8.7).
		log.Printf("receive-pack %s%s: take back %s: %v", vr.Repo, vr.Sub, staged.OID(), err)
	}
}

// pushPolicyGate runs the whole-push gates before any ref moves (the
// hooks doc, git-compat.md §7): the GitLab platform check first — the
// /allowed call a stock gitaly makes inside its pre-receive hook, whose
// ref-level policy (protected branches) workhorse's front door cannot see
// — then the registered pre-receive hooks (declined = the whole push
// dies). A decline answers declineReceipt and ends the push; it reaches
// neither the local update hooks nor the /pre_receive counter pair (the
// paired DECR lives in the post-receive below). Returns the repo byte
// count the hook payloads carry: the repository's packs, plus the push's
// own pack while it is still staged — on storage, not one of the
// repository's yet, and the size a hook judges the push by.
func (s *Server) pushPolicyGate(ctx context.Context, id auth.Identity, vr VirtualRepo, updates []refUpdate, spoolSize int64, staged *storage.StagedPack, out *bufWriter) (hookBytes int64, declined bool) {
	hookBytes = staged.PendingBytes()
	if b, berr := s.Objects.RepoBytes(ctx, vr.Repo); berr == nil {
		hookBytes += b
	}
	if aerr := s.gitlabAllowed(ctx, vr, updates, spoolSize); aerr != nil {
		declineReceipt(out, updates, strings.ReplaceAll(aerr.Error(), "\n", " "))
		return hookBytes, true
	}
	if herr := s.fireHooks(ctx, vr, id.User, hookBytes, "pre-receive", s.hookUpdates(updates), false); herr != nil {
		declineReceipt(out, updates, strings.ReplaceAll(herr.Error(), "\n", " "))
		return hookBytes, true
	}
	s.gitlabPreReceive(ctx, vr) // pre_receive: counter up before any ref moves
	return hookBytes, false
}

// applyPushUpdates is the per-ref apply phase: report-status mandates the
// first pkt "unpack ok", followed by per-ref statuses (mirrors
// receive-pack.c). Returns the applied set. The push's staged pack becomes
// the repository's right before the first ref that lands.
func (s *Server) applyPushUpdates(ctx context.Context, id auth.Identity, vr VirtualRepo, updates []refUpdate, hookBytes int64, gate *pushRules, out *bufWriter, staged *storage.StagedPack) (applied []refUpdate) {
	_ = WritePacket(out, []byte("unpack ok\n"))
	// land is called at every point a ref is about to be written. A pack
	// whose staging was taken back fails the ref that needed it.
	land := func(ref string) bool {
		if err := landStaged(ctx, staged); err != nil {
			writeNG(out, ref, "ingest: "+err.Error())
			return false
		}
		return true
	}
	for _, u := range updates {
		// Ref namespaces: refs/heads/* are branch timelines (weave on read);
		// any other refs/<ns>/<name> (tags, notes, custom) is an auxiliary
		// ref — root repo only, stored verbatim, plain CAS (docs/gateway/git-compat.md §6).
		if !strings.HasPrefix(u.Name, "refs/") || !strings.Contains(strings.TrimPrefix(u.Name, "refs/"), "/") {
			writeNG(out, u.Name, "unsupported ref namespace")
			continue
		}
		if !strings.HasPrefix(u.Name, "refs/heads/") {
			// Subtree-projection refs (docs/integration/gitlab-integration.md §7): a push to
			// refs/banyan/tree/<dir> IS a push at that directory's scope —
			// the same write path the /tree/<dir> face takes (directory
			// anchoring, upward assembly, rollback guards), exposed in the
			// parent's ref space so whole-repo front ends (GitLab) can use
			// it with one URL and one credential.
			if strings.HasPrefix(u.Name, projectionRefPrefix) {
				s.reportProjectionPush(ctx, out, id, vr, u, hookBytes, gate, &applied, land)
				continue
			}
			if s.Auth != nil && !s.Auth.CanPush(id, vr.Repo, string(vr.Sub), "") {
				writeNG(out, u.Name, "permission denied")
				continue
			}
			if herr := s.fireHooks(ctx, vr, id.User, hookBytes, "update", s.hookUpdates([]refUpdate{u}), false); herr != nil {
				writeNG(out, u.Name, strings.ReplaceAll(herr.Error(), "\n", " "))
				continue
			}
			if s.handleAuxRefUpdate(ctx, out, vr, u.Old, u.New, u.Name, land) {
				applied = append(applied, u)
			}
			continue
		}
		name := strings.TrimPrefix(u.Name, "refs/heads/")
		if s.Auth != nil && !s.Auth.CanPush(id, vr.Repo, string(vr.Sub), name) {
			writeNG(out, u.Name, "permission denied")
			continue
		}
		// A rewind of a root branch is pure ancestry — the advertised tip is
		// not an ancestor of the new head (docs/design/branch-protection.md
		// §4); a directory timeline keeps its own content guard below. The
		// ancestry test reads the timeline and walks, so it waits for a rule
		// on the timeline's chain — the anchor's own composed with every
		// ancestor's, so the root's reaches down: without one the write is
		// the policy's and the test has no say.
		var rewind bool
		if vr.Sub.IsRoot() && gate.protects(vr.Sub, name) {
			rewound, terr := s.Views.Rewinds(ctx, vr.Repo, name, u.New)
			if terr != nil {
				// The advertised tip could not be read, so the ancestry test
				// could not be made. A rewind let through untested is the one
				// outcome the rule exists to prevent, and the woven view would
				// not know to follow it. The update is refused, to be retried.
				log.Printf("receive-pack %s%s: /%s: tip: %v", vr.Repo, vr.Sub, name, terr)
				writeNG(out, u.Name, "branch tip unavailable")
				continue
			}
			rewind = rewound
		}
		if why := gate.refusal(vr.Sub, name, meta.Write{Rewind: rewind, Delete: u.New.IsZero()}); why != "" {
			writeNG(out, u.Name, why)
			continue
		}
		if name == "" {
			writeNG(out, u.Name, "empty branch name")
			continue
		}
		if herr := s.fireHooks(ctx, vr, id.User, hookBytes, "update", s.hookUpdates([]refUpdate{u}), false); herr != nil {
			writeNG(out, u.Name, strings.ReplaceAll(herr.Error(), "\n", " "))
			continue
		}
		if u.New.IsZero() {
			// ref deletion. A subtree deletes the branches that are its own —
			// the ones the root does not have; one the root has is the whole
			// repository's, and its deletion takes every directory's timeline
			// of that name along (docs/design/subtree-parity.md §2).
			tl := model.Timeline{Repo: vr.Repo, Anchor: vr.Sub, Name: name}
			forget := s.Views.ForgetBranch
			if !vr.Sub.IsRoot() {
				_, rerr := s.Meta.Timeline(ctx, model.Timeline{Repo: vr.Repo, Anchor: model.RootAnchor, Name: name})
				if rerr == nil {
					writeNG(out, u.Name, "shared branch: delete it in the root repository")
					continue
				}
				if !errors.Is(rerr, meta.ErrTimelineUnknown) {
					writeNG(out, u.Name, rerr.Error())
					continue
				}
			} else {
				forget = s.Views.ForgetRootBranch
			}
			expected := u.Old
			if st, serr := s.Meta.Timeline(ctx, tl); serr == nil {
				expected = st.Head // the advertised (derived) tip maps to stored state
			}
			if err := s.Meta.CASHead(ctx, tl, expected, u.New); err != nil {
				writeNG(out, u.Name, err.Error())
				continue
			}
			// The branch's woven family and cached views describe a chain
			// that is gone; a branch born again under this name is not
			// answered with them (T248, docs/design/subtree-parity.md §3).
			if ferr := forget(ctx, vr.Repo, name); ferr != nil {
				log.Printf("receive-pack %s: /%s deleted, woven reset failed: %v", vr.Repo, name, ferr)
			}
			_ = WritePacket(out, []byte("ok "+u.Name+"\n"))
			applied = append(applied, u)
			continue
		}
		// The new head must exist (this pack just ingested it, or it is an
		// already-ingested object — the re-push case, global-index lookup).
		if _, _, rerr := s.Objects.Raw(ctx, vr.Repo, u.New); rerr != nil {
			writeNG(out, u.Name, "head object missing")
			continue
		}

		if !vr.Sub.IsRoot() {
			// Ⓑ subtree-view push (docs/design/data-model.md §13): the write path touches ONLY
			// this directory's timeline — no root head CAS, no adoption merge.
			// The root view is derived on read (view.RootTip weave).
			// Under M4 convergence (docs/design/workflow.md) the update queues on the
			// per-timeline FIFO and divergent chains converge server-side;
			// otherwise the pre-M4 adopt path runs inline.
			if s.Convergence {
				if !land(u.Name) {
					continue
				}
				res := s.runSubtreeJob(ctx, vr, name, u.Old, u.New, gate)
				if res.err != nil {
					writeNG(out, u.Name, res.err.Error())
					continue
				}
				_ = WritePacket(out, []byte("ok "+u.Name+"\n"))
				applied = append(applied, u)
				s.warmView(vr.Repo, vr.Sub, name)
				continue
			}
			if !land(u.Name) {
				continue
			}
			if aerr := s.adoptSubtreePush(ctx, vr, name, u.Old, u.New, gate); aerr != nil {
				writeNG(out, u.Name, aerr.Error())
				continue
			}
			_ = WritePacket(out, []byte("ok "+u.Name+"\n"))
			applied = append(applied, u)
			s.warmView(vr.Repo, vr.Sub, name)
			continue
		}

		// Root repo: the client chain lands VERBATIM as root-local history
		// (docs/design/data-model.md §13) — its boundary parent is the advertised woven tip,
		// which the weave persists via the /.woven timeline, so the chain is
		// self-consistent root-local state; the incremental weave then
		// identity-reuses those commits (same tree, same parents).
		tl := model.Timeline{Repo: vr.Repo, Anchor: model.RootAnchor, Name: name}
		expected := u.Old
		if st, serr := s.Meta.Timeline(ctx, tl); serr == nil {
			// Race-window guard: the client's old is the advertised woven tip;
			// it must still equal the tip derivable now, else another push
			// landed in between (fetch first, git-equivalent semantics).
			if curWoven, werr := s.Views.RootTip(ctx, vr.Repo, name); werr == nil &&
				!u.Old.IsZero() && !curWoven.IsZero() && u.Old != curWoven {
				writeNG(out, u.Name, meta.ErrNonFastForward.Error())
				continue
			}
			expected = st.Head
		}
		if !land(u.Name) {
			continue
		}
		if err := s.Meta.CASHead(ctx, tl, expected, u.New); err != nil {
			writeNG(out, u.Name, err.Error())
			continue
		}
		if rewind {
			s.followRewind(ctx, vr.Repo, name)
		}
		_ = WritePacket(out, []byte("ok "+u.Name+"\n"))
		applied = append(applied, u)
		s.warmView(vr.Repo, model.RootAnchor, name)
		log.Printf("receive-pack %s: /%s → %s", vr.Repo, name, u.New)
	}
	return applied
}

// reportPush is the report phase: post-receive fires on the applied set
// only, best-effort after every CAS won (git semantics — the push is
// already applied; failures are logged). GitLab platform processing
// (events/pipelines/merge request/cache expiry) rides the same
// post-receive point — sent even when every ref was declined, so Rails'
// reference counter pairs (empty changes are a no-op there).
func (s *Server) reportPush(ctx context.Context, id auth.Identity, vr VirtualRepo, hookBytes int64, applied []refUpdate) {
	if len(applied) > 0 {
		pushAccepted.Add(1)
		_ = s.fireHooks(ctx, vr, id.User, hookBytes, "post-receive", s.hookUpdates(applied), true)
	}
	s.gitlabPostReceive(vr, applied)
}

// spoolPack streams the receive-pack body into a temp file, verifying the
// pack trailer as the bytes fly past (storage.SpoolVerifiedCopy: a trailing
// hash window, never the whole pack in memory). Returns the spooled path and
// size; the caller owns removal. The file lands in the configured spool
// directory, the system temporary directory when none is given
// (docs/storage/distribution.md §4.3).
func (s *Server) spoolPack(br *bufio.Reader) (string, int64, error) {
	tmp, err := storage.CreateSpool("banyan-push-*.pack")
	if err != nil {
		return "", 0, err
	}
	bad := func(e error) (string, int64, error) {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", 0, e
	}

	total, _, ok, cerr := storage.SpoolVerifiedCopy(tmp, br, s.Algo)
	if cerr == nil && !ok {
		cerr = fmt.Errorf("pack checksum mismatch")
	}
	if cerr != nil {
		return bad(cerr)
	}
	if err := tmp.Close(); err != nil {
		return bad(err)
	}
	return tmp.Name(), total, nil
}

// warmView pre-materializes the views the next advertisement will resolve
// after a successful push (docs/operations/performance.md P2-3, B6): a push only CASes timeline
// heads — the woven root/subtree views fold lazily on the FIRST subsequent
// clone's ref discovery. Warming right after the CAS moves that fold off
// the read path. Best-effort and asynchronous: the push response never
// waits, and the view engine is idempotent + CAS-safe against concurrent
// materialization, so a racing push is a benign lost update.
func (s *Server) warmView(repo string, sub model.AnchorPath, branch string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if sub.IsRoot() {
			_, _ = s.Views.RootTip(ctx, repo, branch)
			// Push-time projection materialization (发现⑤ ①): when this
			// face advertises refs/banyan/tree/* (gitaly mode), the first
			// cold advertisement must not pay the shared walk — derive and
			// persist the chains plus the /.woven/proj snapshot here, off
			// the read path. Standalone mode skips it: unadvertised
			// projections stay unmaterialized, and clones stay 135MiB
			// lighter at git.git scale.
			if s.AdvertiseProjections {
				if st, terr := s.Meta.Timeline(ctx, model.Timeline{Repo: repo, Anchor: model.RootAnchor, Name: branch}); terr == nil && !st.Head.IsZero() {
					s.Views.HeadsFor(repo, branch, st.Head)
				}
			}
			return
		}
		// A subtree push lands in two views: its own subtree view and the
		// root weave that folds descendant timelines in.
		_, _, _ = s.Views.SubtreeHead(ctx, repo, sub, branch)
		_, _ = s.Views.RootTip(ctx, repo, branch)
	}()
}

// refUpdate is one ref command of a receive-pack session.
type refUpdate struct {
	Old, New model.OID
	Name     string
}

// hookUpdates renders ref commands in the hook callback payload shape.
func (s *Server) hookUpdates(list []refUpdate) []hookUpdateInfo {
	out := make([]hookUpdateInfo, 0, len(list))
	for _, u := range list {
		out = append(out, hookUpdateInfo{
			Old: hookOID(u.Old, s.Algo), New: hookOID(u.New, s.Algo), Ref: u.Name,
		})
	}
	return out
}

// reportProjectionPush routes one refs/banyan/tree/<dir> update through the
// subtree write path: the update ref names the scope, the timeline branch is
// the subtree view's default (what the /tree/<dir> face pushes), and every
// guard of that path applies — per-directory auth policy, update hooks,
// rollback protection, upward assembly. Deletions and nested paths are
// declined with the same semantics the /tree/ face has. land commits the
// push's staged pack before the timeline is written.
func (s *Server) reportProjectionPush(ctx context.Context, out *bufWriter, id auth.Identity, vr VirtualRepo, u refUpdate, hookBytes int64, gate *pushRules, applied *[]refUpdate, land func(ref string) bool) {
	dir, ok := projectionRefPath(u.Name)
	if !ok {
		_ = WritePacket(out, []byte("ng "+u.Name+" projection refs address one top-level directory (refs/banyan/tree/<dir>)\n"))
		return
	}
	if !vr.Sub.IsRoot() {
		_ = WritePacket(out, []byte("ng "+u.Name+" projection refs only in the root repo\n"))
		return
	}
	if u.New.IsZero() {
		// Subtree views are derived state; the /tree/ face declines
		// deletions the same way.
		_ = WritePacket(out, []byte("ng "+u.Name+" deletion in subtree view not supported\n"))
		return
	}
	if _, _, rerr := s.Objects.Raw(ctx, vr.Repo, u.New); rerr != nil {
		_ = WritePacket(out, []byte("ng "+u.Name+" head object missing\n"))
		return
	}
	sub := model.AnchorPath("/" + dir)
	subVR := vr
	subVR.Sub = sub
	branch := s.subtreeBranchName(ctx, vr.Repo)
	if s.Auth != nil && !s.Auth.CanPush(id, vr.Repo, string(sub), branch) {
		_ = WritePacket(out, []byte("ng "+u.Name+" permission denied\n"))
		return
	}
	// The write lands on the directory's own timeline, so that timeline's
	// rule — its own and every ancestor anchor's — judges it.
	if why := gate.refusal(sub, branch, meta.Write{}); why != "" {
		_ = WritePacket(out, []byte("ng "+u.Name+" "+why+"\n"))
		return
	}
	if herr := s.fireHooks(ctx, subVR, id.User, hookBytes, "update", s.hookUpdates([]refUpdate{u}), false); herr != nil {
		_ = WritePacket(out, []byte("ng "+u.Name+" "+strings.ReplaceAll(herr.Error(), "\n", " ")+"\n"))
		return
	}
	if !land(u.Name) {
		return
	}
	if s.Convergence {
		if res := s.runSubtreeJob(ctx, subVR, branch, u.Old, u.New, gate); res.err != nil {
			_ = WritePacket(out, []byte("ng "+u.Name+" "+res.err.Error()+"\n"))
			return
		}
	} else if aerr := s.adoptSubtreePush(ctx, subVR, branch, u.Old, u.New, gate); aerr != nil {
		_ = WritePacket(out, []byte("ng "+u.Name+" "+aerr.Error()+"\n"))
		return
	}
	_ = WritePacket(out, []byte("ok "+u.Name+"\n"))
	*applied = append(*applied, u)
	s.warmView(vr.Repo, sub, branch)
}

// handleAuxRefUpdate stores refs/tags/* and any other non-heads namespace
// (docs/gateway/git-compat.md §6): a fixed pointer to an existing server-side object —
// annotated tags point at tag objects, lightweight tags at commits. The
// timeline name IS the full ref name; the head is the raw OID with no
// derived-view semantics; deletion mirrors the branch path's expected
// mapping (the advertised value equals the stored head). A ref that names
// an object lands the push's staged pack first; a deletion needs none.
func (s *Server) handleAuxRefUpdate(ctx context.Context, out *bufWriter, vr VirtualRepo, old, newHead model.OID, refName string, land func(ref string) bool) bool {
	if !vr.Sub.IsRoot() {
		_ = WritePacket(out, []byte("ng "+refName+" auxiliary refs only supported in the root repo\n"))
		return false
	}
	if !newHead.IsZero() {
		// Any object type is a valid target (unlike branch heads): resolved
		// through the global index (this push just ingested it, or it is an
		// already-stored object).
		if _, _, rerr := s.Objects.Raw(ctx, vr.Repo, newHead); rerr != nil {
			_ = WritePacket(out, []byte("ng "+refName+" target object missing\n"))
			return false
		}
		if !land(refName) {
			return false
		}
	}
	tl := model.Timeline{Repo: vr.Repo, Anchor: model.RootAnchor, Name: refName}
	expected := old
	if st, serr := s.Meta.Timeline(ctx, tl); serr == nil {
		expected = st.Head
	}
	if err := s.Meta.CASHead(ctx, tl, expected, newHead); err != nil {
		_ = WritePacket(out, []byte("ng "+refName+" "+err.Error()+"\n"))
		return false
	}
	_ = WritePacket(out, []byte("ok "+refName+"\n"))
	log.Printf("receive-pack %s: %s → %s", vr.Repo, refName, newHead)
	return true
}

// adoptSubtreePush is the v5 write path for subtree pushes (docs/design/data-model.md §13):
//
//	① content-level check (race-window guard, unchanged): admit only when old's X-view tree == the current merged
//	  head's X-view tree — consecutive pushes admitted / stale cross-view rejected (prevents silent rollback) /
//	  post-pull admitted;
//	② subtree timeline CAS advance: the first push anchors via EnsureTimeline
//	  (head=merged head, base=root divergence point); later pushes use the current local head as expected.
//
// No root-side write: the root view is derived on read (view.RootTip), so a
// subtree push contends on exactly one CAS — its own directory's timeline.
func (s *Server) adoptSubtreePush(ctx context.Context, vr VirtualRepo, branch string, old, newHead model.OID, gate *pushRules) error {
	curTip, rootLocal, err := s.Views.SubtreeHead(ctx, vr.Repo, vr.Sub, branch)
	if err != nil {
		return err
	}
	if rootLocal.IsZero() && curTip.IsZero() {
		// A branch the root does not have, and the directory keeps none yet:
		// it is born with this push (docs/design/subtree-parity.md §2).
		return s.birthSubtreeBranch(ctx, vr, branch, old, newHead)
	}
	if curTip.IsZero() {
		// Zero tip covers a root branch not yet born and a path with no
		// history in it — worded so neither case claims the other.
		return fmt.Errorf("subtree view %s unavailable (no commits visible at this path)", vr.Sub)
	}
	// Content-level staleness guard, both sides (docs/design/data-model.md §13):
	//   local side — old must match the combined view tip X-content
	//     (consecutive pushes pass; a divergent peer local push rejects —
	//     the v4 race-window rule);
	//   root side — old must CONTAIN the current projection tip: by OID
	//     ancestry, by identical X content, or by the projection's X-tree
	//     already recorded in old's history. The last form matters after a
	//     rebase recovery: the client's chain holds a cross-view REWRITE of
	//     the projection (different OID) plus newer local content, so it is
	//     ahead of, not stale against, the root side.
	if !old.IsZero() {
		if !s.sameXView(vr, old, curTip) {
			return meta.ErrNonFastForward
		}
		if projTip, perr := s.Views.ProjectionTip(vr.Repo, vr.Sub, rootLocal); perr == nil &&
			!projTip.IsZero() && !s.Views.Descends(vr.Repo, old, projTip) && !s.sameXView(vr, old, projTip) {
			projTree := model.OID("")
			if pci, ciErr := s.Objects.CommitInfo(vr.Repo, projTip); ciErr == nil {
				projTree = pci.Tree
			}
			if projTree.IsZero() || !s.Views.TreeKnown(vr.Repo, old, projTree) {
				return meta.ErrNonFastForward
			}
		}
	}

	// ② subtree timeline CAS. First push: EnsureTimeline anchors at the merged head
	// (head=curTip, base=root divergence point); expected is that anchored head.
	localTL := model.Timeline{Repo: vr.Repo, Anchor: vr.Sub, Name: branch}
	localTip := curTip
	if st, terr := s.Meta.Timeline(ctx, localTL); terr == nil {
		localTip = st.Head
	} else if terr := s.Meta.EnsureTimeline(ctx, localTL, curTip, s.rootLocalHead(ctx, vr.Repo, branch)); terr != nil {
		return terr
	}
	// Rollback guard (force-push revival, docs/gateway/git-compat.md §6a): git's wire protocol
	// cannot signal "force" — the client-side ancestry check is all that
	// --force bypasses, and old is always the advertised tip — so a client
	// that fetches, rewinds (reset --hard) or rewrites away peers' commits
	// and pushes --force presents old=curTip: the staleness guards above
	// pass and the CAS would silently rewind the directory timeline. Under
	// convergence the fast path never even shows the merge train (the
	// client's true base is erased from the wire). The pushed chain must
	// carry the current tip's content forward — by ancestry (plain
	// fast-forward), by identical X content (no-op), or by the current X
	// tree recorded in the chain's history (a content-preserving rewrite,
	// the T18 rebase-recovery shape). A rewind that drops content is refused
	// (the revert route keeps history moving forward) — UNLESS the rewrite
	// may land: a rule on the timeline's chain decides alone, by its
	// force_push or an administrator's standing
	// (docs/design/branch-protection.md §4); without a rule the repository's
	// force-push switch does. Either way the rewind lands as an explicit
	// administrative rewrite and every woven view rebuilds from the new
	// source chains (ResetWoven below re-derives parent/root commits).
	forward := s.Views.Descends(vr.Repo, newHead, curTip) ||
		s.sameXView(vr, newHead, curTip) ||
		s.treeKnownXView(vr, newHead, curTip)
	if !forward && !s.rewindMayLand(ctx, gate, vr, branch) {
		return ErrForceRewind
	}

	if err := s.Meta.CASHead(ctx, localTL, localTip, newHead); err != nil {
		return err
	}
	if !forward {
		// The rewind landed, by a rule's leave or the force-push switch: drop
		// the /.woven family so the next materialization re-weaves every
		// scope from the
		// new source chains (docs/gateway/git-compat.md §6a). Failure is logged, not fatal —
		// the rewind itself already landed; views then degrade to a stale
		// incremental fold until the next reset or restart.
		if rerr := s.Views.ResetWoven(ctx, vr.Repo, branch); rerr != nil {
			log.Printf("force-push %s%s: woven reset failed: %v", vr.Repo, vr.Sub, rerr)
		} else {
			log.Printf("force-push %s%s: /%s rewound, woven views reset", vr.Repo, vr.Sub, branch)
		}
		return nil
	}
	log.Printf("subtree %s%s: /%s → %s (root-local untouched)", vr.Repo, vr.Sub, branch, newHead)
	return nil
}

// repoForcePush reads the repo-level force-push switch (docs/gateway/git-compat.md §6a): a
// per-push metadata lookup — pushes are not hot-path enough to need a cache,
// and the switch must take effect without restarts.
func (s *Server) repoForcePush(ctx context.Context, repo string) bool {
	info, err := s.Meta.GetRepo(ctx, repo)
	return err == nil && info.ForcePush
}

func (s *Server) rootLocalHead(ctx context.Context, repo, branch string) model.OID {
	state, err := s.Meta.Timeline(ctx, model.Timeline{Repo: repo, Anchor: model.RootAnchor, Name: branch})
	if err != nil {
		return ""
	}
	return state.Head
}

// birthSubtreeBranch lands the first push of a branch the root does not
// have: the directory's own timeline, headed by the pushed chain
// (docs/design/subtree-parity.md §2). No fast-forward test is made — nothing
// was there to roll back. The timeline's base is the root-local head of the
// repository's default branch at that moment; it only bounds the local
// segment when a view weaves. Two first pushes of one name race on the
// create: the first lands, the other is told to fetch.
func (s *Server) birthSubtreeBranch(ctx context.Context, vr VirtualRepo, branch string, old, newHead model.OID) error {
	if !old.IsZero() {
		// The client names a tip, and the branch is not there: it was deleted
		// under the client, or never was. Git's answer to that is the same.
		return meta.ErrNonFastForward
	}
	def := s.defaultBranch(ctx, vr.Repo)
	tl := model.Timeline{Repo: vr.Repo, Anchor: vr.Sub, Name: branch}
	if err := s.Meta.EnsureTimeline(ctx, tl, newHead, s.rootLocalHead(ctx, vr.Repo, def)); err != nil {
		return err
	}
	// EnsureTimeline leaves a timeline that exists as it is: one that is
	// there by now is another first push, and this chain is not it.
	st, err := s.Meta.Timeline(ctx, tl)
	if err != nil {
		return err
	}
	if st.Head != newHead {
		return meta.ErrNonFastForward
	}
	log.Printf("subtree %s%s: /%s born at %s (the root has no such branch)", vr.Repo, vr.Sub, branch, newHead)
	return nil
}

// ErrForceRewind rejects a subtree update whose chain drops the current
// tip's content (force-push revival): the non-fast-forward prefix keeps
// git's client-side wording, the suffix names the recovery route.
var ErrForceRewind = fmt.Errorf("non-fast-forward: update would rewind the timeline (fetch & rebase, or revert)")

// sameXView is the content-level fast-forward check: whether two commits have the same
// tree under the path-X view (X-view normalization: a full-repo tree maps to its X subtree; a tree lacking X's first segment ⇒ the tree itself
// is the X-view root tree — the mixed scope of subtree-side commits / view tips).
func (s *Server) sameXView(vr VirtualRepo, a, b model.OID) bool {
	ia, err := s.Objects.CommitInfo(vr.Repo, a)
	if err != nil {
		return false
	}
	ib, err := s.Objects.CommitInfo(vr.Repo, b)
	if err != nil {
		return false
	}
	ta := s.xviewTree(vr, ia.Tree)
	tb := s.xviewTree(vr, ib.Tree)
	return !ta.IsZero() && ta == tb
}

// xviewTree normalizes a tree to the X view (docs/design/data-model.md §10 mixed scope).
// treeKnownXView reports whether the X-view tree of tip is already recorded
// somewhere in head's ancestry — the rollback guard's content-preserving
// rewrite recognition (cross-view rewrites carry identical X trees).
func (s *Server) treeKnownXView(vr VirtualRepo, head, tip model.OID) bool {
	info, err := s.Objects.CommitInfo(vr.Repo, tip)
	if err != nil {
		return false
	}
	tree := s.xviewTree(vr, info.Tree)
	if tree.IsZero() {
		return false
	}
	return s.Views.TreeKnown(vr.Repo, head, tree)
}

func (s *Server) xviewTree(vr VirtualRepo, tree model.OID) model.OID {
	lookup := s.Objects.Lookup(vr.Repo)
	segs := vr.Sub.Segments()
	if len(segs) == 0 {
		return tree
	}
	t, err := lookup.Tree(tree)
	if err != nil {
		return ""
	}
	for _, e := range t.Entries {
		if e.Name == segs[0] {
			return model.SubtreeAt(lookup, tree, vr.Sub)
		}
	}
	return tree // tree lacks X's first segment ⇒ it is itself the X-view root tree
}
