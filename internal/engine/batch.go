package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

var (
	ErrBatchConflict = errors.New("retry preview, account or selection changed")
	ErrBatchInvalid  = errors.New("invalid batch retry request")
	ErrBatchNotFound = errors.New("retry batch not found")
)

type BatchFilter struct {
	Repo       string    `json:"repo"`
	Stage      string    `json:"stage"`
	ErrorType  string    `json:"error_type"`
	From       time.Time `json:"from"`
	Until      time.Time `json:"until"`
	AttemptIDs []string  `json:"attempt_ids"`
}

type BatchPreview struct {
	ID        string         `json:"id"`
	Account   string         `json:"account"`
	ExpiresAt time.Time      `json:"expires_at"`
	Hits      int            `json:"hits"`
	PRs       int            `json:"prs"`
	Retryable int            `json:"retryable"`
	Verify    int            `json:"verify"`
	Skipped   map[string]int `json:"skipped"`
	Items     []BatchItem    `json:"items"`
}

type BatchItem struct {
	Key       state.PRKey        `json:"key"`
	Head      string             `json:"head"`
	AttemptID string             `json:"attempt_id"`
	Status    string             `json:"status"`
	Reason    string             `json:"reason"`
	RequestID string             `json:"request_id"`
	Hits      int                `json:"hits"`
	Params    state.ReviewParams `json:"params"`
}

type BatchCommit struct {
	PreviewID  string   `json:"preview_id"`
	Account    string   `json:"account"`
	BatchID    string   `json:"batch_id"`
	All        bool     `json:"all"`
	AttemptIDs []string `json:"attempt_ids"`
}

type BatchProgress struct {
	BatchID string      `json:"batch_id"`
	Account string      `json:"account"`
	Items   []BatchItem `json:"items"`
	Done    bool        `json:"done"`
	Stopped bool        `json:"stopped"`
}

type retryBatch struct {
	pendingSkips map[int]string
	Commit       BatchCommit
	Items        []BatchItem
	Stopped      bool
}

func (e *Engine) PreviewBatchRetry(ctx context.Context, f BatchFilter) (BatchPreview, error) {
	return callActor(e, ctx, func() (BatchPreview, error) {
		if e.me == "" || e.recoveryFailed {
			return BatchPreview{}, ErrBatchConflict
		}
		p, err := e.batchPreview(f)
		if err != nil {
			return BatchPreview{}, fmt.Errorf("%w: %v", ErrBatchInvalid, err)
		}
		now := e.clock.Now()
		if e.previews == nil {
			e.previews = make(map[string]BatchPreview)
		}
		for id, old := range e.previews {
			if !now.Before(old.ExpiresAt) {
				delete(e.previews, id)
			}
		}
		p.ID, p.Account, p.ExpiresAt = newRequestID(now), e.me, now.Add(10*time.Minute)
		e.previews[p.ID] = BatchPreview{Account: p.Account, ExpiresAt: p.ExpiresAt, Items: slices.Clone(p.Items)}
		return p, nil
	})
}

func (e *Engine) CommitBatchRetry(ctx context.Context, c BatchCommit) (BatchProgress, error) {
	if strings.TrimSpace(c.BatchID) == "" || len(c.BatchID) > 128 || c.PreviewID == "" || c.All == (len(c.AttemptIDs) > 0) {
		return BatchProgress{}, ErrBatchInvalid
	}
	c.AttemptIDs = slices.Clone(c.AttemptIDs)
	slices.Sort(c.AttemptIDs)
	c.AttemptIDs = slices.Compact(c.AttemptIDs)
	return callActor(e, ctx, func() (BatchProgress, error) {
		if e.recoveryFailed || e.me == "" || c.Account != e.me {
			return BatchProgress{}, ErrBatchConflict
		}
		if b := e.batches[c.BatchID]; b != nil {
			if b.Commit.PreviewID != c.PreviewID || b.Commit.Account != c.Account || b.Commit.All != c.All || !slices.Equal(b.Commit.AttemptIDs, c.AttemptIDs) {
				return BatchProgress{}, ErrBatchConflict
			}
			return e.batchProgress(b), nil
		}
		p, ok := e.previews[c.PreviewID]
		now := e.clock.Now()
		if !ok || p.Account != c.Account || !now.Before(p.ExpiresAt) {
			return BatchProgress{}, ErrBatchConflict
		}
		reserved := e.deferredAttempts()
		b := &retryBatch{Commit: c}
		for _, i := range p.Items {
			if !c.All {
				if _, ok := slices.BinarySearch(c.AttemptIDs, i.AttemptID); !ok {
					continue
				}
			}
			if i.Status != "skipped" {
				reason := e.batchReason(i)
				if reserved[i.AttemptID] {
					reason = "queued"
				}
				if reason != "" && reason != "verify" {
					i.Status, i.Reason = "skipped", reason
				} else {
					i.RequestID = newRequestID(now)
					i.Status, i.Reason = "deferred", "rate_limit"
					if e.paused {
						i.Reason = "paused"
					} else if s := e.readStatus(i.Key.FullName(), "get_pr"); !s.Allowed {
						i.Reason = s.Reason
					}
				}
			}
			b.Items = append(b.Items, i)
		}
		if !c.All && len(b.Items) != len(c.AttemptIDs) {
			return BatchProgress{}, ErrBatchConflict
		}
		if err := e.saveBatch(b); err != nil {
			return BatchProgress{}, err
		}
		delete(e.previews, c.PreviewID)
		if e.batches == nil {
			e.batches = make(map[string]*retryBatch)
		}
		e.batches[c.BatchID] = b
		e.pumpBatches()
		return e.batchProgress(b), nil
	})
}

func (e *Engine) BatchRetryProgress(ctx context.Context, id string) (BatchProgress, error) {
	return callActor(e, ctx, func() (BatchProgress, error) {
		b := e.batches[id]
		if b == nil || b.Commit.Account != e.me {
			return BatchProgress{}, ErrBatchNotFound
		}
		return e.batchProgress(b), nil
	})
}

func (e *Engine) StopBatchRetry(ctx context.Context, id string) (BatchProgress, error) {
	return callActor(e, ctx, func() (BatchProgress, error) {
		b := e.batches[id]
		if b == nil || b.Commit.Account != e.me {
			return BatchProgress{}, ErrBatchNotFound
		}
		if !b.Stopped {
			b.Stopped = true
			if err := e.saveBatch(b); err != nil {
				b.Stopped = false
				return BatchProgress{}, err
			}
		}
		if err := e.clearStopped(b); err != nil {
			return BatchProgress{}, err
		}
		e.publishSnapshot("")
		return e.batchProgress(b), nil
	})
}

func (e *Engine) clearStopped(b *retryBatch) error {
	for _, i := range b.Items {
		if i.Status != "queued" {
			continue
		}
		pr := e.prs[i.Key]
		r := e.book.Request(i.Key)
		if r == nil || r.ID != i.RequestID || (pr != nil && pr.running != nil) {
			continue
		}
		if err := e.book.ClearRequest(i.Key); err != nil {
			return err
		}
		if pr != nil && e.haveConfig {
			pr.cancelDetail()
			pr.cancelChecks()
			pr.dirty = true
			pr.ready = false
			e.applyDecision(pr, policy.Decide(e.input(pr, e.clock.Now())), e.clock.Now())
		}
	}
	return nil
}

func (e *Engine) batchProgress(b *retryBatch) BatchProgress {
	p := BatchProgress{BatchID: b.Commit.BatchID, Account: b.Commit.Account, Stopped: b.Stopped, Done: true, Items: slices.Clone(b.Items)}
	for n := range p.Items {
		i := &p.Items[n]
		if i.Status != "deferred" && i.Status != "queued" {
			continue
		}
		if i.Status == "queued" {
			pr := e.prs[i.Key]
			if pr != nil && pr.running != nil && pr.running.attempt.RequestID == i.RequestID {
				i.Status = "running"
				p.Done = false
				continue
			}
			if pr != nil {
				for _, s := range pr.summaries {
					if s.RequestID == i.RequestID {
						i.Status, i.Reason = "finished", s.Outcome
					}
				}
			}
			if i.Status == "finished" {
				continue
			}
			if !b.Stopped {
				if r := e.book.Request(i.Key); r == nil || r.ID != i.RequestID {
					i.Status, i.Reason = "skipped", "superseded"
					if reason := e.batchReason(*i); reason != "" && reason != "verify" {
						i.Reason = reason
					}
					continue
				}
				if pr != nil && pr.decision.Action == policy.ActionWait {
					i.Status, i.Reason = "deferred", string(pr.decision.Reason)
				}
			}
		}
		if b.Stopped {
			i.Status, i.Reason = "stopped", ""
		} else {
			p.Done = false
		}
	}
	return p
}
