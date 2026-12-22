package engine

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/klarkxy/margo/internal/state"
)

// The filename uses only the server-issued preview ID. One preview can be
// consumed once, including when the caller loses the response.
func (e *Engine) saveBatch(b *retryBatch) error {
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	if err := e.store.WriteFileAtomic("retry-"+b.Commit.PreviewID+".json", data); err != nil {
		return err
	}
	b.pendingReceipts = nil
	return nil
}

func (b *retryBatch) stageReceipt(n int, status, reason string) {
	if b.pendingReceipts == nil {
		b.pendingReceipts = make(map[int]bool)
	}
	b.pendingReceipts[n] = true
	b.Items[n].Status, b.Items[n].Reason = status, reason
}

func (e *Engine) restoreBatches() error {
	entries, err := os.ReadDir(e.store.Dir())
	if err != nil {
		return err
	}
	e.batches = make(map[string]*retryBatch)
	for _, f := range entries {
		if !strings.HasPrefix(f.Name(), "retry-") || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(e.store.Dir(), f.Name()))
		if err != nil {
			return err
		}
		var b retryBatch
		if err = json.Unmarshal(data, &b); err != nil {
			return err
		}
		if b.Commit.BatchID == "" || b.Commit.Account == "" || f.Name() != "retry-"+b.Commit.PreviewID+".json" || e.batches[b.Commit.BatchID] != nil {
			return errors.New("invalid retry batch record")
		}
		if b.Stopped {
			if err = e.clearStopped(&b); err != nil {
				e.logf("retry stopped batch cleanup: %v", err)
			}
		}
		e.batches[b.Commit.BatchID] = &b
	}
	return nil
}

func (e *Engine) deferredAttempts() map[string]bool {
	ids := map[string]bool{}
	for _, b := range e.batches {
		if !b.Stopped {
			for _, i := range b.Items {
				if i.Status == "deferred" {
					ids[i.AttemptID] = true
				}
			}
		}
	}
	return ids
}

func (e *Engine) hasBatchWork() bool {
	for _, b := range e.batches {
		if len(b.pendingReceipts) > 0 {
			return true
		}
		if !b.Stopped {
			for _, i := range b.Items {
				if i.Status == "deferred" {
					return true
				}
			}
		}
	}
	return false
}

func (e *Engine) armBatchTimer() {
	if e.shutdown || e.recoveryFailed || e.batchTimer != nil {
		return
	}
	if len(e.batchCleanup) == 0 && !e.hasBatchWork() {
		return
	}
	e.batchTimer = e.clock.AfterFunc(batchStartInterval, func() { e.send(func() { e.batchTimer = nil; e.pumpBatches() }) })
}

// Keep skip decisions across write failures even if the conflicting request
// disappears before the next tick. Only durable skips may report completion.
func (e *Engine) saveBatchPump(b *retryBatch) error {
	for n, reason := range b.pendingSkips {
		b.Items[n].Status, b.Items[n].Reason = "skipped", reason
	}
	if err := e.saveBatch(b); err != nil {
		for n := range b.pendingSkips {
			b.Items[n].Status, b.Items[n].Reason = "deferred", "storage"
		}
		return err
	}
	b.pendingSkips = nil
	return nil
}

func (e *Engine) pumpBatches() { e.pumpBatchRequests(e.book.SetRequest) }

func (e *Engine) pumpBatchRequests(setRequest func(state.PRKey, state.Request) error) {
	if e.shutdown || e.recoveryFailed {
		return
	}
	defer e.armBatchTimer()
	if len(e.batchCleanup) > 0 {
		for key, id := range e.batchCleanup {
			if err := e.clearBatchRequest(key, id); err != nil {
				e.logf("retry stopped request %s: %v", key, err)
			}
		}
		e.publishSnapshot("")
	}
	// Flush pending receipts, even while paused or signed out. The queued claim
	// is already durable, so retrying SetRequest would risk duplicate work.
	for _, b := range e.batches {
		if len(b.pendingReceipts) > 0 {
			if err := e.saveBatch(b); err != nil {
				e.logf("save retry failure: %v", err)
			}
		}
	}
	now := e.clock.Now()
	if e.me == "" || now.Before(e.nextBatch) {
		return
	}
	for _, b := range e.batches {
		if b.Stopped || len(b.pendingReceipts) > 0 {
			continue
		}
		for n := range b.Items {
			i := &b.Items[n]
			if i.Status != "deferred" {
				continue
			}
			if _, pending := b.pendingSkips[n]; pending {
				continue
			}
			reason := e.batchReason(*i)
			if b.Commit.Account != e.me {
				reason = "account_changed"
			}
			if reason != "" && reason != "verify" {
				if b.pendingSkips == nil {
					b.pendingSkips = make(map[int]string)
				}
				b.pendingSkips[n] = reason
				continue
			}
			if e.paused {
				i.Reason = "paused"
				continue
			}
			if s := e.readStatus(i.Key.FullName(), "get_pr"); !s.Allowed {
				i.Reason = s.Reason
				continue
			}
			// Persist ownership before touching the PR document. A crash between
			// files must never recreate a request that was cleared or replaced.
			i.Status, i.Reason = "queued", ""
			if err := e.saveBatchPump(b); err != nil {
				i.Status, i.Reason = "deferred", "storage"
				e.logf("save retry batch: %v", err)
				return
			}
			e.nextBatch = now.Add(batchStartInterval)
			req := state.Request{ID: i.RequestID, Head: i.Head, Params: i.Params, RequestedAt: now, Via: "batch_retry", BatchAccount: b.Commit.Account, BatchAttemptID: i.AttemptID}
			if err := setRequest(i.Key, req); err != nil {
				b.stageReceipt(n, "error", err.Error())
				if saveErr := e.saveBatch(b); saveErr != nil {
					e.logf("save retry failure: %v", saveErr)
				}
				return
			}
			pr := e.pr(i.Key)
			pr.dirty = true
			e.decideAndDispatch([]state.PRKey{i.Key})
			return
		}
		if len(b.pendingSkips) > 0 {
			if err := e.saveBatchPump(b); err != nil {
				e.logf("save retry skips: %v", err)
			}
		}
	}
}
