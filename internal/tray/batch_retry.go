package tray

import (
	"context"
	"crypto/rand"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
)

func batchRetryAttemptID(v engine.PRView) string {
	if v.Action != policy.ActionIdle || v.State != "open" || v.Head == "" ||
		prIsClosed(v) || verifyingPR(v) || v.Running != nil || prQueuedOrRetrying(v) ||
		v.Reason == policy.ReasonRetryBackoff {
		return ""
	}
	if v.Current != nil && v.Current.State != "failed" {
		return ""
	}
	if v.Reason != policy.ReasonFailed && !(v.Current != nil && v.Current.State == "failed") {
		return ""
	}
	last := v.Last
	if last != nil && last.ErrorClass == "batch_stopped_read_held" &&
		v.Current != nil && v.Current.State == "failed" && v.Current.LastFailure != nil {
		last = v.Current.LastFailure
	}
	if last == nil || last.ID == "" || last.FinishedAt.IsZero() ||
		!strings.EqualFold(last.PR, v.Key.String()) || !strings.EqualFold(last.Head, v.Head) ||
		!attemptError(*last) || publishFailed(*last) ||
		last.ErrorClass == policy.ErrClassRefused || last.ErrorClass == policy.ErrClassTooLarge ||
		last.ErrorClass == policy.ErrClassUnverified || last.ErrorClass == policy.ErrClassCanceled {
		return ""
	}
	return last.ID
}

func batchRetryCandidate(v engine.PRView) bool {
	return batchRetryAttemptID(v) != ""
}

func (b batchRetryState) reopenable() bool {
	return !b.Open && (b.Busy || b.Preview.ID != "" || b.Pending.BatchID != "" || b.Progress.BatchID != "")
}

func (b batchRetryState) reopenLabelKey() string {
	if b.Pending.BatchID != "" || b.Progress.BatchID != "" {
		return "batchProgress"
	}
	return "batchRetry"
}

type batchRetryState struct {
	Open, Busy bool
	Preview    engine.BatchPreview
	Progress   engine.BatchProgress
	Selected   map[string]bool
	ErrorKey   string
	Filter     engine.BatchFilter
	Page       int
	Pending    engine.BatchCommit
}

func (m *Model) batchSnapshot() batchRetryState {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.batch
	s.Selected = maps.Clone(s.Selected)
	s.Preview.Skipped = maps.Clone(s.Preview.Skipped)
	s.Preview.Items = slices.Clone(s.Preview.Items)
	s.Progress.Items = slices.Clone(s.Progress.Items)
	s.Filter.AttemptIDs = slices.Clone(s.Filter.AttemptIDs)
	s.Pending.AttemptIDs = slices.Clone(s.Pending.AttemptIDs)
	return s
}

func (m *Model) showBatch(open bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.batch.Open = open
}

func (m *Model) setBatchPage(page int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.batch.Page = max(0, page)
}

func (m *Model) cancelBatch() {
	m.mu.Lock()
	defer m.mu.Unlock()
	b := &m.batch
	b.Open = false
	if b.Pending.BatchID == "" && b.Progress.BatchID == "" {
		*b = batchRetryState{Busy: b.Busy}
	}
}

func (m *Model) abandonBatch() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.batch.Busy {
		return
	}
	m.batch = batchRetryState{Open: m.batch.Open}
}

func (m *Model) toggleBatch(ids []string, selected bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b := &m.batch
	if b.Busy || b.Pending.BatchID != "" || b.Progress.BatchID != "" {
		return
	}
	for _, id := range ids {
		if _, ok := b.Selected[id]; ok {
			b.Selected[id] = selected
		}
	}
}

func (m *Model) previewBatch(ctx context.Context, f engine.BatchFilter) error {
	m.mu.Lock()
	b := &m.batch
	b.Open = true
	if b.Busy || b.Pending.BatchID != "" || (b.Progress.BatchID != "" && !b.Progress.Done) {
		m.mu.Unlock()
		return nil
	}
	f.AttemptIDs = slices.Clone(f.AttemptIDs)
	if b.Preview.ID != "" && b.Progress.BatchID == "" {
		ids, _ := b.selection()
		if len(ids) != len(b.Preview.Items) || b.ErrorKey == "batchExpired" {
			if len(f.AttemptIDs) > 0 {
				ids = slices.DeleteFunc(f.AttemptIDs, func(id string) bool { return !b.Selected[id] })
			}
			// An empty ID filter asks the service for every match.
			if len(ids) == 0 {
				m.mu.Unlock()
				return nil
			}
			f.AttemptIDs = ids
		}
	}
	*b = batchRetryState{Open: true, Busy: true, Filter: f}
	m.mu.Unlock()
	return m.loadBatchPreview(ctx, f)
}

// Busy reserves the request while the local service runs outside the model lock.
func (m *Model) loadBatchPreview(ctx context.Context, f engine.BatchFilter) error {
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	p, err := m.client.PreviewBatchRetry(ctx, f)
	if err == nil && p.Retryable > 0 {
		var ids []string
		ids, err = m.currentBatchIDs(ctx, p)
		if err == nil && len(ids) != len(p.Items) {
			if len(ids) == 0 {
				p = engine.BatchPreview{ID: p.ID, Account: p.Account, ExpiresAt: p.ExpiresAt}
			} else {
				f.AttemptIDs = ids
				previous := p.Account
				p, err = m.client.PreviewBatchRetry(ctx, f)
				if err == nil && p.Account != previous {
					err = engine.ErrBatchConflict
				}
			}
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b := &m.batch
	b.Busy = false
	if !b.Open && b.Preview.ID == "" {
		return err
	}
	if err != nil {
		b.ErrorKey = batchErrorKey(err)
		return err
	}
	*b = batchRetryState{Open: b.Open, Filter: f, Preview: p, Selected: make(map[string]bool, len(p.Items))}
	for _, item := range p.Items {
		b.Selected[item.AttemptID] = true
	}
	return nil
}

// A historical failure may still be waiting for an automatic retry. Keep
// service skips and verification separate from confirmed current failures.
func (m *Model) currentBatchIDs(ctx context.Context, p engine.BatchPreview) ([]string, error) {
	prs, err := m.client.PRs(ctx)
	if err != nil {
		return nil, err
	}
	ready := make(map[string]engine.PRView)
	for _, v := range prs {
		if id := batchRetryAttemptID(v); id != "" {
			ready[id] = v
		}
	}
	ids := make([]string, 0, len(p.Items))
	for _, i := range p.Items {
		if i.Status == "ready" {
			v, ok := ready[i.AttemptID]
			if !ok || v.Key != i.Key || !strings.EqualFold(v.Head, i.Head) {
				continue
			}
		}
		ids = append(ids, i.AttemptID)
	}
	return ids, nil
}

func batchErrorKey(err error) string {
	var e *api.Error
	if errors.As(err, &e) {
		switch e.Status {
		case http.StatusNotFound, http.StatusMethodNotAllowed:
			return "batchUpgrade"
		case http.StatusConflict:
			return "batchExpired"
		}
	}
	if errors.Is(err, engine.ErrBatchConflict) {
		return "batchExpired"
	}
	return "batchError"
}

func (b *batchRetryState) selection() (ids []string, runnable bool) {
	for _, item := range b.Preview.Items {
		if b.Selected[item.AttemptID] {
			ids = append(ids, item.AttemptID)
			runnable = runnable || item.Status == "ready"
		}
	}
	return ids, runnable && b.Preview.Retryable > 0
}

func (m *Model) confirmBatch(ctx context.Context) error {
	m.mu.Lock()
	b := &m.batch
	if !b.Open || b.Busy || b.Progress.BatchID != "" || b.Preview.ID == "" {
		m.mu.Unlock()
		return nil
	}
	first := b.Pending.BatchID == ""
	preview := b.Preview
	if first {
		ids, runnable := b.selection()
		if !runnable {
			m.mu.Unlock()
			return nil
		}
		// Only the service can recompute counts and eligibility for a smaller scope.
		if len(ids) != len(b.Preview.Items) || b.ErrorKey == "batchExpired" {
			f := b.Filter
			f.AttemptIDs = ids
			b.Busy = true
			m.mu.Unlock()
			return m.loadBatchPreview(ctx, f)
		}
		b.Pending = engine.BatchCommit{PreviewID: b.Preview.ID, Account: b.Preview.Account, BatchID: rand.Text(), AttemptIDs: ids}
	}
	commit := b.Pending
	b.Busy = true
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	if first {
		ids, err := m.currentBatchIDs(ctx, preview)
		if err != nil || !slices.Equal(ids, commit.AttemptIDs) {
			m.mu.Lock()
			b.Busy = false
			b.Pending = engine.BatchCommit{}
			b.ErrorKey = "batchExpired"
			m.mu.Unlock()
			if err != nil {
				return err
			}
			return engine.ErrBatchConflict
		}
	}
	p, err := m.client.CommitBatchRetry(ctx, commit)
	m.mu.Lock()
	defer m.mu.Unlock()
	b.Busy = false
	b.Pending = engine.BatchCommit{}
	if err != nil {
		b.ErrorKey = batchErrorKey(err)
		if b.ErrorKey == "batchError" && !errors.Is(err, engine.ErrBatchInvalid) {
			b.Pending = commit
			b.ErrorKey = "batchUnknown"
		}
		return err
	}
	b.Progress, b.Page, b.ErrorKey = p, 0, ""
	return nil
}

func (m *Model) refreshBatch(ctx context.Context) error { return m.updateBatchProgress(ctx, false) }
func (m *Model) stopBatch(ctx context.Context) error    { return m.updateBatchProgress(ctx, true) }

func isBatchNotFound(err error) bool {
	if errors.Is(err, engine.ErrBatchNotFound) {
		return true
	}
	var e *api.Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

func (m *Model) updateBatchProgress(ctx context.Context, stop bool) error {
	m.mu.Lock()
	b := &m.batch
	id := b.Progress.BatchID
	if b.Busy || id == "" || b.Progress.Done {
		m.mu.Unlock()
		return nil
	}
	b.Busy = true
	m.mu.Unlock()
	c := m.client
	read := c.BatchRetryProgress
	if stop {
		read = c.StopBatchRetry
	}
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	p, err := read(ctx, id)
	m.mu.Lock()
	defer m.mu.Unlock()
	b.Busy = false
	if err != nil {
		if isBatchNotFound(err) {
			*b = batchRetryState{Open: b.Open, ErrorKey: "batchNotFound"}
			return err
		}
		b.ErrorKey = "batchError"
		return err
	}
	b.Progress, b.ErrorKey = p, ""
	return nil
}
