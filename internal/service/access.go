package service

import (
	"context"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func (s *Service) RepoAccess() []gh.RepoAccess { return s.w.RepoAccess() }

func (s *Service) accessBlocked(repo string) bool { return s.w.AccessBlocked(repo) }

func (s *Service) blockedRepos() []string { return s.w.BlockedRepos() }

func (s *Service) unclaimableRepos() []string { return s.w.UnclaimableRepos() }

func (s *Service) writeReviewAvailable(owner, repo string) bool {
	return s.w.WriteReviewAvailable(owner, repo)
}

func (s *Service) CanWriteReview(owner, repo string) error {
	return s.w.CanWriteReview(owner, repo)
}

// CheckRepoAccess runs the same read-only diagnosis as the daemon without
// fetching, scheduling or modifying pulls. It does not require a database.
func (s *Service) CheckRepoAccess(ctx context.Context, cfg store.Config) []gh.RepoAccess {
	return s.w.CheckRepoAccess(ctx, cfg)
}

func (s *Service) WatchedRepoNames(cfg store.Config) []string { return s.w.WatchedRepoNames(cfg) }
