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
	click(t, window, app.T("remove.action"))
	click(t, window, app.T("common.cancel"))
	if app.snap.isRemoved(item) {
		t.Fatal("cancel moved a row")
	}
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
