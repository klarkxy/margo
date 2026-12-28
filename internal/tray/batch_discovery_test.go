package tray

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
)

func pollBatches(t *testing.T, a *App) {
	t.Helper()
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	settleBatch(t, a)
}

func TestBatchExitUnknownAfterLostResponse(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusMethodNotAllowed} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			a, f := batchApp()
			f.commitErr = context.DeadlineExceeded
			f.progressErr = &api.Error{Status: status}
			a.retryBatch("commit")
			settleBatch(t, a)
			b := &a.prs.batch
			if b.notice != "batch.unknown" {
				t.Fatalf("ambiguous progress permitted replay: %q", b.notice)
			}
			a.retryBatch("commit")
			a.retryBatch("stop")
			b.preview.ExpiresAt = time.Now().Add(-time.Minute)
			tt := openTester(t, a.View, 800, 560, ui.TesterOptions{})
			settleFrames(tt)
			click(t, tt, a.T("common.close"))
			if !b.running() || a.canPreviewBatch() {
				t.Fatal("closing lost the original submission")
			}
			click(t, tt, a.T("pr.batch"))
			if !tt.HasText(a.T("batch.forget")) || tt.HasText(a.T("batch.replay")) || tt.HasText(a.T("pr.stopBatch")) {
				t.Fatalf("unknown receipt actions: %v", tt.Texts())
			}
			click(t, tt, a.T("batch.forget"))
			if b.tracking() || b.open || !a.canPreviewBatch() || len(f.commits) != 1 || len(f.stops) != 0 {
				t.Fatalf("exit affected the service or left preview blocked: %+v", b)
			}
		})
	}
}

func TestBatchForgetPersistsAcrossDiscovery(t *testing.T) {
	a, f := batchApp()
	a.retryBatch("commit")
	settleBatch(t, a)
	f.progressErr = context.DeadlineExceeded
	a.retryBatch("refresh")
	settleBatch(t, a)
	tt := openTester(t, a.View, 800, 560, ui.TesterOptions{})
	settleFrames(tt)
	click(t, tt, a.T("batch.forget"))
	f.index = engine.BatchIndex{Account: a.identity(), IDs: []string{"sample"}}
	f.progressErr = nil
	f.receipts["sample"] = engine.BatchProgress{BatchID: "sample", Account: a.identity()}
	pollBatches(t, a)
	if a.prs.batch.tracking() || !a.canPreviewBatch() || len(f.reads) != 1 || len(f.stops) != 0 {
		t.Fatalf("poll resumed an explicitly dismissed receipt: %+v, reads=%v", a.prs.batch, f.reads)
	}
	// A new ID remains discoverable while the dismissed one is active.
	f.index.IDs = []string{"sample", "next", "sample"}
	f.receipts["next"] = engine.BatchProgress{BatchID: "next", Account: a.identity()}
	a.prs.batchIndex.probedAt = time.Time{}
	pollBatches(t, a)
	if a.prs.batch.id != "next" || len(a.prs.batch.others) != 0 || !slices.Equal(f.reads, []string{"sample", "next"}) {
		t.Fatalf("dismissal affected other receipts: %+v, reads=%v", a.prs.batch, f.reads)
	}
}

func TestBatchDiscoveryWhileRunningAndOpen(t *testing.T) {
	a, f := batchApp()
	a.prs.batch = batchView{}
	f.index = engine.BatchIndex{Account: a.identity(), IDs: []string{"one", "two", "three"}}
	for _, id := range []string{"one", "two", "three", "four", "five"} {
		f.receipts[id] = engine.BatchProgress{Account: f.index.Account, BatchID: id}
	}
	pollBatches(t, a)
	b := &a.prs.batch
	b.open = true
	a.nextBatch(true)
	settleBatch(t, a)
	f.index.IDs = []string{"one", "two", "three", "four", "four", ""}
	pollBatches(t, a)
	if !slices.Equal(b.others, []string{"three", "one"}) {
		t.Fatal("discovery repeated before the probe interval", b.others)
	}
	a.prs.batchIndex.probedAt = time.Now().Add(-time.Minute)
	pollBatches(t, a)
	if b.id != "two" || !b.open || !slices.Equal(b.others, []string{"three", "one", "four"}) || !slices.Equal(f.reads, []string{"one", "two", "two", "two"}) {
		t.Fatalf("active rotation lost or incomplete: %+v, reads=%v", b, f.reads)
	}
	f.receipts["two"] = engine.BatchProgress{BatchID: "two", Account: a.identity(), Done: true}
	pollBatches(t, a)
	f.index.IDs = []string{"one", "four", "five"}
	a.prs.batchIndex.probedAt = time.Now().Add(-time.Minute)
	pollBatches(t, a)
	if !b.progress.Done || !b.open || b.id != "two" || !slices.Equal(b.others, []string{"one", "four", "five"}) {
		t.Fatalf("open receipt lost or index not reconciled: %+v", b)
	}
	a.nextBatch(true)
	settleBatch(t, a)
	if b.id != "one" || !slices.Equal(b.others, []string{"four", "five"}) {
		t.Fatal("rotated to a completed batch", b)
	}
}

// Hold only the first index read. Receipt queries must continue independently.
type heldBatchIndex struct {
	*batchTestClient
	started, release chan struct{}
}

func (c *heldBatchIndex) ActiveBatchRetries(ctx context.Context) (engine.BatchIndex, error) {
	select {
	case <-c.started:
		return c.batchTestClient.ActiveBatchRetries(ctx)
	default:
	}
	index := c.index
	close(c.started)
	select {
	case <-c.release:
		return index, nil
	case <-ctx.Done():
		return engine.BatchIndex{}, ctx.Err()
	}
}

func holdBatchIndex(t *testing.T, a *App, f *batchTestClient) func() {
	t.Helper()
	c := &heldBatchIndex{f, make(chan struct{}), make(chan struct{})}
	a.client = c
	a.syncBatch()
	select {
	case <-c.started:
	case <-time.After(3 * time.Second):
		t.Fatal("active index was not requested")
	}
	return func() { close(c.release); settleBatch(t, a) }
}

func TestBatchIndexCannotUndoExitOrBlockProgress(t *testing.T) {
	a, f := batchApp()
	a.retryBatch("commit")
	settleBatch(t, a)
	f.progressErr = context.DeadlineExceeded
	// The response may have been generated before the commit was visible.
	f.index = engine.BatchIndex{Account: a.identity()}
	release := holdBatchIndex(t, a, f)
	settle(t, a, func() bool { return !a.isBusy("batch") })
	if !slices.Equal(f.reads, []string{"sample"}) || a.prs.batch.notice != "batch.unavailable" {
		t.Fatal("slow index blocked the progress query")
	}
	a.forgetBatch()
	release()
	f.index.IDs = []string{"sample"}
	a.prs.batchIndex.probedAt = time.Time{}
	pollBatches(t, a)
	if a.prs.batch.tracking() || !a.canPreviewBatch() || len(f.stops) != 0 || len(f.reads) != 1 {
		t.Fatal("an older index undid an explicit exit", a.prs.batch)
	}
	f.index.IDs = nil
	a.prs.batchIndex.probedAt = time.Time{}
	pollBatches(t, a)
	if len(a.dismissedBatches.ids) != 0 {
		t.Fatal("completed batch still suppressed")
	}
}

func TestBatchLateIndexAcrossDefaultSwitch(t *testing.T) {
	a, f := batchApp()
	a.prs.batch = batchView{}
	f.index = engine.BatchIndex{Account: a.identity(), IDs: []string{"old"}}
	release := holdBatchIndex(t, a, f)
	// Even a verified login with the same spelling does not resurrect
	// callbacks from the previous credential mode. Coalesce both polls.
	f.config.ActiveGitHubUser, f.config.Config.GitHub.User = "", ""
	f.auth = api.GitHubAuthStatus{Mode: "default", Source: "gh", VerifiedLogin: a.identity()}
	f.index.IDs = []string{"new"}
	f.receipts["new"] = engine.BatchProgress{BatchID: "new", Account: a.identity()}
	for range 2 {
		if _, err := a.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	a.drain()
	release()
	pollBatches(t, a)
	if a.prs.batch.id != "new" || slices.Contains(f.reads, "old") {
		t.Fatalf("accepted a previous session index: id=%q reads=%v", a.prs.batch.id, f.reads)
	}
}

func TestBatchDiscoveryPreservesPendingSelection(t *testing.T) {
	a, f := batchApp()
	f.commitErr = context.DeadlineExceeded
	f.progressErr = &api.Error{Status: http.StatusInternalServerError}
	b := &a.prs.batch
	b.excluded["two"] = true
	f.index = engine.BatchIndex{Account: a.identity(), IDs: []string{"other"}}
	pollBatches(t, a)
	if !b.open || b.id != "sample" || !b.excluded["two"] || !slices.Equal(b.others, []string{"other"}) {
		t.Fatal("discovery replaced the open selection", b)
	}
	a.retryBatch("commit")
	settleBatch(t, a)
	a.prs.batchIndex.probedAt = time.Time{}
	f.index.IDs = []string{"sample", "other", "other"}
	pollBatches(t, a)
	a.nextBatch(true)
	if b.id != "sample" || b.notice != "batch.unknown" || !slices.Equal(b.pending.AttemptIDs, []string{"one"}) || !slices.Equal(b.others, []string{"other"}) {
		t.Fatal("lost the confirmed selection", b)
	}
	f.progressErr = nil
	f.receipts["other"] = engine.BatchProgress{BatchID: "other", Account: a.identity()}
	a.forgetBatch()
	settleBatch(t, a)
	if b.id != "other" || !b.open || b.pending.BatchID != "" || len(f.commits) != 1 || len(f.stops) != 0 {
		t.Fatal("exit did not advance to the other receipt safely", b)
	}
}

func TestBatchExitBlockedDuringRead(t *testing.T) {
	a, f := batchApp()
	f.commitErr, f.progressErr = context.DeadlineExceeded, context.DeadlineExceeded
	a.retryBatch("commit")
	settleBatch(t, a)
	f.reads = nil
	c := &delayedBatchRead{f, make(chan struct{}), make(chan struct{})}
	a.client = c
	a.retryBatch("refresh")
	select {
	case <-c.started:
	case <-time.After(3 * time.Second):
		t.Fatal("read did not start")
	}
	a.forgetBatch()
	if !a.prs.batch.running() || a.prs.batch.pending.BatchID != "sample" {
		t.Error("discarded a submission while the receipt was in flight")
	}
	close(c.release)
	settleBatch(t, a)
	if a.prs.batch.notice != "batch.missing" || len(f.commits) != 1 || len(f.stops) != 0 {
		t.Fatal("late receipt result did not apply safely", a.prs.batch)
	}
}

func TestBatchDismissalAcrossReconnect(t *testing.T) {
	for _, owner := range []string{"margorita", "second"} {
		t.Run(owner, func(t *testing.T) {
			a, f := batchApp()
			a.retryBatch("commit")
			settleBatch(t, a)
			f.progressErr = context.DeadlineExceeded
			a.retryBatch("refresh")
			settleBatch(t, a)
			a.forgetBatch()
			f.offline = true
			if _, err := a.Refresh(t.Context()); !errors.Is(err, api.ErrNotRunning) {
				t.Fatal(err)
			}
			a.drain()
			f.offline = false
			f.config.ActiveGitHubUser, f.config.Config.GitHub.User = owner, owner
			f.auth = api.GitHubAuthStatus{Mode: "dedicated", ConfiguredUser: owner, ActiveUser: owner, VerifiedLogin: owner}
			f.inventory.Login = owner
			f.index = engine.BatchIndex{Account: owner, IDs: []string{"sample"}}
			f.receipts["sample"] = engine.BatchProgress{BatchID: "sample", Account: owner}
			f.progressErr = nil
			pollBatches(t, a)
			if owner == "margorita" {
				if a.prs.batch.tracking() || len(f.reads) != 1 || !a.canPreviewBatch() {
					t.Fatalf("same owner lost dismissal: %+v, reads=%v", a.prs.batch, f.reads)
				}
			} else if a.prs.batch.account() != owner || a.prs.batch.id != "sample" || len(f.reads) != 2 {
				t.Fatalf("suppressed a different owner's batch: %+v, reads=%v", a.prs.batch, f.reads)
			}
		})
	}
}

func TestBatchIndexFindsLateAdmissionWithoutReplay(t *testing.T) {
	a, f := batchApp()
	f.commitErr, f.progressErr = context.DeadlineExceeded, engine.ErrBatchNotFound
	a.retryBatch("commit")
	settleBatch(t, a)
	if a.prs.batch.notice != "batch.missing" {
		t.Fatal(a.prs.batch)
	}
	f.index = engine.BatchIndex{Account: a.identity(), IDs: []string{"sample", "other"}}
	f.receipts["sample"] = engine.BatchProgress{BatchID: "sample", Account: a.identity()}
	f.progressErr = nil
	pollBatches(t, a)
	b := a.prs.batch
	if b.pending.BatchID != "" || b.progress.BatchID != "sample" || len(f.commits) != 1 || len(f.reads) != 2 || !slices.Equal(b.others, []string{"other"}) {
		t.Fatalf("lost or replayed a late admission: %+v, reads=%v", b, f.reads)
	}
}

func TestBatchLateProgressAfterDefaultSwitch(t *testing.T) {
	a, f := batchApp()
	a.retryBatch("commit")
	settleBatch(t, a)
	c := &delayedBatchRead{f, make(chan struct{}), make(chan struct{})}
	a.client = c
	a.retryBatch("refresh")
	select {
	case <-c.started:
	case <-time.After(3 * time.Second):
		t.Fatal("read did not start")
	}
	f.config.ActiveGitHubUser, f.config.Config.GitHub.User = "", ""
	f.auth = api.GitHubAuthStatus{Mode: "default", Source: "gh", VerifiedLogin: "second"}
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.drain()
	close(c.release)
	settleBatch(t, a)
	if a.prs.batch.open || a.prs.batch.tracking() || len(f.reads) != 1 || len(a.toasts) != 0 {
		t.Fatalf("old 404 leaked through credential change: %+v, toasts=%v", a.prs.batch, a.toasts)
	}
}

type batchAuthClient struct {
	*batchTestClient
	authErr error
}

func (c *batchAuthClient) GitHubAuth(ctx context.Context, verify, discover bool) (api.GitHubAuthStatus, error) {
	if c.authErr != nil {
		return api.GitHubAuthStatus{}, c.authErr
	}
	return c.fakeClient.GitHubAuth(ctx, verify, discover)
}

func TestBatchDedicatedToDefaultWaitsForFreshAuth(t *testing.T) {
	for _, view := range []string{"preview", "done"} {
		t.Run(view, func(t *testing.T) {
			a, f := batchApp()
			c := &batchAuthClient{batchTestClient: f, authErr: errors.New("temporary auth failure")}
			a.client = c
			if view == "done" {
				a.prs.batch = batchView{open: true, id: "old", progress: engine.BatchProgress{BatchID: "old", Account: a.identity(), Done: true}}
			}
			f.config.ActiveGitHubUser, f.config.Config.GitHub.User = "", ""
			f.auth = api.GitHubAuthStatus{Mode: "default", Source: "gh", VerifiedLogin: "second"}
			f.status.InventoryVersion, f.inventory.InventoryVersion, f.inventory.Login = "second-version", "second-version", "second"
			f.index = engine.BatchIndex{Account: "second", IDs: []string{"new"}}
			f.receipts["new"] = engine.BatchProgress{BatchID: "new", Account: "second"}
			pollBatches(t, a)
			if a.prs.batch.open || a.prs.batch.id != "" || a.batchOnline() || len(f.reads) != 0 {
				t.Fatalf("old %s survived default switch: %+v", view, a.prs.batch)
			}
			pollBatches(t, a)
			if a.batchOnline() || a.prs.batch.tracking() || len(f.reads) != 0 {
				t.Fatal("restored a batch before verifying default credentials")
			}
			c.authErr = nil
			pollBatches(t, a)
			pollBatches(t, a)
			if a.identity() != "second" || a.prs.batch.id != "new" || !a.prs.batch.running() || slices.Contains(f.reads, "old") {
				t.Fatalf("fresh default identity did not recover: %q, %+v, reads=%v", a.identity(), a.prs.batch, f.reads)
			}
		})
	}
}
