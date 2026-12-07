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

func (s *Service) unclaimableRepos() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var repos []string
	for repo := range s.pendingReconcile {
		repos = append(repos, repo)
	}
	for repo, status := range s.repoAccess {
		if status.Blocked && !s.pendingReconcile[repo] {
			repos = append(repos, repo)
		}
	}
	holdUntilAccessible := func(repo string) {
		// Readable private repos can run jobs without treating their absence
		// from owner discovery as a reason to close their pulls.
		status := s.repoAccess[repo]
		if !s.pendingReconcile[repo] && !status.Blocked && status.ReadPulls != gh.AccessAvailable && status.WriteReview != gh.AccessAvailable {
			repos = append(repos, repo)
		}
	}
	for repo := range s.vanishedPrivate {
		holdUntilAccessible(repo)
	}
	for repo := range s.vanishedUnknown {
		holdUntilAccessible(repo)
	}
	return repos
}

// writeReviewAvailable reports whether the review account is confirmed to
// have write access to the repo. Locked conversations can only be reviewed
// by collaborators, so unconfirmed access must treat locked pull requests as
// ineligible.
func (s *Service) writeReviewAvailable(owner, repo string) bool {
	s.mu.Lock()
	status := s.repoAccess[strings.ToLower(owner+"/"+repo)]
	s.mu.Unlock()
	return status.WriteReview == gh.AccessAvailable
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
	s.checkWatchedRepoAccess(ctx, cfg, nil)
	return s.RepoAccess()
}

func (s *Service) checkWatchedRepoAccess(ctx context.Context, cfg store.Config, outcome *pollOutcome) {
	s.refreshDiscoveredRepos(ctx, cfg, outcome)
	if s.checkRepoAccess(ctx, cfg) {
		s.refreshDiscoveredRepos(ctx, cfg, outcome)
	}
}

func (s *Service) checkRepoAccess(ctx context.Context, cfg store.Config) bool {
	repos := s.effectiveWatchRepos(cfg)
	explicitWatch := explicitlyWatchedRepos(cfg)
	confirmMissing := make(map[string]bool)
	s.mu.Lock()
	owners := map[string]bool{}
	for _, owner := range watchedOwners(cfg) {
		owners[strings.ToLower(owner)] = true
		for _, repo := range s.discovered[strings.ToLower(owner)] {
			if repo.Private && !repo.Fork && !repo.Archived && !repo.Disabled {
				confirmMissing[strings.ToLower(discoveredRepoName(owner, repo))] = true
			}
		}
	}
	watched := make(map[string]bool, len(repos))
	for _, repo := range repos {
		watched[strings.ToLower(repo.Name)] = true
	}
	includeVanished := func(key string, due bool) {
		if !watched[key] {
			watched[key] = true
			if due {
				repos = append(repos, store.RepoConfig{Name: key})
			}
		}
	}
	for key := range s.vanishedPrivate {
		owner, _, _ := splitRepo(key)
		if !owners[owner] {
			delete(s.vanishedPrivate, key)
		} else {
			confirmMissing[key] = true
			includeVanished(key, s.discoveryAuthoritative[owner])
		}
	}
	now := s.now()
	for key, deadline := range s.vanishedUnknown {
		owner, _, _ := splitRepo(key)
		status := s.repoAccess[key]
		if !owners[owner] {
			delete(s.vanishedUnknown, key)
		} else if s.discoveryAuthoritative[owner] && !now.Before(deadline) && !status.Blocked &&
			status.ReadPulls != gh.AccessAvailable && status.WriteReview != gh.AccessAvailable {
			if !explicitWatch[key] {
				s.holdForReconciliationLocked(key)
			}
			delete(s.vanishedUnknown, key)
		} else {
			includeVanished(key, s.discoveryAuthoritative[owner] && now.Sub(status.CheckedAt) >= blockedAccessInterval)
		}
	}
	for key := range s.repoAccess {
		if !watched[key] {
			delete(s.repoAccess, key)
		}
	}
	s.mu.Unlock()
	return s.probeRepoAccess(ctx, repos, confirmMissing, explicitWatch)
}

func (s *Service) recheckBlockedAccess(ctx context.Context, cfg store.Config) {
	var due []store.RepoConfig
	now := s.now()
	s.mu.Lock()
	for _, status := range s.repoAccess {
		if status.Blocked && now.Sub(status.CheckedAt) >= blockedAccessInterval {
			due = append(due, store.RepoConfig{Name: status.Repo})
		}
	}
	s.mu.Unlock()
	s.probeRepoAccess(ctx, due, nil, explicitlyWatchedRepos(cfg))
}

func explicitlyWatchedRepos(cfg store.Config) map[string]bool {
	explicitWatch := map[string]bool{}
	for _, repo := range cfg.Repos {
		if repo.EffectiveWatchMode() == store.RepoWatchInclude {
			explicitWatch[strings.ToLower(repo.Name)] = true
		}
	}
	return explicitWatch
}

func (s *Service) probeRepoAccess(ctx context.Context, repos []store.RepoConfig, confirmMissing, explicitWatch map[string]bool) bool {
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
				vanishedPrivate := s.vanishedPrivate[key]
				unknownUntil := s.vanishedUnknown[key]
				unknownVisibility := !unknownUntil.IsZero()
				s.mu.Unlock()
				rateLimited := func() bool {
					remaining, reset, ok := s.github.RateLimit()
					return ok && remaining < 10 && reset.After(now)
				}
				var check *gh.AccessCheck
				if !rateLimited() {
					check = accessCheck()
				}
				sameReviewer := check == nil || check.Reviewer() == "" || previous.Reviewer == "" ||
					strings.EqualFold(previous.Reviewer, check.Reviewer())
				wasBlocked := previous.Blocked && sameReviewer
				if wasBlocked && now.Sub(previous.CheckedAt) < blockedAccessInterval {
					continue
				}
				if check == nil || rateLimited() || check.RateLimited() {
					if wasBlocked {
						previous.CheckedAt = now
						s.mu.Lock()
						s.repoAccess[key] = previous
						s.mu.Unlock()
					} else if !sameReviewer {
						s.mu.Lock()
						delete(s.repoAccess, key)
						s.mu.Unlock()
					}
					continue
				}
				probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				unknownOwnerRepo := unknownVisibility && !explicitWatch[key]
				confirm := explicitWatch[key] || confirmMissing[key]
				if wasBlocked {
					confirm = !unknownOwnerRepo
				}
				status := check.Repo(probeCtx, owner, repo, now, confirm)
				cancel()
				invitationGone := unknownOwnerRepo && status.MissingWithoutInvite
				canReconcile := status.KnownPublic || status.ExcludedFromOwnerWatch || status.RenamedTo != "" ||
					(invitationGone && !now.Before(unknownUntil))
				if status.WriteReview == gh.AccessUndetermined && !status.PublicPullAccess && wasBlocked &&
					!invitationGone && !(canReconcile && (vanishedPrivate || unknownVisibility)) {
					status.Blocked = true
					if status.InviteURL == "" {
						status.InviteURL = previous.InviteURL
					}
					if status.Reviewer == "" {
						status.Reviewer = previous.Reviewer
					}
				}
				s.mu.Lock()
				if s.repoAccess == nil {
					s.repoAccess = make(map[string]gh.RepoAccess)
				}
				s.repoAccess[key] = status
				canReview := status.ReadPulls == gh.AccessAvailable || status.WriteReview == gh.AccessAvailable
				var visibilityErr error
				if explicitWatch[key] && (canReconcile || canReview) {
					delete(s.pendingReconcile, key)
				} else if canReconcile && (vanishedPrivate || unknownVisibility) {
					s.holdForReconciliationLocked(key)
				}
				if canReconcile {
					delete(s.vanishedUnknown, key)
				}
				if canReconcile || status.Blocked {
					delete(s.vanishedPrivate, key)
				}
				if unknownVisibility && !canReconcile && status.KnownPrivate && status.WriteReview == gh.AccessPending {
					if s.vanishedPrivate == nil {
						s.vanishedPrivate = map[string]bool{}
					}
					s.vanishedPrivate[key] = true
					delete(s.vanishedUnknown, key)
					visibilityErr = s.rememberPrivateInvitationLocked(owner, key)
				}
				recovered := previous.Blocked && !status.Blocked
				readableUnlistedPrivate := (vanishedPrivate || unknownVisibility) && !canReconcile && status.KnownPrivate && canReview
				if recovered || readableUnlistedPrivate {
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
				s.logOnce("save private invitation for "+key, visibilityErr)
				if recovered || readableUnlistedPrivate {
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

func (s *Service) holdForReconciliationLocked(repo string) {
	if s.pendingReconcile == nil {
		s.pendingReconcile = make(map[string]bool)
	}
	s.pendingReconcile[repo] = true
}
