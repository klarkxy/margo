package watch

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
)

type headChecksEntry struct {
	user      string
	client    *gh.Client
	state     gh.ChecksState
	at        time.Time
	expiresAt time.Time
}

func (w *Watcher) HeadChecks(ctx context.Context, interval time.Duration, owner, repo, sha string) (gh.ChecksState, error) {
	key := strings.ToLower(owner+"/"+repo) + "@" + strings.ToLower(sha)
	now := w.now()
	w.mu.Lock()
	user, ghClient := w.user, w.github
	entry, ok := w.checksCache[key]
	w.mu.Unlock()
	if ok && entry.client == ghClient && entry.user == user && now.Sub(entry.at) < interval {
		return entry.state, nil
	}
	if ghClient == nil {
		return gh.ChecksNone, errors.New("github client not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	state, err := ghClient.HeadChecks(gh.WithReadClass(w.readContext(ctx), gh.ReadCI), owner, repo, sha)
	if err != nil {
		return gh.ChecksNone, err
	}
	now = w.now()
	var expiresAt time.Time
	if interval > 0 {
		expiresAt = now.Add(interval)
	}
	w.mu.Lock()
	if ctx.Err() != nil || w.user != user || w.github != ghClient {
		w.mu.Unlock()
		return gh.ChecksNone, context.Canceled
	}
	if w.checksCache == nil {
		w.checksCache = map[string]headChecksEntry{}
	}
	for k, e := range w.checksCache {
		if !e.expiresAt.IsZero() && !now.Before(e.expiresAt) {
			delete(w.checksCache, k)
		}
	}
	w.checksCache[key] = headChecksEntry{user: user, client: ghClient, state: state, at: now, expiresAt: expiresAt}
	w.mu.Unlock()
	return state, nil
}
