package service

import (
	"context"
	"errors"

	"github.com/banyan-vcs/banyan/internal/meta"
)

// ErrGroupsUnavailable is returned when a caller requests a group label on a
// metadata plane that does not implement meta.GroupStore.
var ErrGroupsUnavailable = errors.New("groups not available on this deployment's metadata plane")

// CreateRepoOptions holds the initial metadata applied atomically with repo
// creation. Any failed write rolls the freshly created repository back.
type CreateRepoOptions struct {
	Name        string
	Owner       string
	Parent      string
	Group       string
	Description string
}

// CreateRepoWithMetadata creates a repository and applies its initial owner,
// parent, group, and description all-or-nothing: a failure at any step rolls
// back the created repository.
func (s *Service) CreateRepoWithMetadata(ctx context.Context, opts CreateRepoOptions) error {
	if err := s.Meta.CreateRepo(ctx, opts.Name, s.Algo); err != nil {
		return err
	}
	rollback := func() { _ = s.Meta.DeleteRepo(ctx, opts.Name) }
	if opts.Owner != "" {
		if err := s.Meta.SetRepoOwner(ctx, opts.Name, opts.Owner); err != nil {
			rollback()
			return err
		}
	}
	if opts.Parent != "" {
		if err := s.Meta.SetRepoParent(ctx, opts.Name, opts.Parent); err != nil {
			rollback()
			return err
		}
	}
	if opts.Group != "" {
		gs, ok := s.Meta.(meta.GroupStore)
		if !ok {
			rollback()
			return ErrGroupsUnavailable
		}
		if err := gs.SetRepoGroup(ctx, opts.Name, opts.Group); err != nil {
			rollback()
			return err
		}
	}
	if opts.Description != "" {
		if err := s.Meta.SetRepoDescription(ctx, opts.Name, opts.Description); err != nil {
			rollback()
			return err
		}
	}
	return nil
}
