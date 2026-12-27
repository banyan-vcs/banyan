// Package service is banyan's protocol-agnostic core (docs/gateway/service-api.md): the single
// place where domain operations live. Frontends — httpd's JSON RPC (rpc),
// Gitaly gRPC (planned) and gitwire's smart HTTP — stay thin (parse, auth,
// serialize) and depend only on this layer; protocol types never appear here.
//
// Write-path invariant (docs/gateway/service-api.md §2): "publish" (append a commit to a
// directory timeline via head CAS) has exactly one implementation —
// CreateCommit — shared by the CLI commit RPC and (after the Gitaly
// frontend lands) GitLab's receive path.
package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
	"github.com/banyan-vcs/banyan/internal/view"
)

// Service wires the storage layer, the view engine and the object service
// into the domain operations exposed by every frontend.
type Service struct {
	Meta    meta.MetaStore
	Objects *storage.ObjectService
	Views   *view.Service
	Algo    model.HashAlgo
}

func New(meta meta.MetaStore, objects *storage.ObjectService, algo model.HashAlgo) *Service {
	return &Service{Meta: meta, Objects: objects, Views: view.New(meta, objects, algo), Algo: algo}
}

// ErrBaseMoved is the changeset conflict (docs/client/cli.md §4.2): the client's base
// commit is no longer the timeline head — pull --rebase and retry.
type ErrBaseMoved struct {
	Current model.OID
}

func (e *ErrBaseMoved) Error() string {
	return fmt.Sprintf("base moved: current head is %s", e.Current)
}

// ErrInvalidArg marks client-side contract violations (bad path, hash
// mismatch, missing object) — mapped to HTTP 400 by the rpc frontend.
type ErrInvalidArg struct{ Reason string }

func (e *ErrInvalidArg) Error() string { return e.Reason }

func invalid(format string, args ...any) error {
	return &ErrInvalidArg{Reason: fmt.Sprintf(format, args...)}
}

// Translate maps a service error to the stable error-envelope code
// (docs/gateway/service-api.md §3.2). Frontends translate codes to transport status / exit codes.
func Translate(err error) (code string, data any) {
	var base *ErrBaseMoved
	var moved *ErrRefMoved
	var force *ErrForceRequired
	var shared *ErrSharedBranch
	switch {
	case err == nil:
		return "", nil
	case errors.As(err, &base):
		return "CONFLICT_BASE_MOVED", map[string]string{"head": string(base.Current)}
	case errors.As(err, &moved):
		return "CONFLICT_REF_CAS", map[string]string{"head": string(moved.Current)}
	case errors.As(err, &force):
		return "FORCE_REQUIRED", map[string]string{"repo": force.Repo, "ref": force.Ref}
	case errors.As(err, &shared):
		return "SHARED_BRANCH", map[string]string{"repo": shared.Repo, "sub": string(shared.Sub), "ref": shared.Ref}
	case errors.Is(err, meta.ErrNonFastForward):
		return "CONFLICT_REF_CAS", nil
	case errors.Is(err, meta.ErrRepoNotFound),
		errors.Is(err, model.ErrObjectNotFound),
		errors.Is(err, meta.ErrPackNotFound),
		errors.Is(err, meta.ErrTimelineUnknown),
		errors.Is(err, meta.ErrMergeRequestUnknown),
		errors.Is(err, meta.ErrGroupUnknown),
		errors.Is(err, meta.ErrMemberUnknown),
		errors.Is(err, meta.ErrSSHKeyUnknown),
		errors.Is(err, meta.ErrTokenUnknown),
		errors.Is(err, ErrBranchMissing):
		return "NOT_FOUND", nil
	case errors.Is(err, meta.ErrGroupExists):
		return "CONFLICT_GROUP", nil
	case errors.Is(err, meta.ErrRepoExists), errors.Is(err, meta.ErrRepoRenamedAway):
		// A repository name that is taken, or retired by a rename, was
		// picked by the caller. It answered INTERNAL until the CLI drove
		// the route.
		return "CONFLICT_REPO_NAME", nil
	case errors.Is(err, meta.ErrRepoRenaming):
		// A rename fence stands over the name: the write waits until it
		// lifts. A state that passes read as a server fault.
		return "CONFLICT_REPO_RENAMING", nil
	case errors.Is(err, meta.ErrMergeRequestState):
		return "CONFLICT_MERGE_REQUEST", nil
	case errors.Is(err, meta.ErrRepoCycle),
		errors.Is(err, meta.ErrRepoDepth),
		errors.Is(err, meta.ErrMergeRequestInvalid),
		errors.Is(err, meta.ErrBranchRuleInvalid),
		errors.Is(err, meta.ErrGroupInvalid),
		errors.Is(err, meta.ErrMemberInvalid),
		errors.Is(err, meta.ErrMemberRank),
		errors.Is(err, meta.ErrSSHKeyInvalid),
		errors.Is(err, meta.ErrSSHKeyExists),
		errors.Is(err, meta.ErrCommentUnknown):
		// A refused hierarchy link or a failed merge request/rule/group/member/key
		// validation is a client-input problem, not a server fault — the
		// parent the caller picked loops or nests too deep
		// (docs/design/data-model.md §14), or the merge request / branch
		// rule / group / member grant / ssh key failed its store validation
		// (the inheritance guard included: a direct grant wants strictly
		// above; one key, one account). A comment that is not there, or a
		// reply named where a thread head is wanted, is the same kind of
		// mistake — it answered INTERNAL until the CLI drove the route.
		return "INVALID_ARG", nil
	default:
		var conflict *ErrSyncConflict
		if errors.As(err, &conflict) {
			return "CONFLICT_SYNC_CONFLICT", map[string]any{"commit": string(conflict.Commit), "paths": conflict.Paths}
		}
		var nm *ErrMergeRequestNotMergeable
		if errors.As(err, &nm) {
			return "CONFLICT_MERGE_REQUEST", map[string]any{"reason": nm.Reason, "conflicts": nm.Conflicts}
		}
		var unsupported *ErrSyncUnsupported
		if errors.As(err, &unsupported) {
			return "SYNC_UNSUPPORTED", nil
		}
		var bad *ErrInvalidArg
		if errors.As(err, &bad) {
			return "INVALID_ARG", nil
		}
		return "INTERNAL", nil
	}
}

// --- common helpers ---

// parseSub canonicalizes the optional sub argument ("" = root repo).
func parseSub(sub string) (model.AnchorPath, error) {
	if sub == "" {
		return model.RootAnchor, nil
	}
	p, err := model.ParseAnchorPath(sub)
	if err != nil {
		return "", invalid("sub: %v", err)
	}
	return p, nil
}

// defaultBranchOf resolves the repo's default branch ("main" fallback,
// mirroring gitwire's advertisement behavior).
func (s *Service) defaultBranchOf(ctx context.Context, repo string) (string, error) {
	info, err := s.Meta.GetRepo(ctx, repo)
	if err != nil {
		return "", err
	}
	return info.DefaultBranchName(), nil
}

// viewHead resolves the (virtual) repo's current view head and its tree
// (docs/gateway/git-compat.md §6): root repo → woven tip; subtree repo → subtree view head.
// rootLocal carries the root-local head for subtree timelines (EnsureTimeline
// base). A zero head means "no commits yet" (root repo only).
func (s *Service) viewHead(ctx context.Context, repo string, sub model.AnchorPath, branch string) (head, tree, rootLocal model.OID, err error) {
	if sub.IsRoot() {
		head, err = s.Views.RootTip(ctx, repo, branch)
		if err != nil {
			return "", "", "", err
		}
		if head.IsZero() {
			return "", "", "", nil // empty repo: first-commit semantics
		}
	} else {
		head, rootLocal, err = s.Views.SubtreeHead(ctx, repo, sub, branch)
		if err != nil {
			return "", "", "", err
		}
		if head.IsZero() {
			return "", "", "", fmt.Errorf("subtree view %s%s unavailable", repo, sub)
		}
	}
	ci, err := s.Objects.CommitInfo(repo, head)
	if err != nil {
		return "", "", "", err
	}
	return head, ci.Tree, rootLocal, nil
}

// revisionHead is the commit a reader's revision names when it is no
// branch of the repository: a tag's — through the tag object, when the tag
// is annotated — or a commit spelled by its id. Every read takes "a branch
// name or revision" (the contract), and a file or a log is wanted as of a
// release or an older commit as much as at a branch's tip. False when it
// is neither, or when it names anything but a commit.
func (s *Service) revisionHead(ctx context.Context, repo, rev string) (model.OID, bool) {
	head := model.OID(rev)
	name := rev // refs/tags/x is spelled in full; a bare name is a tag's
	if !strings.HasPrefix(rev, "refs/") {
		name = "refs/tags/" + rev
	}
	if st, err := s.Meta.Timeline(ctx, model.Timeline{Repo: repo, Anchor: model.RootAnchor, Name: name}); err == nil {
		head = st.Head
	}
	if head.IsZero() {
		return "", false
	}
	typ, raw, err := s.Objects.Raw(ctx, repo, head)
	if err != nil {
		return "", false
	}
	switch typ {
	case model.CommitType:
		return head, true
	case model.TagType:
		tag, err := model.DecodeTag(raw)
		if err != nil {
			return "", false
		}
		return tag.Object, true
	}
	return "", false
}

// SubtreeRev is the commit a revision names at a directory
// (docs/design/subtree-parity.md §5): a branch's view head there — a root
// branch's projection with the directory's commits folded in, or a branch of
// the directory's own — and, where no branch of that name has a view, what
// it names in the root: a tag's or a commit's id. An empty revision is the
// default branch's. Zero when nothing of the name stands anywhere.
func (s *Service) SubtreeRev(ctx context.Context, repo, sub, rev string) (model.OID, error) {
	ap, err := parseSub(sub)
	if err != nil {
		return "", err
	}
	if ap.IsRoot() {
		if head, ok := s.revisionHead(ctx, repo, rev); ok {
			return head, nil
		}
		return s.Views.RootTip(ctx, repo, rev)
	}
	if rev == "" {
		if rev, err = s.defaultBranchOf(ctx, repo); err != nil {
			return "", err
		}
	}
	head, _, err := s.Views.SubtreeHead(ctx, repo, ap, rev)
	if err != nil {
		return "", err
	}
	if head.IsZero() {
		head, _ = s.revisionHead(ctx, repo, rev)
	}
	return head, nil
}

// revisionTree is the tree a reader's revision names when it is no branch
// (revisionHead); zero when it names no commit.
func (s *Service) revisionTree(ctx context.Context, repo, rev string) model.OID {
	head, ok := s.revisionHead(ctx, repo, rev)
	if !ok {
		return ""
	}
	ci, err := s.Objects.CommitInfo(repo, head)
	if err != nil {
		return ""
	}
	return ci.Tree
}

// --- repo registry (CLI repo ls; create stays M5 with auth) ---

type RepoSummary struct {
	ID            string `json:"id"`
	DefaultBranch string `json:"defaultBranch"`
	Algorithm     string `json:"algorithm"`
	// Parent is the hierarchy link (docs/design/data-model.md §14): the parent repo's
	// name, empty for a root — the web tree and `repo ls` group by it.
	Parent string `json:"parent,omitempty"`
	// Description is the display one-liner (the repository list truncates it).
	Description string `json:"description,omitempty"`
	// UpdatedAt is the default branch's latest commit time (committer
	// clock), 0 for an empty repository — the list's "recently updated"
	// column. Best-effort: a repo whose head cannot resolve answers 0
	// rather than failing the whole listing.
	UpdatedAt int64 `json:"updatedAt,omitempty"`
	// Owner is the repository owner (docs/design/branch-protection.md §6):
	// empty when the record names none. Where the caller stands is the
	// owner resource's answer — one policy question per repository, which
	// a listing of many does not make.
	Owner string `json:"owner,omitempty"`
}

func (s *Service) ListRepos(ctx context.Context) ([]RepoSummary, error) {
	repos, err := s.Meta.ListRepos(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]RepoSummary, 0, len(repos))
	for _, r := range repos {
		algo := "sha1"
		if r.Algo == model.SHA256 {
			algo = "sha256"
		}
		var updated int64
		if tip, err := s.Views.RootTip(ctx, r.ID, r.DefaultBranch); err == nil && !tip.IsZero() {
			if ci, err := s.Objects.CommitInfo(r.ID, tip); err == nil {
				updated = ci.When
			}
		}
		out = append(out, RepoSummary{
			ID: r.ID, DefaultBranch: r.DefaultBranch, Algorithm: algo, Parent: r.Parent,
			Description: r.Description, UpdatedAt: updated, Owner: r.Owner,
		})
	}
	return out, nil
}

// --- object transport (docs/client/cli.md §3.1: content-addressed direct fetch) ---

// GetObject returns an object's type and raw bytes (cat / lazy backfill).
func (s *Service) GetObject(ctx context.Context, repo string, oid model.OID) (model.ObjectType, []byte, error) {
	return s.Objects.Raw(ctx, repo, oid)
}

// PutObject is one uploaded object (CLI blob upload before a commit; the
// hash is verified against the claimed type — content addressing is the
// integrity contract, docs/gateway/service-api.md §3.3).
type PutObject struct {
	OID  model.OID `json:"oid"`
	Type string    `json:"type"`
	Data []byte    `json:"data"`
}

// PutObjects verifies and persists a batch of objects as one pack.
func (s *Service) PutObjects(ctx context.Context, repo string, objs []PutObject) error {
	if _, err := s.Meta.GetRepo(ctx, repo); err != nil {
		return err
	}
	if len(objs) == 0 {
		return nil
	}
	blobs := map[model.OID][]byte{}
	trees := map[model.OID][]byte{}
	commits := map[model.OID][]byte{}
	tags := map[model.OID][]byte{}
	for _, o := range objs {
		t := model.ObjectType(o.Type)
		switch t {
		case model.BlobType, model.TreeType, model.CommitType, model.TagType:
		default:
			return invalid("object %s: unknown type %q", o.OID, o.Type)
		}
		if got := model.ObjectOID(t, o.Data, s.Algo); got != o.OID {
			return invalid("object %s: hash mismatch (computed %s as %s)", o.OID, got, t)
		}
		switch t {
		case model.BlobType:
			blobs[o.OID] = o.Data
		case model.TreeType:
			trees[o.OID] = o.Data
		case model.CommitType:
			commits[o.OID] = o.Data
		case model.TagType:
			tags[o.OID] = o.Data
		}
	}
	var buf bytes.Buffer
	if err := storage.EncodePack(&buf, blobs, trees, commits, tags); err != nil {
		return err
	}
	_, err := s.Objects.IngestPack(ctx, repo, buf.Bytes())
	return err
}

// --- resolve (CLI cat: rev:path → object pointer) ---

type ResolveRequest struct {
	Repo string `json:"repo"`
	Sub  string `json:"sub,omitempty"`
	Rev  string `json:"rev,omitempty"` // branch; "" = default
	Path string `json:"path"`
}

type ResolveResult struct {
	Type string    `json:"type"` // blob | tree
	OID  model.OID `json:"oid"`
	Size int       `json:"size"`
}

func (s *Service) Resolve(ctx context.Context, req ResolveRequest) (*ResolveResult, error) {
	sub, err := parseSub(req.Sub)
	if err != nil {
		return nil, err
	}
	branch := req.Rev
	if branch == "" {
		if branch, err = s.defaultBranchOf(ctx, req.Repo); err != nil {
			return nil, err
		}
	}
	_, tree, _, err := s.viewHead(ctx, req.Repo, sub, branch)
	if err != nil {
		return nil, err
	}
	if tree.IsZero() && sub.IsRoot() && branch != "" {
		// No branch of that name holds commits: a tag or a commit's id.
		tree = s.revisionTree(ctx, req.Repo, branch)
	}
	if tree.IsZero() {
		return nil, fmt.Errorf("%w: repo %s is empty", model.ErrObjectNotFound, req.Repo)
	}
	segs, err := splitRelPath(req.Path)
	if err != nil {
		return nil, err
	}
	lookup := s.Objects.Lookup(req.Repo)
	cur := tree
	for i, seg := range segs {
		t, err := lookup.Tree(cur)
		if err != nil {
			return nil, err
		}
		var entry *model.TreeEntry
		for j := range t.Entries {
			if t.Entries[j].Name == seg {
				entry = &t.Entries[j]
				break
			}
		}
		if entry == nil {
			return nil, fmt.Errorf("%w: %s", model.ErrObjectNotFound, req.Path)
		}
		if i == len(segs)-1 {
			typ := "blob"
			if entry.IsDir {
				typ = "tree"
			}
			size := 0
			if !entry.IsDir {
				if t, data, rerr := s.Objects.Raw(ctx, req.Repo, entry.Target); rerr == nil && t == model.BlobType {
					size = len(data)
				}
			}
			return &ResolveResult{Type: typ, OID: entry.Target, Size: size}, nil
		}
		if !entry.IsDir {
			return nil, fmt.Errorf("%w: %s is not a directory", model.ErrObjectNotFound, seg)
		}
		cur = entry.Target
	}
	return &ResolveResult{Type: "tree", OID: cur}, nil
}

// --- placement + cluster status (docs/storage/ha.md §3/§6; no-ops semantics in all-in-one) ---

// SetPlacement records a repo's replica target (0 restores the cluster default).
func (s *Service) SetPlacement(ctx context.Context, repo string, replicas int) error {
	if replicas < 0 {
		return invalid("replicas must be >= 0")
	}
	return s.Meta.SetPlacement(ctx, repo, replicas)
}

func (s *Service) GetPlacement(ctx context.Context, repo string) (int, error) {
	return s.Meta.GetPlacement(ctx, repo)
}

// SetForcePush toggles the repo-level force-push switch (docs/gateway/git-compat.md §6a): off
// (default) keeps the subtree rollback guard; on, rewind-shaped subtree
// updates land and rebuild the woven views.
func (s *Service) SetForcePush(ctx context.Context, repo string, enabled bool) error {
	return s.Meta.SetForcePush(ctx, repo, enabled)
}

// GetForcePush reads the switch (RepoInfo carries it; this wrapper keeps the
// RPC surface uniform).
func (s *Service) GetForcePush(ctx context.Context, repo string) (bool, error) {
	info, err := s.Meta.GetRepo(ctx, repo)
	if err != nil {
		return false, err
	}
	return info.ForcePush, nil
}

// healthSource is implemented by the cluster meta.MetaStore (RemoteMeta); in
// all-in-one mode Meta does not implement it and cluster status is empty.
type healthSource interface {
	HealthyNodes(ctx context.Context) ([]meta.NodeInfo, error)
}

// ClusterNodes reports the storage-node health view (cluster mode only).
func (s *Service) ClusterNodes(ctx context.Context) ([]meta.NodeInfo, error, bool) {
	hs, ok := s.Meta.(healthSource)
	if !ok {
		return nil, nil, false
	}
	nodes, err := hs.HealthyNodes(ctx)
	return nodes, err, true
}

// --- timelines / repack (diagnostics and admin passthrough) ---

type TimelineSummary struct {
	Anchor string    `json:"anchor"`
	Name   string    `json:"name"`
	Head   model.OID `json:"head"`
	Ref    string    `json:"ref,omitempty"`
}

func (s *Service) Timelines(ctx context.Context, repo string) ([]TimelineSummary, error) {
	tls, err := s.Meta.ListAllTimelines(ctx, repo)
	if err != nil {
		return nil, err
	}
	out := make([]TimelineSummary, 0, len(tls))
	for _, tl := range tls {
		sum := TimelineSummary{Anchor: string(tl.Anchor), Name: tl.Name}
		if st, err := s.Meta.Timeline(ctx, tl); err == nil {
			sum.Head = st.Head
		}
		if tl.Anchor.IsRoot() && !isAuxRefName(tl.Name) {
			sum.Ref = tl.RefName()
		} else if isAuxRefName(tl.Name) {
			sum.Ref = tl.Name
		}
		out = append(out, sum)
	}
	return out, nil
}

func (s *Service) Repack(ctx context.Context, repo string, threshold int) (storage.RepackResult, error) {
	return s.Objects.Repack(ctx, repo, threshold, 0) // 0 = default merge byte cap
}

// RepoSize reports the repo's scale statistics (docs/operations/performance.md §6): total pack
// bytes and pack count.
func (s *Service) RepoSize(ctx context.Context, repo string) (bytes int64, packs int, err error) {
	if _, err = s.Meta.GetRepo(ctx, repo); err != nil {
		return 0, 0, err
	}
	list, lerr := s.Meta.ListPacks(ctx, repo)
	if lerr != nil {
		return 0, 0, lerr
	}
	bytes, err = s.Objects.RepoBytes(ctx, repo)
	return bytes, len(list), err
}
