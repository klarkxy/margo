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

// defaultDetailAttemptsRetryAfter is how long a failed history read stays
// cached. It keeps a single redraw from re-requesting while still letting a
// recovered service answer again without a new attempt.
const defaultDetailAttemptsRetryAfter = 15 * time.Second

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
	attempts, _ := m.cachedDetailAttempts(item)
	if len(attempts) > 0 {
		return mergeDetailAttempts(attempts, item.Attempts)
	}
	// While a new revision loads, or after its read failed, the last complete
	// history still describes the pull request better than the newest page.
	if kept, ok := m.keptDetailAttempts(item.Repo, item.Number); ok {
		return mergeDetailAttempts(kept, item.Attempts)
	}
	return item.Attempts
}

// keptDetailAttempts returns the last history that loaded for this pull
// request, regardless of the revision it was read for. A failed read keeps it
// so the detail does not drop back to the newest page.
func (m *Model) keptDetailAttempts(repo string, number int) ([]engine.AttemptView, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	attempts, ok := m.detailAttempts[prRef(repo, number)]
	return attempts, ok && len(attempts) > 0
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
	// does not turn every redraw into another request. After the cooldown the
	// next draw asks once more, so a recovered service is reachable again.
	if m.detailAttemptsErrKey[key] == version {
		if err, ok := m.detailAttemptsErr[key]; ok {
			retryAfter := m.detailAttemptsRetryAfter
			if retryAfter <= 0 {
				retryAfter = defaultDetailAttemptsRetryAfter
			}
			at, seen := m.detailAttemptsErrAt[key]
			if !seen || time.Since(at) < retryAfter {
				m.mu.Unlock()
				return nil, err
			}
			delete(m.detailAttemptsErr, key)
			delete(m.detailAttemptsErrKey, key)
			delete(m.detailAttemptsErrAt, key)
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
			m.detailAttemptsErrAt[key] = time.Now()
			// Keep the last history that loaded, so a transient failure does
			// not empty the detail; the stale key makes the next draw retry
			// once the cooldown passes.
		} else {
			m.detailAttempts[key] = attempts
			m.detailAttemptsKeys[key] = version
			delete(m.detailAttemptsErr, key)
			delete(m.detailAttemptsErrKey, key)
			delete(m.detailAttemptsErrAt, key)
		}
		m.mu.Unlock()
		if m.Redraw != nil {
			m.Redraw()
		}
	}()
}
