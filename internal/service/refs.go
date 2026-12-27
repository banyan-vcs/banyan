package service

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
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
// root repo → woven view per branch + verbatim aux refs; subtree repo → the
// subtree view head (heads-only, views are derived).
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
		head, _, _, err := s.viewHead(ctx, repo, ap, def)
		if err != nil {
			return nil, err
		}
		if head.IsZero() {
			return []Ref{}, nil
		}
		return []Ref{
			{Name: "HEAD", Head: head},
			{Name: "refs/heads/" + def, Head: head},
		}, nil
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

// RefUpdate is one ref write on a root-repo timeline: old zero = create,
// new zero = delete. Branches map to root timelines; auxiliary refs (tags
// etc.) to their full-name timelines — the same storage as gitwire's
// receive-pack path, so both frontends stay interchangeable.
type RefUpdate struct {
	Repo string    `json:"repo"`
	Name string    `json:"name"`
	Old  model.OID `json:"old"`
	New  model.OID `json:"new"`
	// Force is said for a deletion of the repository's default branch, and
	// — where the caller stands above the branch's rule — for a rewrite or
	// a deletion on a ruled branch.
	Force bool `json:"force,omitempty"`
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
	tl := model.Timeline{Repo: req.Repo, Anchor: model.RootAnchor, Name: req.Name}
	branch := ""
	if strings.HasPrefix(req.Name, "refs/heads/") {
		name := strings.TrimPrefix(req.Name, "refs/heads/")
		if name == "" || strings.Contains(name, "/") {
			return invalid("branch name %q invalid in this context", req.Name)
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
