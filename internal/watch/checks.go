package watch

import (
	"context"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
)

type headChecksEntry struct {
	state gh.ChecksState
	at    time.Time
}

// HeadChecks returns the cached checks state of one commit, querying
// GitHub at most once per watch interval for each (repo, sha).
func (w *Watcher) HeadChecks(ctx context.Context, interval time.Duration, owner, repo, sha string) (gh.ChecksState, error) {
	key := strings.ToLower(owner+"/"+repo) + "@" + strings.ToLower(sha)
	w.mu.Lock()
	entry, ok := w.checksCache[key]
	w.mu.Unlock()
	if ok && w.now().Sub(entry.at) < interval {
		return entry.state, nil
	}
	state, err := w.github.HeadChecks(ctx, owner, repo, sha)
	if err != nil {
		return gh.ChecksNone, err
	}
	w.mu.Lock()
	if w.checksCache == nil {
		w.checksCache = map[string]headChecksEntry{}
	}
	w.checksCache[key] = headChecksEntry{state: state, at: w.now()}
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
