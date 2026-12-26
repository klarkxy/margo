package engine

import (
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
)

// Resolve the same store as runner.ExecuteReview, including injected stores.
func (x RunnerExecutor) checkpointStore() *review.CheckpointStore {
	if x.Checkpoints != nil {
		return x.Checkpoints
	}
	s, _ := review.NewDefaultCheckpointStore()
	return s
}

type checkpointCleanup struct {
	mu      sync.Mutex
	pending map[string]checkpointEvent
	running bool
}

type checkpointEvent struct {
	observed time.Time
	current  string
	finished map[string]time.Time
}

// Coalesce observations and serialize scans. An empty current head without
// a finish means confirmed closure. A finish applies only to its revision.
func (e *Engine) pruneCheckpoints(key state.PRKey, current, finished string) {
	e.queueCheckpointCleanup(key, current, finished, finished != "", time.Now())
}

func (e *Engine) queueCheckpointCleanup(key state.PRKey, current, finished string, durable bool, cutoff time.Time) {
	provider, ok := e.executor.(interface {
		checkpointStore() *review.CheckpointStore
	})
	if !ok {
		return
	}
	s := provider.checkpointStore()
	pr := key.String()
	// Recovery replays the original finish time. A later checkpoint can
	// already belong to a different review of the same revision.
	if durable {
		if err := s.RecordFinish(pr, finished, cutoff); err != nil {
			e.logf("record checkpoint finish for %s: %v", pr, err)
		}
	}
	gc := &e.checkpointGC
	gc.mu.Lock()
	defer gc.mu.Unlock()
	if gc.pending == nil {
		gc.pending = make(map[string]checkpointEvent)
	}
	event := gc.pending[pr]
	if finished == "" {
		event.current, event.observed = current, cutoff
	} else {
		if event.finished == nil {
			event.finished = make(map[string]time.Time)
		}
		head := strings.ToLower(finished)
		if cutoff.After(event.finished[head]) {
			event.finished[head] = cutoff
		}
	}
	gc.pending[pr] = event
	if gc.running {
		return
	}
	gc.running = true
	e.bgWG.Add(1)
	go func() {
		defer e.bgWG.Done()
		for {
			gc.mu.Lock()
			batch := gc.pending
			gc.pending = nil
			if len(batch) == 0 {
				gc.running = false
				gc.mu.Unlock()
				return
			}
			gc.mu.Unlock()
			err := s.Prune(func(pr, head string, modified time.Time) bool {
				event, ok := batch[strings.ToLower(pr)]
				if !ok {
					return false
				}
				if !event.observed.IsZero() && modified.Before(event.observed) && !strings.EqualFold(event.current, head) {
					return true
				}
				when, done := event.finished[strings.ToLower(head)]
				return done && modified.Before(when)
			})
			if err != nil {
				e.logf("prune review checkpoints: %v", err)
			}
		}
	}()
}
