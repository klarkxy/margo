package tray

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
)

// detailAttemptsClient is the optional local-API call that returns one pull
// request's complete history. A test double without it keeps the page history.
type detailAttemptsClient interface {
	PRAttempts(ctx context.Context, key state.PRKey, limit int) ([]engine.AttemptView, error)
}

const detailAttemptsLimit = 50

// detailAttemptVersion changes when any attempt of the pull request changes,
// so a cached history is replaced exactly then. The engine revision covers
// records outside the newest page, including one whose publication later
// posts, is skipped or gets a new retry time.
func detailAttemptVersion(item PRItem) string {
	return strings.Join([]string{
		prRef(item.Repo, item.Number),
		item.HeadSHA,
		strconv.FormatUint(item.View.AttemptsRevision, 10),
		attemptHistorySignature(item.View.Last),
	}, "|")
}

// attemptHistorySignature captures one attempt's record and publication. A
// service that predates the revision still refreshes the newest attempt.
func attemptHistorySignature(attempt *engine.AttemptView) string {
	if attempt == nil {
		return ""
	}
	pub := ""
	if attempt.Publish != nil {
		pub = strings.Join([]string{
			attempt.Publish.Status,
			attempt.Publish.Reason,
			attempt.Publish.RetryAt.UTC().Format(time.RFC3339),
			strconv.FormatInt(attempt.Publish.ReviewID, 10),
			attempt.Publish.Error,
		}, "~")
	}
	return strings.Join([]string{attempt.ID, attempt.Outcome, string(attempt.ErrorClass), attempt.Error, pub}, "|")
}

func detailAttemptWanted(item PRItem) bool {
	return item.Repo != "" && (item.View.Last != nil || len(item.Attempts) > 0)
}

// detailAttempts returns the history to render for one pull request. The
// newest global page can end before this pull request's records, so the
// detail asks the local API for its own history and keeps the page attempts
// until that arrives.
func (m *Model) detailAttemptsFor(item PRItem) []engine.AttemptView {
	if !detailAttemptWanted(item) {
		return item.Attempts
	}
	if attempts, err := m.cachedDetailAttempts(item); err == nil && len(attempts) > 0 {
		return mergeDetailAttempts(attempts, item.Attempts)
	}
	return item.Attempts
}

// mergeDetailAttempts keeps the records the newest page already shows when the
// per-PR read does not return them — an older unresolved failure stays visible
// — while the fresher per-PR record wins for the same attempt.
func mergeDetailAttempts(fresh, page []engine.AttemptView) []engine.AttemptView {
	if len(page) == 0 {
		return fresh
	}
	seen := make(map[string]bool, len(fresh))
	out := make([]engine.AttemptView, 0, len(fresh)+len(page))
	for _, attempt := range fresh {
		if attempt.ID != "" && seen[attempt.ID] {
			continue
		}
		seen[attempt.ID] = true
		out = append(out, attempt)
	}
	for _, attempt := range page {
		if attempt.ID != "" && seen[attempt.ID] {
			continue
		}
		seen[attempt.ID] = true
		out = append(out, attempt)
	}
	slices.SortStableFunc(out, func(a, b engine.AttemptView) int {
		if c := b.StartedAt.Compare(a.StartedAt); c != 0 {
			return c
		}
		return strings.Compare(b.ID, a.ID)
	})
	return out
}

func (m *Model) cachedDetailAttempts(item PRItem) ([]engine.AttemptView, error) {
	key := prRef(item.Repo, item.Number)
	version := detailAttemptVersion(item)
	m.mu.Lock()
	if m.detailAttemptsKeys[key] == version {
		if attempts, ok := m.detailAttempts[key]; ok {
			m.mu.Unlock()
			return attempts, nil
		}
	}
	// A failed read is cached for the same revision too, so a persistent error
	// does not turn every redraw into another request. A new revision retries.
	if m.detailAttemptsErrKey[key] == version {
		if err, ok := m.detailAttemptsErr[key]; ok {
			m.mu.Unlock()
			return nil, err
		}
	}
	load := m.detailAttemptsLoad[key]
	if !load {
		m.detailAttemptsLoad[key] = true
	}
	m.mu.Unlock()
	if !load {
		m.requestDetailAttempts(key, version)
	}
	return nil, nil
}

func (m *Model) requestDetailAttempts(key, version string) {
	reader, ok := m.client.(detailAttemptsClient)
	prKey, err := state.ParsePRKey(key)
	if !ok || err != nil {
		m.mu.Lock()
		delete(m.detailAttemptsLoad, key)
		m.mu.Unlock()
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), refreshTimeout)
		attempts, err := reader.PRAttempts(ctx, prKey, detailAttemptsLimit)
		cancel()
		m.mu.Lock()
		delete(m.detailAttemptsLoad, key)
		if err != nil {
			m.detailAttemptsErr[key] = err
			m.detailAttemptsErrKey[key] = version
			delete(m.detailAttempts, key)
			delete(m.detailAttemptsKeys, key)
		} else {
			m.detailAttempts[key] = attempts
			m.detailAttemptsKeys[key] = version
			delete(m.detailAttemptsErr, key)
			delete(m.detailAttemptsErrKey, key)
		}
		m.mu.Unlock()
		if m.Redraw != nil {
			m.Redraw()
		}
	}()
}
