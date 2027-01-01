package tray

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestRemoveRestoreAcrossRefreshAndRestart(t *testing.T) {
	client := sampleClient()
	app, window := newWindow(t, client)
	path := filepath.Join(t.TempDir(), "tray.json")
	app.BindPrefsFile(path)
	item, _ := app.selectedPR()
	click(t, window, app.T("common.more"))
	click(t, window, app.T("remove.action"))
	click(t, window, app.T("common.cancel"))
	if app.snap.isRemoved(item) {
		t.Fatal("cancel moved a row")
	}
	click(t, window, app.T("common.more"))
	click(t, window, app.T("remove.action"))
	click(t, window, app.T("remove.confirm"))
	if !app.snap.isRemoved(item) || app.prs.selected != client.prs[2].Key.String() || len(failedIDs(app.visiblePRs())) != 0 {
		t.Fatalf("wrong selection, visible failures or marker: %s %v", app.prs.selected, app.snap.removed)
	}
	if _, ok := app.retryTarget(item); ok {
		t.Fatal("deleted failure can still start a retry")
	}
	if counts := app.snap.queueStats(); counts.attention != 1 || counts.counts[queueFailed] != 0 || app.summary.attention != 1 {
		t.Fatalf("deleted failure still counted: %+v", counts)
	}
	if events, err := app.Refresh(t.Context()); err != nil || len(events) > 0 {
		t.Fatalf("refresh %v, %v", events, err)
	}
	syncFrame(app, window)
	if len(app.visiblePRs()) != 1 || len(app.snap.Items) != len(client.prs) {
		t.Fatal("refresh undid removal or destroyed source rows")
	}
	prefs, err := LoadPrefs(path)
	if err != nil || prefs.Removed["reviewer"][item.Key].Attempt != "att-fail" {
		t.Fatalf("missing persisted marker: %v %v", prefs, err)
	}
	other := NewApp(client)
	other.BindPrefsFile(path)
	other.SetWindowVisible(true)
	if _, err := other.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	reopened := openTester(t, other.View, 1180, 760, ui.TesterOptions{})
	settleFrames(reopened)
	if !other.snap.isRemoved(item) {
		t.Fatal("lost across restart")
	}
	pickStatus(t, reopened, other, fmt.Sprintf("%s %d", other.T(string(queueRemoved)), 1))
	if other.prs.scope != queueRemoved || other.prs.selected != item.Key || reopened.HasText(other.T("common.retry")) || !reopened.HasText(other.T("remove.restore")) {
		t.Fatalf("trash has wrong actions: scope=%q selected=%q texts=%q", other.prs.scope, other.prs.selected, reopened.Texts())
	}
	click(t, reopened, other.T("remove.restore"))
	click(t, reopened, other.T("remove.confirmRestore"))
	if other.snap.isRemoved(item) || other.prs.selected != item.Key || !reopened.HasText(other.T("common.retry")) {
		t.Fatalf("not restored: scope=%q selected=%q texts=%q", other.prs.scope, other.prs.selected, reopened.Texts())
	}
	if events, err := other.Refresh(t.Context()); err != nil || len(events) != 0 {
		t.Fatalf("restore announced an old error: %v %v", events, err)
	}
	prefs, err = LoadPrefs(path)
	if err != nil || len(prefs.Removed) != 0 {
		t.Fatalf("marker still present: %v %v", prefs, err)
	}
}

func TestNewCommitAndPublicationProblemLeaveTrash(t *testing.T) {
	client := sampleClient()
	app, window := newWindow(t, client)
	app.BindPrefsFile(filepath.Join(t.TempDir(), "tray.json"))
	rows := app.visiblePRs()
	if err := app.saveRemoval(app.identity(), rows, false); err != nil {
		t.Fatal(err)
	}
	client.mu.Lock()
	client.prs[1].Head = "bbb222"
	client.drafts[0].HasPublishIntent = true
	client.drafts[0].PublishIntentID = "in-flight"
	client.mu.Unlock()
	if _, err := app.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncFrame(app, window)
	if len(app.snap.removed) != 0 || len(app.visiblePRs()) != 2 {
		t.Fatalf("new activity hidden: %+v", app.snap.removed)
	}
	if enabled := app.visiblePRs()[1]; enabled.Attention != attnReconcile || canDiscardOnRemoval(enabled) || app.canStopOnRemoval(enabled) {
		t.Fatal("reconciliation was not protected")
	}
}

func TestRemoveEveryPRStateWithoutServiceWrites(t *testing.T) {
	client := sampleClient()
	closed := client.prs[1]
	closed.Key, closed.State = mustKey("example/core#99"), "closed"
	client.prs = append(client.prs, closed)
	app, window := newWindow(t, client)
	for _, item := range app.snap.Items {
		app.openPR(item.Repo, item.Number)
		syncFrame(app, window)
		click(t, window, app.T("common.more"))
		click(t, window, app.T("remove.action"))
		click(t, window, app.T("remove.confirm"))
		if !app.snap.isRemoved(item) {
			t.Fatalf("not removable: %s %s", item.Kind, item.Key)
		}
	}
	if rows := app.visiblePRs(); len(rows) != 0 {
		t.Fatalf("deleted rows still visible: %v", rows)
	}
	if len(app.snap.activeDrafts()) != 0 {
		t.Fatal("deleted drafts still generate notifications")
	}
	if follow := app.snap.autoFollow(); follow.running != 0 || follow.waiting != 0 {
		t.Fatalf("deleted active items still counted in autoFollow: %+v", follow)
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	for _, call := range client.calls {
		if strings.HasPrefix(call, "post ") || strings.HasPrefix(call, "discard ") || strings.HasPrefix(call, "cancel ") || strings.HasPrefix(call, "retry ") {
			t.Fatalf("unexpected service action: %s", call)
		}
	}
}

func TestRemoveCannotHideNewWorkOrOtherLogin(t *testing.T) {
	app := newTestApp(sampleClient())
	app.drain()
	removed := app.snap.Items
	if err := app.saveRemoval(app.identity(), removed, false); err != nil {
		t.Fatal(err)
	}
	snap := *app.snap
	snap.Auth.VerifiedLogin = "another"
	if len(snap.withRemoved(app.removed).removed) != 0 {
		t.Fatal("leaked another account's trash")
	}
	snap.Auth.VerifiedLogin = "ReViEwEr"
	if len(snap.withRemoved(app.removed).removed) != len(removed) {
		t.Fatal("case changed account")
	}
	for _, item := range removed {
		newer := item
		newer.View.Head = "abcdef123456"
		if app.snap.isRemoved(newer) {
			t.Fatalf("new head hidden for %s", item.Key)
		}
		newer = item
		newer.View.Request = &state.Request{ID: "new-request"}
		if app.snap.isRemoved(newer) {
			t.Fatal("new request hidden")
		}
		newer = item
		newer.Draft = &store.DraftSummary{ID: "new-draft", HeadSHA: item.View.Head}
		if app.snap.isRemoved(newer) {
			t.Fatal("new draft hidden")
		}
		newer = item
		newer.View.Running = &engine.AttemptView{ID: "new-attempt"}
		if app.snap.isRemoved(newer) {
			t.Fatal("new running attempt hidden")
		}
	}
}

func TestRemoveHistoricalAndRestoreFromDirectOpen(t *testing.T) {
	app, window := newWindow(t, sampleClient())
	app.prs.filter, app.prs.filterChosen = prFilterAll, true
	key := mustKey("example/core#23")
	past := PRItem{Historical: true, Key: key.String(), Number: key.Number, Repo: key.FullName(), View: engine.PRView{Key: key, Head: "b22", Last: &engine.AttemptView{ID: "old"}}}
	app.prs.history.rows = []PRItem{past}
	app.prs.history.checked = time.Now()
	app.prs.history.generation = app.snap.generation
	app.prs.selected = past.Key
	syncFrame(app, window)
	click(t, window, app.T("common.more"))
	click(t, window, app.T("remove.action"))
	click(t, window, app.T("remove.confirm"))
	if !app.snap.isRemoved(past) {
		t.Fatal("historical row not moved")
	}
	app.prs.history.rows = nil
	showScope(app, queueRemoved)
	syncFrame(app, window)
	if len(app.visiblePRs()) != 1 || app.prs.detail != nil {
		t.Fatal("missing history started a live action")
	}
	app.openPR(past.Repo, past.Number)
	syncFrame(app, window)
	click(t, window, app.T("remove.restore"))
	click(t, window, app.T("remove.confirmRestore"))
	if app.snap.isRemoved(past) || app.prs.selected != past.Key {
		t.Fatal("restore from history link failed")
	}
}

func TestRemoveDraftAndStopOnlyOnOptIn(t *testing.T) {
	for _, tc := range []struct {
		scope                queueScope
		check, confirm, call string
	}{
		{queueDraft, "remove.discard", "remove.discardConfirm", "discard draft-chat-7"},
		{queueRunning, "remove.cancelWork", "remove.stopConfirm", "cancel example/core#414  att-run aaa111"},
	} {
		t.Run(string(tc.scope), func(t *testing.T) {
			client := sampleClient()
			app, window := newWindow(t, client)
			showScope(app, tc.scope)
			syncFrame(app, window)
			item, _ := app.selectedPR()
			click(t, window, app.T("common.more"))
			click(t, window, app.T("remove.action"))
			if app.prs.removal.stop || app.prs.removal.discard {
				t.Fatal("destructive option was checked by default")
			}
			click(t, window, app.T(tc.check))
			click(t, window, app.T(tc.confirm))
			framesUntil(t, window, func() bool {
				app.SyncUI()
				return !app.isBusy("pr.action")
			})
			if !client.called(tc.call) || !app.snap.isRemoved(item) {
				t.Fatalf("missing %q or not removed; calls=%v", tc.call, client.calls)
			}
		})
	}
}

type rejectedDiscardClient struct{ *fakeClient }

func (f *rejectedDiscardClient) DiscardDraft(context.Context, string) error {
	return &api.Error{Status: 409}
}

func TestRemoveRejectsStaleTargetAndDiscardFailure(t *testing.T) {
	client := sampleClient()
	app := NewApp(&rejectedDiscardClient{client})
	app.SetWindowVisible(true)
	if _, err := app.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	window := openTester(t, app.View, 1180, 760, ui.TesterOptions{})
	settleFrames(window)
	showScope(app, queueDraft)
	syncFrame(app, window)
	item, _ := app.selectedPR()
	app.askRemoval([]PRItem{item}, false)
	dialog := app.prs.removal
	dialog.discard = true
	app.prs.removal = removalDialog{}
	original := app.snap
	for _, change := range []func(*Snapshot, *PRItem){
		func(snapshot *Snapshot, _ *PRItem) { snapshot.accountEpoch++ },
		func(snapshot *Snapshot, _ *PRItem) { snapshot.Config.Revision = "changed" },
		func(snapshot *Snapshot, _ *PRItem) { snapshot.PRsStale = true },
		func(_ *Snapshot, next *PRItem) { next.View.Head = "b33" },
		func(_ *Snapshot, next *PRItem) { next.Draft.ID = "different" },
		func(_ *Snapshot, next *PRItem) { next.Draft.HasPublishIntent = true },
		func(_ *Snapshot, next *PRItem) { next.Draft.Posting = true },
		func(_ *Snapshot, next *PRItem) { next.View.Publishing = true },
	} {
		next := *original
		next.Items = slices.Clone(original.Items)
		pos := slices.IndexFunc(next.Items, func(row PRItem) bool { return row.Key == item.Key })
		copyDraft := *item.Draft
		next.Items[pos].Draft = &copyDraft
		change(&next, &next.Items[pos])
		app.snap = &next
		if _, ok := app.removalCurrent(dialog); ok {
			t.Fatal("changed removal accepted")
		}
	}
	app.snap = original
	app.prs.wait = waitReady
	if _, ok := app.removalCurrent(dialog); ok {
		t.Fatal("wait bucket change accepted")
	}
	app.prs.wait = ""
	app.applyRemoval(dialog)
	settle(t, app, func() bool { return !app.isBusy("pr.action") })
	if app.snap.isRemoved(item) || len(app.visiblePRs()) != 1 {
		t.Fatal("failed discard disappeared")
	}
	app.navigate(PagePRs)
	if _, ok := app.removalCurrent(dialog); ok {
		t.Fatal("navigation retained obsolete confirmation")
	}
}

func TestRemoveSaveFailurePreservesCurrentSelection(t *testing.T) {
	app, window := newWindow(t, sampleClient())
	saved := Prefs{Removed: map[string]map[string]removedPR{"reviewer": {"org/name#3": {Head: "old"}}}}
	app.BindPrefs(func() (Prefs, error) { return saved, nil }, func(Prefs) error { return errors.New("read only") })
	syncFrame(app, window)
	item, _ := app.selectedPR()
	click(t, window, app.T("common.more"))
	click(t, window, app.T("remove.action"))
	click(t, window, app.T("remove.confirm"))
	if app.snap.isRemoved(item) || app.prs.selected != item.Key || len(saved.Removed["reviewer"]) != 1 {
		t.Fatal("failed save changed trash")
	}
}

func moreFailures(client *fakeClient) {
	for index, title := range []string{
		"fix(parser): keep unicode when retrying streamed messages",
		"fix(editor): restore the cursor after resolving a conflict",
		"feat(runtime): persist review progress across reconnects",
		"fix(cache): keep the prefix stable for concurrent workers",
		"feat(ui): preserve drafts on startup",
		"chore: update integration tests",
	} {
		clone := client.prs[1]
		clone.Title = title
		clone.Key = mustKey(fmt.Sprintf("acme/web-app#%d", 4590+index))
		failure := *clone.Last
		failure.ID, failure.PR = fmt.Sprintf("fail-%d", index), clone.Key.String()
		failure.FinishedAt = failure.FinishedAt.Add(-time.Duration(index+1) * time.Hour)
		failure.StartedAt = failure.FinishedAt.Add(-12 * time.Minute)
		failure.ErrorClass = policy.ErrClassProviderTransient
		failure.Error = "model API returned HTTP 503: upstream unavailable"
		clone.Last = &failure
		clone.Current = &engine.RunStatus{State: "failed", LastFailure: &failure, Latest: &failure, Attempts: 2}
		client.prs = append(client.prs, clone)
		client.attempts[failure.PR] = []engine.AttemptView{failure}
	}
}

func TestRemoveFilteredFailuresAndNeighbor(t *testing.T) {
	client := sampleClient()
	moreFailures(client)
	app, window := newWindow(t, client)
	showScope(app, queueFailed)
	app.prs.query = "fix("
	syncFrame(app, window)
	rows := app.visiblePRs()
	if len(rows) < 3 || len(rows) == len(client.prs)-6 {
		t.Fatal("fixture does not filter")
	}
	app.prs.selected = rows[1].Key
	syncFrame(app, window)
	click(t, window, app.T("common.more"))
	click(t, window, app.T("remove.action"))
	click(t, window, app.T("remove.confirm"))
	if app.prs.selected != rows[2].Key {
		t.Fatalf("selection jumped to %s, want %s", app.prs.selected, rows[2].Key)
	}
	click(t, window, app.T("remove.bulk"))
	click(t, window, app.T("remove.selectNone"))
	if _, ok := app.removalCurrent(app.prs.removal); ok {
		t.Fatal("can confirm an empty selection")
	}
	click(t, window, app.T("remove.selectAll"))
	click(t, window, rows[0].Key)
	count := len(rows) - 2
	click(t, window, fmt.Sprintf("%s (%d)", app.T("remove.confirm"), count))
	if got := app.visiblePRs(); len(got) != 1 || got[0].Key != rows[0].Key {
		t.Fatalf("selection was ignored: %v", got)
	}
	app.prs.query = ""
	syncFrame(app, window)
	if got := len(failedIDs(app.visiblePRs())); got != 7-count-1 {
		t.Fatalf("hidden or nonmatching items wrong: %d", got)
	}
	pickStatus(t, window, app, fmt.Sprintf("%s %d", app.T(string(queueRemoved)), count+1))
	if app.prs.scope != queueRemoved {
		t.Fatalf("failed to enter trash via status menu: scope=%q", app.prs.scope)
	}
	click(t, window, app.T("remove.bulkRestore"))
	click(t, window, fmt.Sprintf("%s (%d)", app.T("remove.confirmRestore"), count+1))
	if len(app.snap.removed) != 0 || app.snap.queueStats().counts[queueFailed] != 7 {
		t.Fatalf("failed to restore all: removed=%d failed=%d", len(app.snap.removed), app.snap.queueStats().counts[queueFailed])
	}
}

func TestRemovePreservesMarkerAcrossRestartFallbackAndRequestCompletion(t *testing.T) {
	client := sampleClient()
	// PR moved to head bbb222 while Last still points to older failed attempt on aaa111.
	client.prs[1].Head = "bbb222"
	client.prs[1].Last.Head = "aaa111"
	app := newTestApp(client)
	app.drain()
	var target PRItem
	for _, it := range app.snap.Items {
		if it.Key == client.prs[1].Key.String() {
			target = it
			break
		}
	}
	if err := app.saveRemoval(app.identity(), []PRItem{target}, false); err != nil {
		t.Fatal(err)
	}
	// Simulate service restart before re-observing PR: View.Head is empty, Last still points to att-fail.
	client.mu.Lock()
	client.prs[1].Head = ""
	client.mu.Unlock()
	if _, err := app.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	app.drain()
	if !app.snap.isRemoved(target) || len(app.snap.removed) == 0 {
		t.Fatalf("restart fallback cleared removal marker: %+v", app.snap.removed)
	}

	// Simulate removing a PR while a follow-up recheck is running alongside Last,
	// then the recheck finishes leaving Last intact.
	recheckItem := target
	recheckItem.View.Head = "bbb222"
	recheckItem.View.Running = &engine.AttemptView{ID: "att-recheck", Head: "bbb222"}
	if err := app.saveRemoval(app.identity(), []PRItem{recheckItem}, false); err != nil {
		t.Fatal(err)
	}
	afterRecheck := recheckItem
	afterRecheck.View.Running = nil
	if !app.snap.isRemoved(afterRecheck) {
		t.Fatal("finishing recheck invalidated removal of PR with prior Last attempt")
	}

	// Simulate removing a queued request R, then R completes as Last with RequestID=R.
	queued := target
	queued.View.Head = "ccc333"
	queued.View.Last = nil
	queued.View.Request = &state.Request{ID: "req-42"}
	if err := app.saveRemoval(app.identity(), []PRItem{queued}, false); err != nil {
		t.Fatal(err)
	}
	finished := queued
	finished.View.Request = nil
	finished.View.Last = &engine.AttemptView{ID: "att-from-req-42", Head: "ccc333", RequestID: "req-42"}
	if !app.snap.isRemoved(finished) {
		t.Fatal("same request completion resurfaced removed PR")
	}
}

func TestResurfacedDraftEmitsPostedNotificationAndRestoreSuppressesOldDuringPartialPoll(t *testing.T) {
	client := sampleClient()
	app := newTestApp(client)
	app.drain()
	var draftItem PRItem
	for _, it := range app.snap.Items {
		if it.Key == "example/chat#7" {
			draftItem = it
			break
		}
	}
	if err := app.saveRemoval(app.identity(), []PRItem{draftItem}, false); err != nil {
		t.Fatal(err)
	}
	// Draft is published with reconciliation needed -> resurfaces and must emit EventDraftPosted.
	client.mu.Lock()
	client.drafts[0].Status = store.DraftPosted
	client.drafts[0].HasPublishIntent = true
	client.drafts[0].PublishIntentID = "intent-posted"
	client.mu.Unlock()
	events, err := app.Refresh(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	app.drain()
	foundPosted := false
	for _, ev := range events {
		if _, ok := ev.(EventDraftPosted); ok {
			foundPosted = true
		}
	}
	if !foundPosted {
		t.Fatalf("expected EventDraftPosted on resurfaced draft, got %v", events)
	}

	// Restart with a removed open draft, then restore while a concurrent partial poll made a.last non-current.
	client2 := sampleClient()
	path := filepath.Join(t.TempDir(), "tray.json")
	if err := SavePrefs(path, Prefs{
		Theme: "system",
		Removed: map[string]map[string]removedPR{
			"reviewer": {"example/chat#7": {Head: "aaa111", Attempt: "att-ready", Draft: "draft-chat-7", At: time.Now().Add(-time.Minute)}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	app2 := NewApp(client2)
	app2.BindPrefsFile(path)
	app2.SetWindowVisible(true)
	if _, err := app2.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	app2.drain()
	var removedDraft PRItem
	for _, it := range app2.snap.Items {
		if it.Key == "example/chat#7" {
			removedDraft = it
			break
		}
	}
	// Simulate concurrent partial poll failure making a.last non-current right before restore saves.
	app2.mu.Lock()
	partial := *app2.last
	partial.DraftErr = errors.New("transient")
	app2.last = &partial
	app2.mu.Unlock()
	if err := app2.saveRemoval(app2.identity(), []PRItem{removedDraft}, true); err != nil {
		t.Fatal(err)
	}
	if events, err := app2.Refresh(t.Context()); err != nil || len(events) != 0 {
		t.Fatalf("restoring during partial poll replayed old notification: events=%v err=%v", events, err)
	}
}

func TestRemoveHistoryVisibilityAndOwnedManualReviewAfterRestart(t *testing.T) {
	client := sampleClient()
	path := filepath.Join(t.TempDir(), "tray.json")
	app := NewApp(client)
	app.BindPrefsFile(path)
	app.SetWindowVisible(true)
	if _, err := app.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	app.drain()

	// 1. Unattributed history row in acme/web-app must be hidden from Trash when repo loses access.
	unownedKey := mustKey("acme/web-app#901")
	unowned := PRItem{Historical: true, Key: unownedKey.String(), Repo: unownedKey.FullName(), Number: unownedKey.Number,
		View: engine.PRView{Key: unownedKey, Head: "h1", Last: &engine.AttemptView{ID: "old-1"}}}
	app.prs.history.rows = []PRItem{unowned}
	if err := app.saveRemoval(app.identity(), []PRItem{unowned}, false); err != nil {
		t.Fatal(err)
	}
	// 2. Owned out-of-inventory manual review must survive restart in Trash.
	manualKey := mustKey("other/manual#7")
	manual := PRItem{Historical: true, Key: manualKey.String(), Repo: manualKey.FullName(), Number: manualKey.Number,
		View: engine.PRView{Key: manualKey, Head: "h2", Last: &engine.AttemptView{ID: "man-1", ReviewLogin: "reviewer"}}}
	if err := app.saveRemoval(app.identity(), []PRItem{manual}, false); err != nil {
		t.Fatal(err)
	}

	// Revoke access to Acme/Web-App on same login without resetting history cache.
	client.mu.Lock()
	client.inventory.Repos[0].ReadPulls = "no_access"
	client.mu.Unlock()
	if _, err := app.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	app.drain()
	got := app.removedItems()
	if len(got) != 1 || got[0].Key != manual.Key {
		t.Fatalf("expected only owned manual item in trash after repo revoke, got %v", got)
	}

	// Restart fresh (history cache empty): owned out-of-inventory manual review must still appear in Trash.
	restarted := NewApp(client)
	restarted.BindPrefsFile(path)
	restarted.SetWindowVisible(true)
	if _, err := restarted.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	restarted.drain()
	got = restarted.removedItems()
	if len(got) != 1 || got[0].Key != manual.Key {
		t.Fatalf("owned manual review lost from trash after restart: %v", got)
	}
}

func TestRemoveInvalidatesBatchPreviewAndHandlesPrefsConflictAndUnavailable(t *testing.T) {
	client := sampleClient()
	app, window := newWindow(t, client)
	b := sampleBatch(app)
	// Match att-fail on acme/web-app#4616.
	b.preview.Items[0].AttemptID = "att-fail"
	app.prs.batch = b
	if !app.batchValid(app.prs.batch) {
		t.Fatal("expected batch preview valid before removal")
	}
	var failedItem PRItem
	for _, it := range app.snap.Items {
		if it.Key == "acme/web-app#4616" {
			failedItem = it
			break
		}
	}
	if err := app.saveRemoval(app.identity(), []PRItem{failedItem}, false); err != nil {
		t.Fatal(err)
	}
	if app.batchValid(app.prs.batch) {
		t.Fatal("batch preview stayed valid after selected PR was removed")
	}

	// Trash query with no matches must not claim entire Trash is empty in detail pane.
	showScope(app, queueRemoved)
	app.prs.query = "nonexistent-pr"
	syncFrame(app, window)
	if window.HasText(app.T("remove.empty")) {
		t.Fatalf("filtered empty trash wrongly displayed remove.empty: %q", window.Texts())
	}

	// Concurrent prefs file change during restore must not falsely report restored.
	path := filepath.Join(t.TempDir(), "tray.json")
	app2, window2 := newWindow(t, sampleClient())
	app2.BindPrefsFile(path)
	item, _ := app2.selectedPR()
	if err := app2.saveRemoval(app2.identity(), []PRItem{item}, false); err != nil {
		t.Fatal(err)
	}
	showScope(app2, queueRemoved)
	syncFrame(app2, window2)
	app2.askRemoval([]PRItem{item}, true)
	dialog := app2.prs.removal
	// Externally update marker timestamp in tray.json before confirming restore.
	prefs, err := LoadPrefs(path)
	if err != nil {
		t.Fatal(err)
	}
	mark := prefs.Removed["reviewer"][item.Key]
	mark.At = mark.At.Add(time.Minute)
	prefs.Removed["reviewer"][item.Key] = mark
	if err := SavePrefs(path, prefs); err != nil {
		t.Fatal(err)
	}
	app2.applyRemoval(dialog)
	if !app2.snap.isRemoved(item) {
		t.Fatal("conflicting newer marker was deleted")
	}

	// BindPrefsUnavailable must fail removal instead of silently succeeding in memory.
	app3 := newTestApp(sampleClient())
	app3.drain()
	app3.BindPrefsUnavailable(errors.New("config dir unavailable"))
	if err := app3.saveRemoval(app3.identity(), []PRItem{failedItem}, false); err == nil {
		t.Fatal("expected error when prefs storage is unavailable")
	}
	if app3.snap.isRemoved(failedItem) {
		t.Fatal("unavailable prefs mutated memory state")
	}
}

func TestRemoveCancelPersistsAcrossTransientAccountEpochChange(t *testing.T) {
	client := sampleClient()
	app, window := newWindow(t, client)
	path := filepath.Join(t.TempDir(), "tray.json")
	app.BindPrefsFile(path)
	showScope(app, queueRunning)
	syncFrame(app, window)
	item, _ := app.selectedPR()
	app.askRemoval([]PRItem{item}, false)
	dialog := app.prs.removal
	dialog.stop = true
	app.prs.removal = removalDialog{}
	app.applyRemoval(dialog)
	// Bump accountEpoch transiently before the action callback drains.
	next := *app.snap
	next.accountEpoch++
	next.accountPending = true
	app.snap = &next
	settle(t, app, func() bool { return !app.isBusy("pr.action") })
	prefs, err := LoadPrefs(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := prefs.Removed["reviewer"][item.Key]; !ok {
		t.Fatalf("canceled PR was not saved to Trash after transient accountEpoch bump: %+v", prefs.Removed)
	}
}

type statusTimeoutClient struct {
	*fakeClient
	responses []error
	callsMade int
}

func (client *statusTimeoutClient) Status(ctx context.Context) (api.Status, error) {
	client.callsMade++
	if len(client.responses) > 0 {
		err := client.responses[0]
		client.responses = client.responses[1:]
		return api.Status{}, err
	}
	return client.fakeClient.Status(ctx)
}

func TestStatusTimeoutRecoveryPreservesSession(t *testing.T) {
	for _, tc := range []struct {
		name      string
		responses []error
		calls     int
		online    bool
	}{
		{"single", []error{fmt.Errorf("status: %w", context.DeadlineExceeded)}, 2, true},
		{"repeated", []error{context.DeadlineExceeded, context.DeadlineExceeded}, 2, false},
		{"unauthorized", []error{&api.Error{Status: 401}}, 1, false},
		{"canceled", []error{context.Canceled}, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := sampleClient()
			app := newTestApp(client)
			app.drain()
			prev := app.snap
			status := &statusTimeoutClient{fakeClient: client, responses: tc.responses}
			app.client = status
			_, err := app.Refresh(t.Context())
			app.drain()
			if status.callsMade != tc.calls || app.snap.Online != tc.online || (err == nil) != tc.online {
				t.Fatalf("calls=%d online=%t err=%v", status.callsMade, app.snap.Online, err)
			}
			if tc.online && (prev.accountEpoch != app.snap.accountEpoch || len(app.snap.Items) != len(prev.Items)) || !tc.online && len(app.snap.Items) != 0 {
				t.Fatal("incorrect account data after status timeout")
			}
		})
	}
}
