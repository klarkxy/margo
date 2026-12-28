package tray

import (
	"context"
	"slices"
	"testing"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
)

type captureBatchClient struct {
	*fakeClient
	commit engine.BatchCommit
}

func (f *captureBatchClient) CommitBatchRetry(_ context.Context, commit engine.BatchCommit) (engine.BatchProgress, error) {
	f.commit = commit
	return engine.BatchProgress{BatchID: commit.BatchID, Account: commit.Account, Done: true}, nil
}
func TestBatchCommitsOnlyCheckedAttempts(t *testing.T) {
	f := &captureBatchClient{fakeClient: sampleClient()}
	a := newTestApp(f.fakeClient)
	a.drain()
	a.client = f
	a.prs.batch = sampleBatch(a)
	a.prs.batch.excluded["two"] = true
	a.retryBatch("commit")
	settle(t, a, func() bool { return !a.isBusy("batch") })
	if f.commit.All || !slices.Equal(f.commit.AttemptIDs, []string{"one"}) {
		t.Fatalf("selection widened: %+v", f.commit)
	}
}
func TestBatchSelectionUsesVisibleCandidates(t *testing.T) {
	f := &captureBatchClient{fakeClient: sampleClient()}
	a := newTestApp(f.fakeClient)
	a.drain()
	a.client = f
	b := sampleBatch(a)
	b.preview.Retryable, b.preview.Verify = 0, 99
	b.preview.Items = append(b.preview.Items, engine.BatchItem{AttemptID: "unknown", Status: "held"})
	b.excluded["not-in-response"] = true
	ids, n := b.selection()
	if n != 2 || !slices.Equal(ids, []string{"one", "two"}) {
		t.Fatalf("can retry %d, selected %v", n, ids)
	}
	a.prs.batch = b
	a.retryBatch("commit")
	settle(t, a, func() bool { return !a.isBusy("batch") })
	if f.commit.All || !slices.Equal(ids, f.commit.AttemptIDs) {
		t.Fatal(f.commit)
	}
}

func TestSingleRetryStaysManualEvenWithAutoPost(t *testing.T) {
	f := sampleClient()
	f.prs[1].Current.LastFailure.Params = &state.ReviewParams{Model: "deepseek/test", Fresh: true}
	a, tt := newWindow(t, f)
	if !a.cfg.base.Watch.AutoPost {
		t.Fatal("need automatic publication enabled for this regression")
	}
	click(t, tt, a.T("common.retry"))
	if !a.prs.manual.open || a.prs.manual.retryID != "att-fail" || a.prs.manual.params.Model != "deepseek/test" || a.prs.manual.params.Fresh {
		t.Fatalf("incorrect retry dialog %+v", a.prs.manual)
	}
	if !tt.HasText(a.T("pr.retryLocal")) {
		t.Fatal("retry outcome missing")
	}
	click(t, tt, a.T("pr.start"))
	framesUntil(t, tt, func() bool { return !a.isBusy("pr.action") })
	if !f.called("retry fei-craft/ds-bot#4616 att-fail aaa111 margorita") || f.called("review fei-craft/ds-bot#4616") || f.called("batch preview") || f.called("batch commit") {
		t.Fatal("single retry did not bind the selected failure")
	}
}

func TestCancelCannotFollowReplacementAttempt(t *testing.T) {
	f := sampleClient()
	a := newTestApp(f)
	a.drain()
	a.openPR("klarkxy/margo", 414)
	it, _ := a.selectedPR()
	a.askReview(it, "stop")
	q := a.prs.dialog
	if !a.reviewValid(q) {
		t.Fatal("current attempt cannot be canceled")
	}
	// Replace the snapshot without changing the PR number or head.
	snap := *a.snap
	snap.Items = slices.Clone(snap.Items)
	for i := range snap.Items {
		if snap.Items[i].Key == q.key {
			snap.Items[i].View.Running = &engine.AttemptView{ID: "replacement"}
		}
	}
	a.snap = &snap
	if a.reviewValid(q) {
		t.Fatal("old cancel would target a newer attempt")
	}
}

func TestBatchDoesNotCrossAccountOrConfigRevision(t *testing.T) {
	f := sampleClient()
	a := newTestApp(f)
	a.drain()
	a.previewRetry([]string{"att-fail"})
	settle(t, a, func() bool { return !a.isBusy("batch") })
	b := a.prs.batch
	if !a.batchValid(b) {
		t.Fatal("expected a valid preview")
	}
	b.preview.Account = "someoneelse"
	if a.batchValid(b) {
		t.Fatal("preview followed changed account")
	}
	a.prs.batch.revision = "older"
	a.retryBatch("commit")
	if a.isBusy("batch") || f.called("batch commit") {
		t.Fatal("batch submitted from a stale preview")
	}
}
