package tray

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
)

func TestDeliveryWithoutDetails(t *testing.T) {
	f := deliveryFixture("deferred")
	f.drafts[0].PublishReason = engine.ReasonRecheckPending
	f.drafts[0].PublishRetryAt = time.Time{}
	a, _ := deliveryWindow(t, f, 1180, 760, false)
	it, _ := a.selectedPR()
	var d *prDetails
	if d.readyToPost(it) {
		t.Fatal("missing details allowed publication")
	}
	a.excludeFinding(d, "c1", true)
	tt := openTester(t, func() {
		ui.Column().Style(fillW, s.Gap(sp2)).Children(func() {
			a.publicationStatus(it, d)
			a.findingChoice(it, d, f.full[it.Draft.ID].Findings[0])
		})
	}, 800, 560, ui.TesterOptions{})
	tt.Frame()
	if !tt.HasText(a.T("delivery.reason.recheck_pending")+"\n"+a.T("delivery.resume")) ||
		!tt.HasText(a.T("pr.takeover")) || tt.HasText(a.T("delivery.edit")) || tt.HasText(a.T("pr.include")) || len(a.prs.exclusions) > 0 {
		t.Fatalf("missing details lost the hold or allowed editing: %v", tt.Texts())
	}
}

type delayedTakeoverClient struct {
	*deliveryClient
	started, release chan struct{}
	load             chan struct{}
}

func (f *delayedTakeoverClient) DraftPreview(ctx context.Context, id string, drops []string) (store.Draft, string, error) {
	if f.load != nil {
		select {
		case <-f.load:
		case <-ctx.Done():
			return store.Draft{}, "", ctx.Err()
		}
	}
	return f.deliveryClient.DraftPreview(ctx, id, drops)
}

func (f *delayedTakeoverClient) TakeOverDraft(ctx context.Context, id, head, login string) error {
	err := f.deliveryClient.TakeOverDraft(ctx, id, head, login)
	close(f.started)
	select {
	case <-f.release:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestDeliveryTakeoverAfterRefresh(t *testing.T) {
	for _, mode := range []string{"other-edit", "same-edit", "loading", "other-account", "other-draft"} {
		t.Run(mode, func(t *testing.T) {
			f := &delayedTakeoverClient{deliveryClient: deliveryFixture("deferred"), started: make(chan struct{}), release: make(chan struct{})}
			a, tt := deliveryWindow(t, f, 1180, 980, false)
			f.load = make(chan struct{})
			finishLoad := sync.OnceFunc(func() { close(f.load) })
			defer finishLoad()
			release := sync.OnceFunc(func() { close(f.release) })
			defer release()
			old := a.prs.detail
			click(t, tt, a.T("severity.critical")+"   1")
			tt.Advance(time.Second)
			click(t, tt, a.T("pr.include"))
			click(t, tt, a.T("delivery.confirm.takeover"))
			select {
			case <-f.started:
			case <-time.After(5 * time.Second):
				t.Fatal("takeover did not start")
			}

			// The poll can observe the withdrawal before the action returns.
			f.mu.Lock()
			draft := f.full[old.draftID]
			if mode == "other-draft" {
				draft.ID = "replacement-draft"
				f.drafts[0].ID = draft.ID
			}
			draft.RetryDrops = []string{"w1"}
			f.full[draft.ID] = draft
			f.drafts[0].RetryDrops = draft.RetryDrops
			if mode == "other-account" {
				f.auth.VerifiedLogin = "another"
			}
			f.mu.Unlock()
			a.requestReload(func(r *reloadFlags) { r.auth = true })
			if _, err := a.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			tt.Frame()
			if mode == "other-account" {
				// An auth response alone must retire the old details, not
				// authorize edits with the previous account's inventory.
				if !a.snap.accountPending || a.canAct() || a.prs.detail != nil {
					t.Fatal("pending switch exposed the previous draft")
				}
				f.mu.Lock()
				f.config.ActiveGitHubUser, f.config.Config.GitHub.User = "another", "another"
				f.auth.ActiveUser, f.auth.ConfiguredUser, f.inventory.Login = "another", "another", "another"
				f.status.InventoryVersion, f.inventory.InventoryVersion = "inv-2", "inv-2"
				f.mu.Unlock()
				refreshIdentity(t, a)
				refreshIdentity(t, a)
				a.openPR("klarkxy/dorothy", 7)
				syncFrame(a, tt)
				if !a.canAct() || a.identity() != "another" {
					t.Fatal("confirmed account did not regain its own actions")
				}
			}
			if a.prs.detail == nil || a.prs.detail == old {
				t.Fatal("refresh did not replace details")
			}
			current := a.prs.detail
			want := []string{"c1", "w1"}
			if mode != "loading" {
				finishLoad()
				framesUntil(t, tt, func() bool { return !current.fetching })
				a.excludeFinding(current, "e1", true)
				want = []string{"c1", "e1", "w1"}
				if mode == "same-edit" {
					a.excludeFinding(current, "c1", false)
					want = []string{"e1", "w1"}
				}
				if mode == "other-account" && a.identity() == old.account || mode == "other-draft" && current.draftID == old.draftID {
					t.Fatal("takeover target did not change")
				}
				if mode == "other-account" || mode == "other-draft" {
					want = []string{"e1", "w1"}
				}
			}
			release()
			settle(t, a, func() bool { return !a.isBusy("pr.action") })
			if a.prs.detail != current || len(old.drops()) != 0 {
				t.Errorf("late takeover invalidated fresh details or edited the old selection")
			}
			finishLoad()
			framesUntil(t, tt, func() bool { return a.prs.detail != nil && !a.prs.detail.fetching })
			if got := a.prs.detail.drops(); !slices.Equal(got, want) {
				t.Fatalf("current selection = %v, want %v", got, want)
			}
			a.prs.detail = nil
			syncFrame(a, tt)
			framesUntil(t, tt, func() bool { return a.prs.detail != nil && !a.prs.detail.fetching })
			if got := a.prs.detail.drops(); !slices.Equal(got, want) || f.called("post "+old.draftID) {
				t.Fatalf("selection after reload = %v, want %v without publishing", got, want)
			}
		})
	}
}

func TestDeliveryPreviousCommentCannotWithdrawAutoPost(t *testing.T) {
	f := deliveryFixture("previous")
	a, tt := deliveryWindow(t, f, 1180, 980, false)
	click(t, tt, a.T("severity.info")+"   1")
	tt.Advance(time.Second)
	if !tt.HasText(a.T("delivery.previous")) || tt.HasText(a.T("pr.include")) || len(a.prs.detail.drops()) > 0 ||
		a.prs.dialog.open || f.called("takeover draft-dorothy-7") {
		t.Fatalf("existing comment remained selectable: %v", tt.Texts())
	}
}

func TestDeliveryLocksEditsOnlyWhileUnsafe(t *testing.T) {
	for _, mode := range []string{"starting", "stale", "unavailable"} {
		t.Run(mode, func(t *testing.T) {
			f := deliveryFixture(mode)
			if mode == "starting" {
				f.status.Readiness = api.DaemonStarting
			}
			a, tt := deliveryWindow(t, f, 1180, 1040, false)
			if mode == "stale" {
				s := *a.snap
				s.PRsStale = true
				a.snap = &s
				syncFrame(a, tt)
			}
			click(t, tt, a.T("severity.critical")+"   1")
			tt.Advance(time.Second)
			if !tt.HasText(a.T("pr.include")) {
				t.Fatal("missing publication checkbox")
			}
			if mode == "unavailable" && (!tt.HasText(a.T("delivery.unavailable")) || tt.HasText(a.T("delivery.legacy"))) {
				t.Fatal("temporary refusal presented as an old service")
			}
			_ = tt.Click(a.T("pr.include"))
			tt.Frame()
			if a.prs.dialog.open || len(a.prs.detail.drops()) != 0 {
				t.Fatal("editing without valid publication metadata")
			}
			if mode == "unavailable" {
				return
			}
			s := *a.snap
			s.PRsStale = false
			s.Status.Readiness = api.DaemonReady
			a.snap = &s
			syncFrame(a, tt)
			click(t, tt, a.T("pr.include"))
			if a.prs.dialog.open || len(a.prs.detail.drops()) != 1 {
				t.Fatal("ordinary manual selection blocked after recovery")
			}
		})
	}
}

func TestDeliveryCompletedRecheckDoesNotShowHistoricalHold(t *testing.T) {
	f := deliveryFixture("deferred")
	f.drafts[0].PublishReason = engine.ReasonRecheckPending
	f.drafts[0].PublishRetryAt = time.Time{}
	a, tt := deliveryWindow(t, f, 1180, 850, false)
	if tt.HasText(a.T("delivery.reason.recheck_pending")) || !tt.HasText(a.T("delivery.resume")) || !tt.HasText(a.T("delivery.edit")) {
		t.Fatal(tt.Texts())
	}
}

func TestDeliveryHistoricalRechecksAndPartialReceipt(t *testing.T) {
	for _, old := range []string{"current", "old-workbench", "legacy"} {
		for _, mode := range []string{"history-pending", "history-partial"} {
			t.Run(old+"/"+mode, func(t *testing.T) {
				f := deliveryFixture(mode)
				f.status.Workbench = old != "legacy"
				f.oldMetadata = old == "old-workbench"
				a, tt := deliveryWindow(t, f, 1180, 760, false)
				a.openHistorical("older-review", a.prs.selected)
				framesUntil(t, tt, func() bool { return a.prs.dialog.open })
				if mode == "history-pending" {
					if !tt.HasText(a.Tf("delivery.pending", 2)) || !tt.HasText("without-row") ||
						!tt.HasText(a.T("delivery.recheck.pending")) || tt.HasText(a.T("delivery.recheck.failed")) {
						t.Fatal(tt.Texts())
					}
				} else if !tt.HasText(a.T("delivery.partial")) || !tt.HasText(a.Tf("delivery.localRechecks", 1)) ||
					!tt.HasText(a.Tf("delivery.originalVerdict", a.stage("approved"))) {
					t.Fatal(tt.Texts())
				}
			})
		}
	}
}

func TestDeliveryPartialDoesNotClaimFinalVerdict(t *testing.T) {
	a, tt := deliveryWindow(t, deliveryFixture("partial"), 1180, 860, false)
	if tt.HasText(a.Tf("delivery.publishedVerdict", a.stage("approved"))) || !tt.HasText(a.T("delivery.partialLabel")) ||
		!tt.HasText(a.T("delivery.partial")) || !tt.HasText(a.Tf("delivery.originalVerdict", a.stage("approved"))) ||
		!tt.HasText(a.Tf("delivery.localRechecks", 1)) {
		t.Fatal(tt.Texts())
	}
}

func TestDeliveryPartialNotificationAvoidsPlannedCount(t *testing.T) {
	var tracker notifyTracker
	tracker.observe(nil, nil)
	d := deliveryFixture("partial").drafts[:1]
	events := tracker.observe(nil, d)
	if len(events) != 1 {
		t.Fatal(events)
	}
	_, text, id := NotificationText("en", events[0])
	if text != trf("en", "notify.partial", "klarkxy/dorothy#7") || id != "posted:"+d[0].ID {
		t.Fatalf("partial announcement: %s %s", text, id)
	}
}

func TestDeliveryReconcileRevalidatesBeforeSending(t *testing.T) {
	f := deliveryFixture("reconcile")
	a, tt := deliveryWindow(t, f, 1180, 760, false)
	click(t, tt, a.T("pr.reconcile"))
	f.mu.Lock()
	f.auth.VerifiedLogin = "changed"
	f.mu.Unlock()
	click(t, tt, a.T("delivery.confirm.reconcile"))
	settle(t, a, func() bool { return !a.isBusy("pr.action") })
	if f.called("reconcile draft-dorothy-7 intent") || a.prs.receipts[a.prs.selected].err == nil {
		t.Fatal("changed identity passed reconciliation")
	}
}

func TestDeliveryPreviewDescribesTruncationAndReplies(t *testing.T) {
	a, tt := deliveryWindow(t, deliveryFixture("shortened"), 800, 560, false)
	click(t, tt, a.T("pr.publish"))
	framesUntil(t, tt, func() bool { return a.prs.dialog.open })
	if !tt.HasText(a.T("delivery.truncated")) || !tt.HasText(a.Tf("delivery.resolutions", 1)) {
		t.Fatal(tt.Texts())
	}
}
