package watch

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
)

type headChecksEntry struct {
	state     gh.ChecksState
	at        time.Time
	expiresAt time.Time
}

// HeadChecks returns the cached checks state of one commit, querying
// GitHub at most once per watch interval for each (repo, sha).
func (w *Watcher) HeadChecks(ctx context.Context, interval time.Duration, owner, repo, sha string) (gh.ChecksState, error) {
	key := strings.ToLower(owner+"/"+repo) + "@" + strings.ToLower(sha)
	now := w.now()
	w.mu.Lock()
	entry, ok := w.checksCache[key]
	w.mu.Unlock()
	if ok && now.Sub(entry.at) < interval {
		return entry.state, nil
	}
	ghClient := w.GitHub()
	if ghClient == nil {
		return gh.ChecksNone, errors.New("github client not configured")
	}
	state, err := ghClient.HeadChecks(ctx, owner, repo, sha)
	if err != nil {
		return gh.ChecksNone, err
	}
	now = w.now()
	var expiresAt time.Time
	if interval > 0 {
		expiresAt = now.Add(interval)
	}
	w.mu.Lock()
	if w.checksCache == nil {
		w.checksCache = map[string]headChecksEntry{}
	}
	for k, e := range w.checksCache {
		if !e.expiresAt.IsZero() && !now.Before(e.expiresAt) {
			delete(w.checksCache, k)
		}
	}
	w.checksCache[key] = headChecksEntry{state: state, at: now, expiresAt: expiresAt}
	w.mu.Unlock()
	return state, nil
}

func (w *Watcher) LogChecksOnce(key, format string, args ...any) {
	w.mu.Lock()
	if w.checksLogged == nil {
		w.checksLogged = map[string]bool{}
	}
	seen := w.checksLogged[key]
	w.checksLogged[key] = true
	w.mu.Unlock()
	if !seen {
		w.logf(format, args...)
	}
}
