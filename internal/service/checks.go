package service

import (
	"context"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

// checksAllowEnqueue reports whether a candidate watch head may be enqueued
// under wait_for_checks: no checks or passed checks allow it, failed checks
// skip the head, and pending checks hold it until they have been pending for
// more than 30 minutes since the head was first seen.
func (s *Service) checksAllowEnqueue(ctx context.Context, settings store.WatchSettings, owner, repoName, repoKey string, number int, sha string, headSeen, now time.Time) bool {
	state, err := s.w.HeadChecks(ctx, settings.Interval, owner, repoName, sha)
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
		s.w.LogChecksOnce("checks failed "+key, "checks failed on %s#%d %s; not reviewing this head", repoKey, number, short)
		return false
	case gh.ChecksPending:
		if now.Sub(headSeen) >= 30*time.Minute {
			s.logf("checks still pending after 30m on %s#%d %s; reviewing anyway", repoKey, number, short)
			return true
		}
		s.w.LogChecksOnce("checks waiting "+key, "waiting for checks on %s#%d %s", repoKey, number, short)
		return false
	}
	return true
}
