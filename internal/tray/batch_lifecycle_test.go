package tray

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
)

type batchTestClient struct {
	*fakeClient
	commitErr, progressErr, stopErr, draftErr, indexErr error
	commits                                             []engine.BatchCommit
	reads, stops                                        []string
	index                                               engine.BatchIndex
	receipts                                            map[string]engine.BatchProgress
}

func (f *batchTestClient) ActiveBatchRetries(context.Context) (engine.BatchIndex, error) {
	return f.index, f.indexErr
}

func (f *batchTestClient) CommitBatchRetry(_ context.Context, c engine.BatchCommit) (engine.BatchProgress, error) {
	f.commits = append(f.commits, c)
	return engine.BatchProgress{Account: c.Account, BatchID: c.BatchID}, f.commitErr
}

func (f *batchTestClient) BatchRetryProgress(_ context.Context, id string) (engine.BatchProgress, error) {
	f.reads = append(f.reads, id)
	return f.receipts[id], f.progressErr
}

func (f *batchTestClient) StopBatchRetry(_ context.Context, id string) (engine.BatchProgress, error) {
	f.stops = append(f.stops, id)
	p := f.receipts[id]
	p.Stopped = true
	return p, f.stopErr
}

func (f *batchTestClient) Drafts(ctx context.Context) ([]store.DraftSummary, error) {
	if f.draftErr != nil {
		return nil, f.draftErr
	}
	return f.fakeClient.Drafts(ctx)
}

func batchApp() (*App, *batchTestClient) {
	f := &batchTestClient{fakeClient: sampleClient(), receipts: map[string]engine.BatchProgress{}}
	a := newTestApp(f.fakeClient)
	a.drain()
	a.client = f
	a.prs.batch = sampleBatch(a)
	return a, f
}

func settleBatch(t *testing.T, a *App) {
	t.Helper()
	settle(t, a, func() bool { return !a.isBusy("batch") && !a.isBusy("batch.index") })
}

func TestBatchLostResponseClosesReopensAndReplaysOnlyConfirmedSelection(t *testing.T) {
	a, f := batchApp()
	b := &a.prs.batch
	b.excluded["two"] = true
	f.commitErr, f.progressErr = context.DeadlineExceeded, &api.Error{Status: http.StatusNotFound}
	a.retryBatch("commit")
	a.retryBatch("commit")
	b.open = false
	settleBatch(t, a)
	if b.open || !b.running() || b.notice != "batch.missing" || len(f.commits) != 1 || !slices.Equal(f.reads, []string{"sample"}) {
		t.Fatalf("lost receipt: %+v, commits=%d, reads=%v", b, len(f.commits), f.reads)
	}
	// A new list, a mutated transport buffer or a changed checkbox must
	// never widen the scope of an ambiguous submission.
	want := engine.BatchCommit{BatchID: "sample", PreviewID: "sample-preview", Account: a.identity(), AttemptIDs: []string{"one"}}
	if !reflect.DeepEqual(f.commits[0], want) {
		t.Fatal(f.commits)
	}
	f.commits[0].AttemptIDs[0] = "poison"
	b.excluded = map[string]bool{"one": true}
	a.previewRetry([]string{"another"})
	if f.called("batch preview") || a.isBusy("batch") {
		t.Fatal("replaced pending request")
	}
	tt := openTester(t, a.View, 800, 560, ui.TesterOptions{})
	settleFrames(tt)
	click(t, tt, a.T("pr.batch"))
	if !tt.HasText(a.T("batch.missing")) || !tt.HasText(a.T("batch.replay")) {
		t.Fatal(tt.Texts())
	}
	f.commitErr = nil
	click(t, tt, a.T("batch.replay"))
	framesUntil(t, tt, func() bool { return !a.isBusy("batch") })
	if len(f.commits) != 2 || !reflect.DeepEqual(f.commits[1], want) || b.pending.BatchID != "" || b.progress.BatchID != want.BatchID {
		t.Fatalf("wrong replay: %+v, progress=%+v", f.commits, b.progress)
	}
}

func TestBatchAcceptedTimeoutReconnectAfterExpiryAndDraftFailure(t *testing.T) {
	a, f := batchApp()
	a.prs.batch.excluded["two"] = true
	f.commitErr, f.progressErr = context.DeadlineExceeded, api.ErrNotRunning
	a.retryBatch("commit")
	settleBatch(t, a)
	b := &a.prs.batch
	if !b.running() || b.notice != "batch.unknown" || len(f.reads) != 1 {
		t.Fatal(b)
	}
	b.open = false
	b.preview.ExpiresAt = time.Now().Add(-time.Minute)
	// The server's receipt outlives the disconnected UI's identity.
	f.receipts[b.id] = engine.BatchProgress{BatchID: b.id, Account: a.identity(), Items: []engine.BatchItem{{Status: "running", AttemptID: "one"}}}
	f.offline = true
	if _, err := a.Refresh(t.Context()); !errors.Is(err, api.ErrNotRunning) {
		t.Fatal(err)
	}
	a.drain()
	f.offline = false
	f.config.Revision = "newer"
	f.draftErr = errors.New("unrelated draft failure")
	f.progressErr = nil
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	settleBatch(t, a)
	if a.canAct() || b.open || b.pending.BatchID != "" || !b.running() || b.progress.BatchID != "sample" || len(f.commits) != 1 || len(f.reads) != 2 {
		t.Fatalf("restore: %+v, reads=%v, commits=%d", b, f.reads, len(f.commits))
	}
	a.retryBatch("stop")
	settleBatch(t, a)
	a.retryBatch("stop")
	if a.isBusy("batch") || !b.progress.Stopped || !b.running() || !slices.Equal(f.stops, []string{"sample"}) {
		t.Fatal("repeated or lost stop")
	}
	b.open = true
	tt := openTester(t, a.View, 800, 560, ui.TesterOptions{})
	settleFrames(tt)
	if !tt.HasText(a.T("batch.stopping")) || tt.HasText(a.T("pr.stopBatch")) || !tt.HasText(a.T("common.refresh")) {
		t.Fatal(tt.Texts())
	}
	f.receipts[b.id] = engine.BatchProgress{Account: a.identity(), BatchID: b.id, Stopped: true, Done: true}
	click(t, tt, a.T("common.refresh"))
	framesUntil(t, tt, func() bool { return !a.isBusy("batch") })
	if b.running() || !b.progress.Done || !tt.HasText(a.T("stage.stopped")) || len(f.commits) != 1 {
		t.Fatal(tt.Texts())
	}
}

func TestBatchStaleReceiptCanExit(t *testing.T) {
	for _, action := range []string{"refresh", "stop", "unknown", "rejected"} {
		t.Run(action, func(t *testing.T) {
			a, f := batchApp()
			if action == "unknown" {
				f.commitErr = context.DeadlineExceeded
			}
			if action == "rejected" {
				f.commitErr = &api.Error{Status: http.StatusConflict}
			}
			f.progressErr = engine.ErrBatchNotFound
			f.stopErr = &api.Error{Status: http.StatusNotFound}
			a.retryBatch("commit")
			settleBatch(t, a)
			switch action {
			case "unknown":
				a.prs.batch.preview.ExpiresAt = time.Now().Add(-time.Minute)
				a.retryBatch("commit")
				if a.isBusy("batch") {
					t.Fatal("expired preview submitted")
				}
				tt := openTester(t, a.View, 800, 560, ui.TesterOptions{})
				settleFrames(tt)
				click(t, tt, a.T("batch.forget"))
			case "refresh", "stop":
				a.retryBatch(action)
				settleBatch(t, a)
			}
			if a.prs.batch.tracking() || len(f.commits) != 1 {
				t.Fatal("stale batch trapped the UI")
			}
			a.previewRetry([]string{"att-fail"})
			settleBatch(t, a)
			if !a.prs.batch.open || !a.batchValid(a.prs.batch) {
				t.Fatal("cannot preview a new batch")
			}
		})
	}
}

func TestBatchStartupDiscoveryAndAccountBoundaries(t *testing.T) {
	f := &batchTestClient{fakeClient: sampleClient(), draftErr: errors.New("drafts failed")}
	f.index = engine.BatchIndex{Account: "margorita", IDs: []string{"one", "two"}}
	f.receipts = map[string]engine.BatchProgress{
		"one": {Account: f.index.Account, BatchID: "one", Stopped: true},
		"two": {Account: f.index.Account, BatchID: "two"},
	}
	a := NewApp(f)
	a.SetWindowVisible(true)
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	settleBatch(t, a)
	b := &a.prs.batch
	if b.open || !b.running() || b.id != "one" || !b.progress.Stopped {
		t.Fatal(b)
	}
	tt := openTester(t, a.View, 800, 560, ui.TesterOptions{})
	settleFrames(tt)
	click(t, tt, a.T("pr.batch"))
	click(t, tt, a.T("batch.next"))
	framesUntil(t, tt, func() bool { return !a.isBusy("batch") })
	click(t, tt, a.T("pr.stopBatch"))
	framesUntil(t, tt, func() bool { return !a.isBusy("batch") })
	if !slices.Equal(f.stops, []string{"two"}) || !slices.Equal(f.reads, []string{"one", "two"}) || len(f.commits) != 0 {
		t.Fatal("wrong receipt controlled")
	}
	f.auth.VerifiedLogin, f.auth.ActiveUser, f.config.ActiveGitHubUser = "other", "other", "other"
	a.requestReload(func(r *reloadFlags) { r.auth = true })
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	settleBatch(t, a)
	if b.tracking() || b.open || len(f.reads) != 2 {
		t.Fatal("previous account's batch leaked")
	}
}

func TestBatchUnknownReceiptRejectsWrongAccountOrID(t *testing.T) {
	for _, result := range []engine.BatchProgress{
		{Account: "other", BatchID: "sample", Done: true},
		{Account: "margorita", BatchID: "other", Done: true},
		{},
	} {
		a, f := batchApp()
		f.commitErr = context.DeadlineExceeded
		f.receipts["sample"] = result
		a.retryBatch("commit")
		settleBatch(t, a)
		a.retryBatch("stop")
		a.retryBatch("commit")
		if a.isBusy("batch") || !a.prs.batch.running() || a.prs.batch.progress.BatchID != "" || a.prs.batch.pending.BatchID != "sample" || len(f.commits) != 1 || len(f.stops) != 0 {
			t.Fatal("foreign or malformed progress unlocked commit or stop")
		}
	}
}

// The old connection can finish after the next snapshot is already online.
type delayedBatchRead struct {
	*batchTestClient
	started, release chan struct{}
}

func (f *delayedBatchRead) BatchRetryProgress(ctx context.Context, id string) (engine.BatchProgress, error) {
	if len(f.reads) == 0 {
		f.reads = append(f.reads, id)
		close(f.started)
		select {
		case <-ctx.Done():
			return engine.BatchProgress{}, ctx.Err()
		case <-f.release:
			return engine.BatchProgress{}, &api.Error{Status: http.StatusNotFound}
		}
	}
	return f.batchTestClient.BatchRetryProgress(ctx, id)
}

func TestBatchLateReadAfterReconnectOrAccountChange(t *testing.T) {
	for _, changeAccount := range []bool{false, true} {
		a, f := batchApp()
		c := &delayedBatchRead{f, make(chan struct{}), make(chan struct{})}
		a.client = c
		a.retryBatch("commit")
		settleBatch(t, a)
		id := a.prs.batch.id
		f.receipts[id] = engine.BatchProgress{BatchID: id, Account: a.identity(), Stopped: true}
		a.retryBatch("refresh")
		select {
		case <-c.started:
		case <-time.After(3 * time.Second):
			t.Fatal("no read")
		}
		f.offline = true
		_, _ = a.Refresh(t.Context())
		a.drain()
		f.offline = false
		if changeAccount {
			f.config.ActiveGitHubUser, f.auth.ActiveUser, f.auth.VerifiedLogin = "other", "other", "other"
		}
		if _, err := a.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		a.drain()
		close(c.release)
		settleBatch(t, a)
		if changeAccount {
			if a.prs.batch.tracking() || len(f.reads) != 1 {
				t.Fatal("read followed a different account")
			}
		} else if !a.prs.batch.running() || !a.prs.batch.progress.Stopped || !slices.Equal(f.reads, []string{id, id}) {
			t.Fatalf("late 404 lost progress: %+v, reads=%v", a.prs.batch, f.reads)
		}
		if len(f.commits) != 1 {
			t.Fatal("reconnected by replaying a POST")
		}
	}
}

func TestBatchLegacyServiceCanTrackKnownID(t *testing.T) {
	a, f := batchApp()
	a.prs.batch = batchView{}
	f.indexErr = &api.Error{Status: http.StatusNotFound}
	a.syncBatch()
	settleBatch(t, a)
	if len(a.toasts) != 0 || a.prs.batch.tracking() {
		t.Fatal("optional discovery broke legacy service")
	}
	a.previewRetry([]string{"att-fail"})
	settleBatch(t, a)
	id := a.prs.batch.id
	f.receipts[id] = engine.BatchProgress{BatchID: id, Account: a.identity(), Done: true}
	f.commitErr = context.DeadlineExceeded
	a.retryBatch("commit")
	settleBatch(t, a)
	if !a.prs.batch.progress.Done || len(f.commits) != 1 || !slices.Equal(f.reads, []string{id}) {
		t.Fatal("failed to recover same receipt on older service")
	}
}

func TestBatchConfigSwitchBeforeAuthRefresh(t *testing.T) {
	a, f := batchApp()
	a.retryBatch("commit")
	settleBatch(t, a)
	// Config is polled more often than the verified GitHub identity.
	f.config.ActiveGitHubUser = "other"
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	settleBatch(t, a)
	if a.prs.batch.tracking() || a.prs.batch.open || len(f.reads) > 0 {
		t.Fatal("stale account remained visible")
	}
}
