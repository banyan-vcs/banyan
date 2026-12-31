package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/view"
)

// isAuxRefName: any refs/<ns>/<name> outside refs/heads is an auxiliary ref
// (tags, notes, custom namespaces) stored verbatim under the full ref name
// (docs/gateway/git-compat.md §6).
func isAuxRefName(name string) bool {
	return strings.HasPrefix(name, "refs/")
}

// Ref is one externally visible ref of a (virtual) repo.
type Ref struct {
	Name string    `json:"name"` // HEAD | refs/heads/<b> | refs/tags/<t> | refs/<ns>/<name>
	Head model.OID `json:"head"`
}

// ListRefs mirrors gitwire's advertisement (docs/gateway/git-compat.md §6) over the JSON API:
// root repo → woven view per branch + verbatim aux refs; subtree repo → every
// branch's view at the directory (heads-only, views are derived).
func (s *Service) ListRefs(ctx context.Context, repo string, sub string) ([]Ref, error) {
	ap, err := parseSub(sub)
	if err != nil {
		return nil, err
	}
	def, err := s.defaultBranchOf(ctx, repo)
	if err != nil {
		return nil, err
	}
	if !ap.IsRoot() {
		return s.listSubtreeRefs(ctx, repo, ap, def)
	}
	// One reading of the timelines answers every branch: the stored heads
	// and the views woven from them (docs/storage/distribution.md §5).
	tips, err := s.Views.ReadTips(ctx, repo)
	if err != nil {
		return nil, err
	}
	var roots []model.Timeline
	var branches []string
	for _, tl := range tips.Timelines() {
		if tl.Anchor != model.RootAnchor {
			continue
		}
		roots = append(roots, tl)
		if !isAuxRefName(tl.Name) {
			branches = append(branches, tl.Name)
		}
	}
	heads, _ := s.Views.RootTips(ctx, repo, branches, tips) // a branch whose view fails is left out
	var refs []Ref
	if tip := heads[def]; !tip.IsZero() {
		refs = append(refs, Ref{Name: "HEAD", Head: tip})
	}
	for _, tl := range roots {
		if isAuxRefName(tl.Name) {
			if head := tips.Head(repo, tl.Anchor, tl.Name); !head.IsZero() {
				refs = append(refs, Ref{Name: tl.Name, Head: head})
			}
			continue
		}
		if tip := heads[tl.Name]; !tip.IsZero() {
			refs = append(refs, Ref{Name: tl.RefName(), Head: tip})
		}
	}
	return refs, nil
}

// listSubtreeRefs is a directory's listing, the advertisement's
// (docs/design/subtree-parity.md §2): each root branch's view at the path
// and each branch of the directory's own. A branch whose view at the path is
// empty is left out — the path never existed in its history — and HEAD
// points at the default branch.
func (s *Service) listSubtreeRefs(ctx context.Context, repo string, sub model.AnchorPath, def string) ([]Ref, error) {
	tips, err := s.Views.ReadTips(ctx, repo)
	if err != nil {
		return nil, err
	}
	names := view.SubtreeNames(tips, sub)
	heads, err := s.Views.SubtreeHeads(ctx, repo, sub, names, tips)
	if err != nil {
		return nil, err
	}
	refs := make([]Ref, 0, len(names)+1)
	for _, name := range names {
		if head := heads[name]; !head.IsZero() {
			if name == def {
				refs = append(refs, Ref{Name: "HEAD", Head: head})
			}
			refs = append(refs, Ref{Name: "refs/heads/" + name, Head: head})
		}
	}
	return refs, nil
}

// RefUpdate is one ref write: on a root-repo timeline, or — with Sub — a
// branch of a subtree's own. old zero = create, new zero = delete. Branches
// map to root timelines; auxiliary refs (tags etc.) to their full-name
// timelines — the same storage as gitwire's receive-pack path, so both
// frontends stay interchangeable.
type RefUpdate struct {
	Repo string    `json:"repo"`
	Name string    `json:"name"`
	Old  model.OID `json:"old"`
	New  model.OID `json:"new"`
	// Force is said for a deletion of the repository's default branch, and
	// — where the caller stands above the branch's rule — for a rewrite or
	// a deletion on a ruled branch.
	Force bool `json:"force,omitempty"`
	// Sub is a subtree path such as /lib: the write is the directory's own
	// (docs/design/subtree-parity.md §5), a branch the root does not have,
	// created or deleted. Empty is the root repository.
	Sub string `json:"sub,omitempty"`
}

// ErrForceRequired is the checked write's refusal to delete the
// repository's default branch: a clone would answer an empty repository
// from there on. Only Force lifts it — rank does not. The ref CAS asks the
// same of a rewrite or a deletion on a branch under a rule
// (docs/design/branch-protection.md §4); Rule says which of the two asked.
type ErrForceRequired struct {
	Repo string
	Ref  string
	Rule bool
}

func (e *ErrForceRequired) Error() string {
	if e.Rule {
		return fmt.Sprintf("%s is under a branch rule: say force to rewrite or delete it", e.Ref)
	}
	return fmt.Sprintf("%s is the default branch of %s", e.Ref, e.Repo)
}

// ErrRefMoved is the checked ref write's conflict: the ref is at Current,
// not at the Old the client read.
type ErrRefMoved struct {
	Ref     string
	Current model.OID
}

func (e *ErrRefMoved) Error() string {
	return fmt.Sprintf("%s: %s is at %s", meta.ErrNonFastForward, e.Ref, e.Current)
}

// Is keeps the error a ErrNonFastForward for the callers that branch on it.
func (e *ErrRefMoved) Is(target error) bool { return target == meta.ErrNonFastForward }

// ErrSharedBranch is a subtree's ref write on a name the root has: the
// branch is the whole repository's, and the subtree's doors do not write it
// (docs/design/subtree-parity.md §2).
type ErrSharedBranch struct {
	Repo string
	Sub  model.AnchorPath
	Ref  string
}

func (e *ErrSharedBranch) Error() string {
	return fmt.Sprintf("%s in %s%s is a branch of the whole repository", e.Ref, e.Repo, e.Sub)
}

// branchNameProblem is why a branch name cannot be one, "" when it can:
// git's rules for a branch (git check-ref-format --branch), slashes allowed
// between the components. A git client refuses these names before the wire;
// the JSON ref write and the gitaly faces have no such client in front, so
// they ask here.
func branchNameProblem(name string) string {
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "a control character in it"
		}
	}
	switch {
	case name == "":
		return "empty"
	case strings.HasPrefix(name, "-"):
		return "begins with a dash"
	case name == "@" || strings.Contains(name, "@{"):
		return "@ on its own and @{ are git's own"
	case strings.Contains(name, ".."):
		return "two dots in a row"
	case strings.ContainsAny(name, " ~^:?*[\\"):
		return "a space or one of ~^:?*[\\ in it"
	case strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.Contains(name, "//"):
		return "an empty path component"
	case strings.HasSuffix(name, "."):
		return "ends with a dot"
	}
	for _, seg := range strings.Split(name, "/") {
		if strings.HasPrefix(seg, ".") {
			return "a component beginning with a dot"
		}
		if strings.HasSuffix(seg, ".lock") {
			return "a component ending in .lock"
		}
	}
	return ""
}

// UpdateRef moves a ref unconditionally: an existing timeline is rewritten
// whatever Old says. It is the system write — the in-process callers (gitaly
// forks, snapshot restores, imports, the demo seed) already hold the
// authority and pass no Old.
func (s *Service) UpdateRef(ctx context.Context, req RefUpdate) error {
	return s.updateRef(ctx, req, false)
}

// UpdateRefChecked is the API write: Old must equal the head the client
// read, which is the value ListRefs advertises. A branch advertises its
// woven root view while the timeline stores the pre-weave head, so the
// comparison is against the advertised value and the CAS against the stored
// one. Zero Old on an existing ref and a stale Old on a delete both answer
// ErrRefMoved; UpdateRef would have moved or deleted the ref without a word.
// Deleting the default branch takes Force; the ref handler asks the same of
// a rewrite or a deletion on a branch under a rule.
func (s *Service) UpdateRefChecked(ctx context.Context, req RefUpdate) error {
	return s.updateRef(ctx, req, true)
}

func (s *Service) updateRef(ctx context.Context, req RefUpdate, checked bool) error {
	if _, err := s.Meta.GetRepo(ctx, req.Repo); err != nil {
		return err
	}
	// Git writes a zero as all-zero hex; the API also takes the empty string.
	req.Old, req.New = req.Old.NormalizeZero(), req.New.NormalizeZero()
	if !strings.HasPrefix(req.Name, "refs/") || !strings.Contains(strings.TrimPrefix(req.Name, "refs/"), "/") {
		return invalid("ref name %q: want refs/<ns>/<name>", req.Name)
	}
	// refs/banyan/* is the reserved subtree-projection namespace (docs/integration/gitlab-integration.md
	// §7): it is derived state on the git wire — a verbatim write here
	// would shadow the projection with a phantom aux ref. Pushes through
	// git's receive-pack route to the subtree write path instead.
	if strings.HasPrefix(req.Name, "refs/banyan/") {
		return invalid("ref %q: refs/banyan/* is the reserved subtree-projection namespace", req.Name)
	}
	if !req.New.IsZero() {
		if _, _, err := s.Objects.Raw(ctx, req.Repo, req.New); err != nil {
			return invalid("target object %s missing", req.New)
		}
	}
	if req.Sub != "" {
		sub, err := parseSub(req.Sub)
		if err != nil {
			return err
		}
		if !sub.IsRoot() {
			return s.updateSubtreeRef(ctx, req, sub, checked)
		}
	}
	tl := model.Timeline{Repo: req.Repo, Anchor: model.RootAnchor, Name: req.Name}
	branch := ""
	if strings.HasPrefix(req.Name, "refs/heads/") {
		name := strings.TrimPrefix(req.Name, "refs/heads/")
		// A branch name may hold slashes, as on the git wire: a pushed
		// feature/x is a root timeline of that name, and every caller of
		// this write — a server-side import, a restore — lands such a
		// branch as git would. Each component keeps git's rules, so the
		// doors no git client stands in front of let in the same names.
		if why := branchNameProblem(name); why != "" {
			return invalid("branch name %q: %s", req.Name, why)
		}
		tl.Name = name
		branch = name
	}
	// The stored head is read before the advertised one: a writer landing
	// in between then fails the CAS below instead of being overwritten.
	expected := req.Old
	if st, err := s.Meta.Timeline(ctx, tl); err == nil {
		expected = st.Head // the advertised value maps to the stored head
	}
	if checked {
		advertised := expected
		if branch != "" {
			var err error
			if advertised, err = s.Views.RootTip(ctx, req.Repo, branch); err != nil {
				return err
			}
		}
		if req.Old != advertised {
			return &ErrRefMoved{Ref: req.Name, Current: advertised}
		}
		// The default branch goes only with Force, on any deployment: the
		// ref is the repository's HEAD, and with it gone a clone answers
		// an empty repository. The guard is the checked write's; the system
		// write holds the authority already.
		if req.New.IsZero() && branch != "" && !expected.IsZero() && !req.Force {
			def, err := s.defaultBranchOf(ctx, req.Repo)
			if err != nil {
				return err
			}
			if def == branch {
				return &ErrForceRequired{Repo: req.Repo, Ref: req.Name}
			}
		}
	}
	if err := s.Meta.CASHead(ctx, tl, expected, req.New); err != nil {
		return err
	}
	// A deleted branch takes its woven family with it (T248,
	// docs/design/subtree-parity.md §3): its anchors describe a chain that
	// is gone, and a branch born again under the same name would be
	// advertised at it. A root deletion takes the branch's timeline at every
	// directory too (docs/design/subtree-parity.md §2). Every door that
	// deletes through here — the JSON ref write, gitaly's ref and
	// housekeeping paths — gets the reset the git face gives a deletion. Only
	// this branch's cached views go; the other branches keep theirs.
	if branch != "" && req.New.IsZero() {
		if ferr := s.Views.ForgetRootBranch(ctx, req.Repo, branch); ferr != nil {
			log.Printf("refs %s: /%s deleted, woven reset failed: %v", req.Repo, branch, ferr)
		}
	}
	return nil
}

// updateSubtreeRef is a directory's ref write (docs/design/subtree-parity.md
// §5): a branch the root does not have, created or deleted. A name the root
// has is the whole repository's and answers ErrSharedBranch. The checked
// write creates and deletes only — the head of a subtree's branch moves by
// push or commit, the doors that carry the content guards; the system write
// moves it as it moves a root branch. old is the head the listing answered,
// the view's; the CAS is against the stored one.
func (s *Service) updateSubtreeRef(ctx context.Context, req RefUpdate, sub model.AnchorPath, checked bool) error {
	branch, isBranch := strings.CutPrefix(req.Name, "refs/heads/")
	if !isBranch || branch == "" || strings.Contains(branch, "/") {
		return invalid("ref %q: a subtree has branches only, refs/heads/<branch> in one segment", req.Name)
	}
	if _, err := s.Meta.Timeline(ctx, model.Timeline{Repo: req.Repo, Anchor: model.RootAnchor, Name: branch}); err == nil {
		return &ErrSharedBranch{Repo: req.Repo, Sub: sub, Ref: req.Name}
	} else if !errors.Is(err, meta.ErrTimelineUnknown) {
		return err
	}
	tl := model.Timeline{Repo: req.Repo, Anchor: sub, Name: branch}
	stored, known, err := s.storedHead(ctx, tl)
	if err != nil {
		return err
	}
	advertised := func() (model.OID, error) {
		if !known {
			return "", nil
		}
		head, _, _, err := s.viewHead(ctx, req.Repo, sub, branch)
		return head, err
	}
	switch {
	case req.New.IsZero():
		if checked {
			head, err := advertised()
			if err != nil {
				return err
			}
			if req.Old != head {
				return &ErrRefMoved{Ref: req.Name, Current: head}
			}
		}
		if err := s.Meta.CASHead(ctx, tl, stored, req.New); err != nil {
			return err
		}
		// The same reset a deletion gets everywhere (T248, T253): the
		// name's woven family and cached views describe a chain that is gone.
		if ferr := s.Views.ForgetBranch(ctx, req.Repo, branch); ferr != nil {
			log.Printf("refs %s%s: /%s deleted, woven reset failed: %v", req.Repo, sub, branch, ferr)
		}
		return nil
	case known && checked:
		// A move is not this door's, and a create onto a name that stands
		// is one in disguise.
		head, err := advertised()
		if err != nil {
			return err
		}
		return &ErrRefMoved{Ref: req.Name, Current: head}
	case checked && !req.Old.IsZero():
		// A client naming a tip for a branch that is not there.
		return &ErrRefMoved{Ref: req.Name, Current: ""}
	case known:
		// The system write moves the branch whatever Old says.
		return s.Meta.CASHead(ctx, tl, stored, req.New)
	}
	// The branch is born: nothing was there to roll back, and the timeline's
	// base is the default branch's root-local head at that moment — the
	// boundary of the local segment when a view weaves it
	// (docs/design/subtree-parity.md §2). EnsureTimeline leaves a timeline
	// that exists as it is, so one that stands by now is another writer's.
	if err := s.Meta.EnsureTimeline(ctx, tl, req.New, s.rootLocalHead(ctx, req.Repo)); err != nil {
		return err
	}
	st, err := s.Meta.Timeline(ctx, tl)
	if err != nil {
		return err
	}
	if st.Head != req.New {
		return &ErrRefMoved{Ref: req.Name, Current: st.Head}
	}
	return nil
}

// rootLocalHead is the root-local head of the repository's default branch,
// what a directory timeline forks from. Unknown reads as none.
func (s *Service) rootLocalHead(ctx context.Context, repo string) model.OID {
	def, err := s.defaultBranchOf(ctx, repo)
	if err != nil {
		return ""
	}
	st, err := s.Meta.Timeline(ctx, model.Timeline{Repo: repo, Anchor: model.RootAnchor, Name: def})
	if err != nil {
		return ""
	}
	return st.Head
}
