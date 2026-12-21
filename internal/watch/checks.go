package watch

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
)

type freshHeadChecksKey struct{}

// WithFreshHeadChecks bypasses the previous result for a recovery read.
// The new result retains the normal cache lifetime.
func WithFreshHeadChecks(ctx context.Context) context.Context {
	return context.WithValue(ctx, freshHeadChecksKey{}, true)
}

type headChecksEntry struct {
	user      string
	client    *gh.Client
	state     gh.ChecksState
	at        time.Time
	expiresAt time.Time
}

type checksKey struct {
	user, head string
	client     *gh.Client
}

type checksFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	started bool
	state   gh.ChecksState
	err     error
}

func (w *Watcher) HeadChecks(ctx context.Context, interval time.Duration, owner, repo, sha string) (gh.ChecksState, error) {
	head := strings.ToLower(owner + "/" + repo + "@" + sha)
	now := w.now()
	w.mu.Lock()
	key := checksKey{w.user, head, w.github}
	if ctx.Value(freshHeadChecksKey{}) == true {
		delete(w.checksCache, head)
	}
	if entry, ok := w.checksCache[head]; ok && entry.client == key.client && entry.user == key.user && now.Sub(entry.at) < interval {
		w.mu.Unlock()
		return entry.state, nil
	}
	if key.client == nil {
		w.mu.Unlock()
		return gh.ChecksNone, errors.New("github client not configured")
	}
	if err := ctx.Err(); err != nil {
		w.mu.Unlock()
		return gh.ChecksNone, checksWaitError(err, false)
	}
	f := w.checksFlights[key]
	if f == nil {
		if w.checksFlights == nil {
			w.checksFlights = make(map[checksKey]*checksFlight)
		}
		// Keep admission policy values, but only the last waiter can stop the read.
		shared, cancel := context.WithCancel(context.WithoutCancel(ctx))
		f = &checksFlight{done: make(chan struct{}), cancel: cancel}
		w.checksFlights[key] = f
		go w.fetchHeadChecks(shared, key, f, interval, owner, repo, sha)
	}
	f.waiters++
	w.mu.Unlock()

	select {
	case <-f.done:
		return f.state, f.err
	case <-ctx.Done():
		w.mu.Lock()
		f.waiters--
		if f.waiters == 0 && w.checksFlights[key] == f {
			delete(w.checksFlights, key)
			f.cancel()
		}
		started := f.started
		w.mu.Unlock()
		return gh.ChecksNone, checksWaitError(ctx.Err(), started)
	}
}

func checksWaitError(err error, started bool) error {
	if !started && errors.Is(err, context.DeadlineExceeded) {
		return errors.Join(gh.ErrReadHeld, err)
	}
	return err
}

func (w *Watcher) fetchHeadChecks(ctx context.Context, key checksKey, f *checksFlight, interval time.Duration, owner, repo, sha string) {
	defer f.cancel()
	ctx = gh.WithReadClass(w.readContext(ctx), gh.ReadCI)
	ctx = gh.WithChecksBudget(ctx, time.Minute, func() {
		w.mu.Lock()
		f.started = true
		w.mu.Unlock()
	})
	state, err := key.client.HeadChecks(ctx, owner, repo, sha)
	now := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	defer close(f.done)
	if w.checksFlights[key] != f {
		return
	}
	delete(w.checksFlights, key)
	if err != nil {
		f.err = checksWaitError(err, f.started)
		if gh.IsLocalRateReserve(err) && !errors.Is(err, gh.ErrReadHeld) {
			f.err = errors.Join(gh.ErrReadHeld, err)
		}
		return
	}
	if w.user != key.user || w.github != key.client {
		f.err = context.Canceled
		return
	}
	f.state = state
	var expiresAt time.Time
	if interval > 0 {
		expiresAt = now.Add(interval)
	}
	if w.checksCache == nil {
		w.checksCache = map[string]headChecksEntry{}
	}
	for k, e := range w.checksCache {
		if !e.expiresAt.IsZero() && !now.Before(e.expiresAt) {
			delete(w.checksCache, k)
		}
	}
	w.checksCache[key.head] = headChecksEntry{user: key.user, client: key.client, state: state, at: now, expiresAt: expiresAt}
}
