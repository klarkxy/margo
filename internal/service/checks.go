package service

import (
	"context"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

type headChecksEntry struct {
	state gh.ChecksState
	at    time.Time
}

// headChecksState returns the cached checks state of one commit, querying
// GitHub at most once per watch interval for each (repo, sha).
func (s *Service) headChecksState(ctx context.Context, settings store.WatchSettings, owner, repoName, repoKey, sha string) (gh.ChecksState, error) {
	key := repoKey + "@" + strings.ToLower(sha)
	s.mu.Lock()
	entry, ok := s.checksCache[key]
	s.mu.Unlock()
	if ok && s.now().Sub(entry.at) < settings.Interval {
		return entry.state, nil
	}
	state, err := s.github.HeadChecks(ctx, owner, repoName, sha)
	if err != nil {
		return gh.ChecksNone, err
	}
	s.mu.Lock()
	if s.checksCache == nil {
		s.checksCache = map[string]headChecksEntry{}
	}
	s.checksCache[key] = headChecksEntry{state: state, at: s.now()}
	s.mu.Unlock()
	return state, nil
}

func (s *Service) logChecksOnce(key, format string, args ...any) {
	s.mu.Lock()
	if s.checksLogged == nil {
		s.checksLogged = map[string]bool{}
	}
	seen := s.checksLogged[key]
	s.checksLogged[key] = true
	s.mu.Unlock()
	if !seen {
		s.logf(format, args...)
	}
}

// checksAllowEnqueue reports whether a candidate watch head may be enqueued
// under wait_for_checks: no checks or passed checks allow it, failed checks
// skip the head, and pending checks hold it until they have been pending for
// more than 30 minutes since the head was first seen.
func (s *Service) checksAllowEnqueue(ctx context.Context, settings store.WatchSettings, owner, repoName, repoKey string, number int, sha string, headSeen, now time.Time) bool {
	state, err := s.headChecksState(ctx, settings, owner, repoName, repoKey, sha)
	if err != nil {
		// A checks API failure must never block reviews.
		s.logOnce("checks "+repoKey, err)
		return true
	}
	short := sha
	if len(short) > 7 {
		short = short[:7]
	}
	key := repoKey + "@" + strings.ToLower(sha)
	switch state {
	case gh.ChecksFailed:
		s.logChecksOnce("checks failed "+key, "checks failed on %s#%d %s; not reviewing this head", repoKey, number, short)
		return false
	case gh.ChecksPending:
		if now.Sub(headSeen) >= 30*time.Minute {
			s.logf("checks still pending after 30m on %s#%d %s; reviewing anyway", repoKey, number, short)
			return true
		}
		s.logChecksOnce("checks waiting "+key, "waiting for checks on %s#%d %s", repoKey, number, short)
		return false
	}
	return true
}
