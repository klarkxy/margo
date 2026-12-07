package service

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

const blockedAccessInterval = time.Minute

func (s *Service) RepoAccess() []gh.RepoAccess {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]gh.RepoAccess, 0, len(s.repoAccess))
	for _, status := range s.repoAccess {
		out = append(out, status)
	}
	slices.SortFunc(out, func(a, b gh.RepoAccess) int {
		return strings.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo))
	})
	return out
}

func (s *Service) accessBlocked(repo string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.repoAccess[strings.ToLower(repo)].Blocked
}

func (s *Service) blockedRepos() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var repos []string
	for repo, status := range s.repoAccess {
		if status.Blocked {
			repos = append(repos, repo)
		}
	}
	return repos
}

func (s *Service) CanWriteReview(owner, repo string) error {
	s.mu.Lock()
	status := s.repoAccess[strings.ToLower(owner+"/"+repo)]
	s.mu.Unlock()
	if !status.Blocked {
		return nil
	}
	return fmt.Errorf("%w: review access for %s is blocked; check %s", runner.ErrRefused, status.Repo, status.SettingsURL)
}

// CheckRepoAccess runs the same read-only diagnosis as the daemon without
// fetching, scheduling or modifying pulls. It does not require a database.
func (s *Service) CheckRepoAccess(ctx context.Context, cfg store.Config) []gh.RepoAccess {
	s.refreshDiscoveredRepos(ctx, cfg, nil)
	s.checkRepoAccess(ctx, s.effectiveWatchRepos(cfg))
	return s.RepoAccess()
}

func (s *Service) checkRepoAccess(ctx context.Context, repos []store.RepoConfig) bool {
	watched := make(map[string]bool, len(repos))
	for _, repo := range repos {
		watched[strings.ToLower(repo.Name)] = true
	}
	for _, old := range s.RepoAccess() {
		key := strings.ToLower(old.Repo)
		if watched[key] {
			continue
		}
		s.mu.Lock()
		delete(s.repoAccess, key)
		s.mu.Unlock()
	}
	return s.probeRepoAccess(ctx, repos)
}

func (s *Service) recheckBlockedAccess(ctx context.Context) {
	var due []store.RepoConfig
	now := s.now()
	s.mu.Lock()
	for _, status := range s.repoAccess {
		if status.Blocked && now.Sub(status.CheckedAt) >= blockedAccessInterval {
			due = append(due, store.RepoConfig{Name: status.Repo})
		}
	}
	s.mu.Unlock()
	s.probeRepoAccess(ctx, due)
}

func (s *Service) probeRepoAccess(ctx context.Context, repos []store.RepoConfig) bool {
	if len(repos) == 0 {
		return false
	}
	accessCheck := sync.OnceValue(func() *gh.AccessCheck {
		identityCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return s.github.NewAccessCheck(identityCtx)
	})
	var next atomic.Int64
	var discoveryInvalidated atomic.Bool
	var wg sync.WaitGroup
	for range min(len(repos), maxPollConcurrency) {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1) - 1)
				if i >= len(repos) {
					return
				}
				owner, repo, ok := splitRepo(repos[i].Name)
				if !ok {
					continue
				}
				key := strings.ToLower(repos[i].Name)
				now := s.now()
				s.mu.Lock()
				previous := s.repoAccess[key]
				s.mu.Unlock()
				if previous.Blocked && now.Sub(previous.CheckedAt) < blockedAccessInterval {
					continue
				}
				rateLimited := func() bool {
					remaining, reset, ok := s.github.RateLimit()
					return ok && remaining < 10 && reset.After(now)
				}
				var check *gh.AccessCheck
				if !rateLimited() {
					check = accessCheck()
				}
				if check == nil || rateLimited() {
					if previous.Blocked {
						previous.CheckedAt = now
						s.mu.Lock()
						s.repoAccess[key] = previous
						s.mu.Unlock()
					}
					continue
				}
				probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				status := check.Repo(probeCtx, owner, repo, now)
				cancel()
				if status.WriteReview == gh.AccessUndetermined && !status.PublicPullAccess && previous.Blocked {
					status.Blocked = true
				}
				s.mu.Lock()
				if s.repoAccess == nil {
					s.repoAccess = make(map[string]gh.RepoAccess)
				}
				s.repoAccess[key] = status
				if previous.Blocked && !status.Blocked {
					ownerKey := strings.ToLower(owner)
					if discovered, ok := s.discovered[ownerKey]; ok && !slices.ContainsFunc(discovered, func(repo gh.Repo) bool {
						return strings.EqualFold(discoveredRepoName(owner, repo), status.Repo)
					}) {
						delete(s.discoveryAt, ownerKey)
						s.discoveryAuthoritative[ownerKey] = false
						discoveryInvalidated.Store(true)
					}
				}
				s.mu.Unlock()
				if previous.Blocked && !status.Blocked {
					s.Wake()
				}
			}
		})
	}
	wg.Wait()
	if discoveryInvalidated.Load() {
		s.github.InvalidateAffiliatedRepos()
		return true
	}
	return false
}
