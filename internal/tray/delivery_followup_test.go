package tray

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
)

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
				tt.Frame()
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
			tt.Frame()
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
