package importer

import (
	"context"
	"errors"
	"time"

	"github.com/banyan-vcs/banyan/internal/service"
)

// ErrRepoAlreadyExists is returned when an import targets an existing repo.
var ErrRepoAlreadyExists = errors.New("repository already exists — imports land on fresh names only")

// FetchError wraps an upstream fetch failure during ImportRepo so callers
// can distinguish fetch errors from metadata/validation errors.
type FetchError struct {
	Err error
}

func (e *FetchError) Error() string { return e.Err.Error() }
func (e *FetchError) Unwrap() error { return e.Err }

// ImportRepoRequest describes a synchronous remote repository import.
type ImportRepoRequest struct {
	Name                string
	URL                 string
	SourceAuthorization string
	Owner               string
}

// ImportRepoResult summarizes a completed repository import.
type ImportRepoResult struct {
	Repo          string
	Refs          int
	DefaultBranch string
	URL           string
}

// ImportRepo creates a fresh repository, assigns its owner, fetches all refs
// from the remote URL, and adopts the remote's default branch. On any failure
// it rolls back the newly created repository.
func ImportRepo(ctx context.Context, svc *service.Service, req ImportRepoRequest) (*ImportRepoResult, error) {
	if _, err := svc.Meta.GetRepo(ctx, req.Name); err == nil {
		return nil, ErrRepoAlreadyExists
	}
	if err := svc.Meta.CreateRepo(ctx, req.Name, svc.Algo); err != nil {
		return nil, err
	}
	// The importer owns what it imports (docs/design/branch-protection.md §6).
	if req.Owner != "" {
		if err := svc.Meta.SetRepoOwner(ctx, req.Name, req.Owner); err != nil {
			_ = svc.Meta.DeleteRepo(ctx, req.Name)
			return nil, err
		}
	}

	// The fetch outlives the request only in wall-clock terms — it runs on
	// a bounded background context so a slow remote cannot be cancelled by
	// the caller disconnecting, and cannot hang the server forever.
	fetchCtx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	res, err := Fetch(fetchCtx, svc.Objects, svc, req.Name, req.URL, req.SourceAuthorization, true)
	if err != nil {
		_ = svc.Objects.DeleteRepo(context.Background(), req.Name)
		return nil, &FetchError{Err: err}
	}
	if res.DefaultBranch != "" && res.DefaultBranch != "main" {
		_ = svc.Meta.SetDefaultBranch(fetchCtx, req.Name, res.DefaultBranch)
	}
	return &ImportRepoResult{
		Repo:          req.Name,
		Refs:          res.Refs,
		DefaultBranch: res.DefaultBranch,
		URL:           req.URL,
	}, nil
}
