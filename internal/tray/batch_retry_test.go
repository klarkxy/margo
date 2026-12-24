package tray

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
)

func (f *fakeClient) PreviewBatchRetry(_ context.Context, filter engine.BatchFilter) (engine.BatchPreview, error) {
	p := engine.BatchPreview{ID: "preview", Account: "alice", Skipped: map[string]int{}}
	for _, id := range filter.AttemptIDs {
		item := engine.BatchItem{AttemptID: id, Status: "ready"}
		for _, v := range f.prs {
			if batchRetryAttemptID(v) == id || (v.Last != nil && v.Last.ID == id) {
				item.Key = v.Key
				item.Head = v.Head
			}
		}
		if id == "old" {
			item.Status, item.Reason = "skipped", "stale"
			p.Skipped[item.Reason]++
		} else {
			p.Retryable++
		}
		p.Items = append(p.Items, item)
	}
	p.PRs, p.Hits = len(p.Items), len(p.Items)
	return p, nil
}

func (f *fakeClient) CommitBatchRetry(_ context.Context, c engine.BatchCommit) (engine.BatchProgress, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.batchCommits = append(f.batchCommits, c)
	if f.batchCommitErr != nil {
		return engine.BatchProgress{}, f.batchCommitErr
	}
	return engine.BatchProgress{BatchID: c.BatchID, Account: c.Account}, nil
}

func (f *fakeClient) BatchRetryProgress(_ context.Context, id string) (engine.BatchProgress, error) {
	return engine.BatchProgress{BatchID: id, Items: []engine.BatchItem{{AttemptID: "a", Status: "deferred"}}}, nil
}

func (f *fakeClient) StopBatchRetry(_ context.Context, id string) (engine.BatchProgress, error) {
	return engine.BatchProgress{BatchID: id, Done: true, Stopped: true}, nil
}

func assertRetryAllPreview(t *testing.T, m *Model, f *fakeClient, ids ...string) {
	t.Helper()
	b := m.batchSnapshot()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !b.Open || b.Preview.ID == "" || !slices.Equal(b.Filter.AttemptIDs, ids) || len(f.reviewRequests) != 0 || len(f.batchCommits) != 0 {
		t.Fatalf("Retry All preview = %+v, want %v, manual requests = %v, commits = %v", b, ids, f.reviewRequests, f.batchCommits)
	}
}

func batchTestPRs() []engine.PRView {
	return []engine.PRView{errorPRView("o/r", 1, "a"), errorPRView("o/r", 2, "b")}
}

func TestBatchRetryRejectsUncertainOrWaiting(t *testing.T) {
	for _, action := range []policy.Action{policy.ActionWait, ""} {
		f := &fakeClient{prs: batchTestPRs()}
		f.prs[0].Action = action
		m := NewModel(f)
		if err := m.RetryAll(t.Context()); err != nil {
			t.Fatal(err)
		}
		assertRetryAllPreview(t, m, f, "b")
		m.cancelBatch()
		if err := m.previewBatch(t.Context(), engine.BatchFilter{AttemptIDs: []string{"a", "b"}}); err != nil {
			t.Fatal(err)
		}
		assertRetryAllPreview(t, m, f, "b")
		f.prs[1].Action = action
		if err := m.confirmBatch(t.Context()); !errors.Is(err, engine.ErrBatchConflict) || len(f.batchCommits) != 0 {
			t.Fatalf("changed state: %v %+v", err, f.batchCommits)
		}
	}
}

func TestBatchRetryTimeoutReplayAndStop(t *testing.T) {
	ctx := t.Context()
	f := &fakeClient{prs: batchTestPRs(), batchCommitErr: context.DeadlineExceeded}
	m := NewModel(f)
	filter := engine.BatchFilter{Repo: "o/r", Stage: "prepare", AttemptIDs: []string{"a", "b", "old"}}
	if err := m.previewBatch(ctx, filter); err != nil {
		t.Fatal(err)
	}
	filter.AttemptIDs[0] = "other"
	b := m.batchSnapshot()
	b.Selected["a"] = false
	b.Preview.Items[0].AttemptID = "other"
	b.Preview.Skipped["stale"] = 9
	if got := m.batchSnapshot(); !got.Selected["a"] || !got.Selected["old"] || got.Filter.AttemptIDs[0] != "a" || got.Preview.Skipped["stale"] != 1 {
		t.Fatalf("mutated preview: %+v", got)
	}
	m.toggleBatch([]string{"b"}, false)
	m.toggleBatch([]string{"other"}, true)
	if err := m.confirmBatch(ctx); err != nil {
		t.Fatal(err)
	}
	assertRetryAllPreview(t, m, f, "a", "old")
	if err := m.confirmBatch(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("commit = %v", err)
	}
	b = m.batchSnapshot()
	if b.ErrorKey != "batchUnknown" || b.Pending.BatchID == "" || b.Pending.All || !slices.Equal(b.Pending.AttemptIDs, []string{"a", "old"}) {
		t.Fatalf("uncertain commit = %+v", b)
	}
	b.Pending.AttemptIDs[0] = "other"
	m.cancelBatch()
	m.showBatch(true)
	m.toggleBatch([]string{"a"}, false)
	f.batchCommitErr = nil
	if err := m.confirmBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.confirmBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.batchCommits) != 2 || !reflect.DeepEqual(f.batchCommits[0], f.batchCommits[1]) || f.batchCommits[1].AttemptIDs[0] != "a" {
		t.Fatalf("replayed commits = %+v", f.batchCommits)
	}
	m.showBatch(false)
	if err := m.refreshBatch(ctx); err != nil {
		t.Fatal(err)
	}
	m.showBatch(true)
	if got := m.batchSnapshot().Progress; got.BatchID != b.Pending.BatchID || len(got.Items) != 1 || got.Items[0].Status != "deferred" {
		t.Fatalf("lost progress: %+v", got)
	}
	if err := m.stopBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if got := m.batchSnapshot().Progress; got.BatchID != b.Pending.BatchID || !got.Stopped || !got.Done {
		t.Fatalf("stop = %+v", got)
	}
}

func TestBatchRetryExpiredSelectionAndCancel(t *testing.T) {
	ctx := t.Context()
	f := &fakeClient{prs: batchTestPRs(), batchCommitErr: &api.Error{Status: http.StatusConflict}}
	m := NewModel(f)
	if err := m.previewBatch(ctx, engine.BatchFilter{AttemptIDs: []string{"a", "old"}}); err != nil {
		t.Fatal(err)
	}
	m.toggleBatch([]string{"a"}, false)
	if err := m.confirmBatch(ctx); err != nil || len(f.batchCommits) != 0 {
		t.Fatalf("skips only: %v commits=%v", err, f.batchCommits)
	}
	m.toggleBatch([]string{"a"}, true)
	if err := m.confirmBatch(ctx); err == nil || m.batchSnapshot().ErrorKey != "batchExpired" {
		t.Fatalf("expired preview: %v", err)
	}
	if err := m.confirmBatch(ctx); err != nil || m.batchSnapshot().ErrorKey != "" || len(f.batchCommits) != 1 {
		t.Fatalf("re-preview: %v commits=%v", err, f.batchCommits)
	}
	m.cancelBatch()
	if err := m.confirmBatch(ctx); err != nil || len(f.batchCommits) != 1 || m.batchSnapshot().Open {
		t.Fatalf("canceled preview: %v commits=%v", err, f.batchCommits)
	}
}

type oldBatchService struct{ *fakeClient }

func (*oldBatchService) PreviewBatchRetry(context.Context, engine.BatchFilter) (engine.BatchPreview, error) {
	return engine.BatchPreview{}, &api.Error{Status: http.StatusNotFound}
}

func TestBatchRetryUpgradeKeepsSingleRetry(t *testing.T) {
	f := &oldBatchService{&fakeClient{prs: []engine.PRView{errorPRView("o/r", 7, "a")}}}
	m := NewModel(f)
	if err := m.RetryAll(t.Context()); err == nil || m.batchSnapshot().ErrorKey != "batchUpgrade" || len(f.reviewRequests) != 0 {
		t.Fatalf("old service: %v requests=%v", err, f.reviewRequests)
	}
	if err := m.Retry(t.Context(), "o/r", 7, "a"); err != nil || len(f.reviewRequests) != 1 {
		t.Fatalf("single retry: %v requests=%v", err, f.reviewRequests)
	}
}

func TestBatchRetryFilterKeepsSelectedAttempts(t *testing.T) {
	m := NewModel(&fakeClient{prs: batchTestPRs()})
	f := engine.BatchFilter{AttemptIDs: []string{"a", "b"}}
	if err := m.previewBatch(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	m.toggleBatch([]string{"a"}, false)
	f.Stage = "prepare"
	if err := m.previewBatch(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	b := m.batchSnapshot()
	if b.Filter.Stage != "prepare" || !slices.Equal(b.Filter.AttemptIDs, []string{"a", "b"}) || len(b.Preview.Items) != 2 || b.Selected["a"] || !b.Selected["b"] {
		t.Fatalf("re-preview expanded selection: %+v", b)
	}
}

type blockingBatchCommit struct {
	*fakeClient
	started chan struct{}
	release chan struct{}
}

func (f *blockingBatchCommit) CommitBatchRetry(ctx context.Context, c engine.BatchCommit) (engine.BatchProgress, error) {
	close(f.started)
	select {
	case <-ctx.Done():
		return engine.BatchProgress{}, ctx.Err()
	case <-f.release:
		return f.fakeClient.CommitBatchRetry(ctx, c)
	}
}

func TestBatchRetryConcurrentConfirmation(t *testing.T) {
	f := &blockingBatchCommit{&fakeClient{prs: batchTestPRs()}, make(chan struct{}), make(chan struct{})}
	m := NewModel(f)
	ctx := t.Context()
	if err := m.previewBatch(ctx, engine.BatchFilter{AttemptIDs: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- m.confirmBatch(ctx) }()
	select {
	case <-f.started:
	case err := <-done:
		t.Fatalf("commit did not start: %v", err)
	}
	if err := m.confirmBatch(ctx); err != nil {
		t.Fatal(err)
	}
	m.showBatch(false)
	close(f.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	b := m.batchSnapshot()
	if len(f.batchCommits) != 1 || b.Open || b.Busy || b.Progress.BatchID == "" {
		t.Fatalf("commits=%v batch=%+v", f.batchCommits, b)
	}
}

func TestBatchRetryUnwatchedManualAndStoppedHeldCandidates(t *testing.T) {
	unwatched := errorPRView("o/r", 11, "manual-fail")
	unwatched.Reason = policy.ReasonNotWatched
	unwatched.Current = &engine.RunStatus{State: "failed", Reason: string(policy.ReasonFailed), LastFailure: unwatched.Last}

	stoppedHeld := errorPRView("o/r", 12, "prior-fail")
	prior := *stoppedHeld.Last
	held := testAttempt("held-stop", "o/r", 12, "interrupted")
	held.ErrorClass = "batch_stopped_read_held"
	stoppedHeld.Last = &held
	stoppedHeld.Current = &engine.RunStatus{State: "failed", Reason: string(policy.ReasonFailed), LastFailure: &prior}

	f := &fakeClient{prs: []engine.PRView{unwatched, stoppedHeld}}
	m := NewModel(f)
	if err := m.RetryAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertRetryAllPreview(t, m, f, "manual-fail", "prior-fail")
}

func TestBatchRetryIncludesFailuresOlderThanSevenDays(t *testing.T) {
	oldPR := errorPRView("o/r", 15, "old-fail")
	oldPR.Last.FinishedAt = time.Now().Add(-14 * 24 * time.Hour)
	oldPR.Current = &engine.RunStatus{State: "failed", Reason: string(policy.ReasonFailed), LastFailure: oldPR.Last}
	f := &fakeClient{prs: []engine.PRView{oldPR}}
	m := NewModel(f)
	if canRetryPR(oldPR) {
		t.Fatal("expected inbox canRetryPR to exclude >7d error")
	}
	if err := m.previewBatch(t.Context(), engine.BatchFilter{AttemptIDs: []string{"old-fail"}}); err != nil {
		t.Fatal(err)
	}
	assertRetryAllPreview(t, m, f, "old-fail")
	m.cancelBatch()
	if err := m.RetryAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertRetryAllPreview(t, m, f, "old-fail")
}

type failingProgressClient struct {
	*fakeClient
	progressErr error
	stopErr     error
}

func (f *failingProgressClient) BatchRetryProgress(context.Context, string) (engine.BatchProgress, error) {
	return engine.BatchProgress{}, f.progressErr
}

func (f *failingProgressClient) StopBatchRetry(context.Context, string) (engine.BatchProgress, error) {
	return engine.BatchProgress{}, f.stopErr
}

func TestBatchRetryNotFoundAndErrorAbandon(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		stop bool
	}{
		{"refresh-404", &api.Error{Status: http.StatusNotFound}, false},
		{"stop-not-found", engine.ErrBatchNotFound, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &failingProgressClient{fakeClient: &fakeClient{prs: batchTestPRs()}, progressErr: tc.err, stopErr: tc.err}
			m := NewModel(f)
			ctx := t.Context()
			if err := m.previewBatch(ctx, engine.BatchFilter{AttemptIDs: []string{"a"}}); err != nil {
				t.Fatal(err)
			}
			if err := m.confirmBatch(ctx); err != nil {
				t.Fatal(err)
			}
			var err error
			if tc.stop {
				err = m.stopBatch(ctx)
			} else {
				err = m.refreshBatch(ctx)
			}
			if err == nil {
				t.Fatal("expected error from dead batch")
			}
			b := m.batchSnapshot()
			if b.ErrorKey != "batchNotFound" || b.Progress.BatchID != "" || !b.Open {
				t.Fatalf("not-found state = %+v", b)
			}
			if err := m.previewBatch(ctx, engine.BatchFilter{AttemptIDs: []string{"b"}}); err != nil {
				t.Fatal(err)
			}
			if got := m.batchSnapshot(); !got.Open || got.Preview.ID == "" || !slices.Equal(got.Filter.AttemptIDs, []string{"b"}) || got.ErrorKey != "" {
				t.Fatalf("new preview after not-found = %+v", got)
			}
		})
	}
	t.Run("generic-error-abandon", func(t *testing.T) {
		f := &failingProgressClient{fakeClient: &fakeClient{prs: batchTestPRs()}, progressErr: errors.New("backend down")}
		m := NewModel(f)
		ctx := t.Context()
		if err := m.previewBatch(ctx, engine.BatchFilter{AttemptIDs: []string{"a"}}); err != nil {
			t.Fatal(err)
		}
		if err := m.confirmBatch(ctx); err != nil {
			t.Fatal(err)
		}
		if err := m.refreshBatch(ctx); err == nil {
			t.Fatal("expected error")
		}
		if b := m.batchSnapshot(); b.ErrorKey != "batchError" || b.Progress.BatchID == "" {
			t.Fatalf("generic error state = %+v", b)
		}
		m.abandonBatch()
		if err := m.previewBatch(ctx, engine.BatchFilter{AttemptIDs: []string{"b"}}); err != nil {
			t.Fatal(err)
		}
		if got := m.batchSnapshot(); !got.Open || got.Preview.ID == "" || !slices.Equal(got.Filter.AttemptIDs, []string{"b"}) || got.ErrorKey != "" {
			t.Fatalf("new preview after abandon = %+v", got)
		}
	})
}
