package tray

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

type deliveryClient struct {
	*fakeClient
	takeoverErr error
	digest      string
	shortened   bool
	oldMetadata bool
	sent        []string
}

func (f *deliveryClient) TakeOverDraft(ctx context.Context, id, head, login string) error {
	if err := f.fakeClient.TakeOverDraft(ctx, id, head, login); err != nil {
		return err
	}
	if f.takeoverErr != nil {
		return f.takeoverErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := &f.drafts[0]
	if id != s.ID || head != s.HeadSHA || login != f.auth.VerifiedLogin {
		return errors.New("wrong transfer target")
	}
	s.PublishStatus, s.PublishReason, s.CanTakeOver = "skipped", engine.ReasonManualTakeover, false
	return nil
}

func (f *deliveryClient) DraftReview(ctx context.Context, id string, drops []string) (api.DraftReview, error) {
	p, err := f.fakeClient.DraftReview(ctx, id, drops)
	p.Digest = f.digest
	f.mu.Lock()
	d := f.full[id]
	f.mu.Unlock()
	p.Rechecks = d.ReviewRechecks()
	p.Incomplete = coverageIncomplete(d)
	p.PendingRechecks = len(d.PendingRechecks)
	if !f.oldMetadata {
		p.PendingRecheckIDs = append([]string{}, d.PendingRechecks...)
	}
	if f.shortened {
		p.BodyTruncated = true
		p.ResolutionReplies = 1
	}
	if d.Posted != nil && d.Posted.Partial {
		p.Partial, p.PlannedVerdict = true, d.Posted.Verdict
	}
	return p, err
}

func (f *deliveryClient) PostDraftConfirmed(ctx context.Context, id string, drops []string, login, head, digest string) (runner.PostResult, error) {
	f.sent = slices.Clone(drops)
	return f.fakeClient.PostDraftConfirmed(ctx, id, drops, login, head, digest)
}

func (f *deliveryClient) ReconcileDraftAs(_ context.Context, id, intent, login string) (runner.PostResult, error) {
	if login != f.auth.VerifiedLogin {
		return runner.PostResult{}, errors.New("wrong account")
	}
	f.record("reconcile " + id + " " + intent)
	return runner.PostResult{ReviewID: 42, Reconciled: true}, nil
}

func deliveryFixture(mode string) *deliveryClient {
	f := &deliveryClient{fakeClient: sampleClient(), digest: "review-v1"}
	s := &f.drafts[0]
	d := f.full[s.ID]
	switch mode {
	case "deferred", "legacy", "takeover", "unavailable", "previous":
		s.PublishStatus, s.PublishReason, s.Trigger = engine.PublicationDeferred, "github_read_rate_limit", "watch"
		s.CanTakeOver = mode != "legacy"
		s.TakeoverSupported = mode != "legacy"
		s.PublishRetryAt = time.Date(2026, 12, 27, 16, 30, 0, 0, time.Local)
		switch mode {
		case "legacy":
			f.digest = ""
		case "unavailable":
			s.CanTakeOver = false
		case "previous":
			d.Findings = []finding.Finding{{ID: "old", Kind: finding.KindBug, Severity: finding.SeverityInfo, Path: "pkg/store.go", StartLine: 61, Title: "重复发送通知"}}
			d.PreviouslyPosted = []string{"old"}
			d.RetryDrops = []string{"old"}
		}
	case "reconcile":
		d.HeadSHA = "bb22ee33"
		d.PublishIntent = &store.PublishIntent{ID: "intent", Verdict: "changes_requested"}
		s.HeadSHA, s.PublishIntentID, s.HasPublishIntent = d.HeadSHA, "intent", true
	case "shortened":
		f.shortened = true
	case "partial":
		d.Status = store.DraftPosted
		d.Posted = &store.PostRecord{ReviewID: 23, Partial: true, Verdict: "approved"}
		d.Rechecks = []finding.Recheck{{ID: "fixed", Title: "重复发送通知", Status: finding.RecheckResolved}}
		*s = store.SummarizeDraft(d, false)
	case "history", "history-pending", "history-partial":
		old := store.Draft{ID: "older-review", Owner: s.Owner, Repo: s.Repo, Number: s.Number, HeadSHA: "bb22ee33", Status: store.DraftPosted,
			Rechecks: []finding.Recheck{{ID: "previous", Status: finding.RecheckResolved, Title: "superseded status"}},
			Posted: &store.PostRecord{ReviewID: 23, Rechecks: []finding.Recheck{
				{ID: "previous", Title: "并发写入时丢失更新", Status: finding.RecheckOpen, Path: "pkg/store.go", StartLine: 61},
				{ID: "other", Title: "未能完成超时复核", Status: finding.RecheckUnclear, ExecutionFailed: true},
			}},
		}
		if mode == "history-pending" {
			old.Posted, old.Status = nil, store.DraftOpen
			old.PendingRechecks = []string{"waiting", "without-row"}
			old.Rechecks = []finding.Recheck{{ID: "waiting", Title: "等待重新检查的意见", ExecutionFailed: true}}
		} else if mode == "history-partial" {
			old.Posted.Partial = true
			old.Posted.Verdict = "approved"
			old.Posted.Rechecks = nil
		}
		f.full[old.ID] = old
	case "coverage", "preview", "pending":
		d.Findings = nil
		d.Assessment = nil
		d.IncompleteDirections = []string{"storage"}
		d.Excluded = []store.DraftExcluded{{Path: "pkg/index.go", Reason: diff.ExclusionAgentFailed}, {Path: "pkg/slow.go", Reason: diff.ExclusionTimedOut}}
		d.Coverage = &store.CoverageSummary{Status: store.CoveragePartial, SelectedFiles: 8, CompletedFiles: 5, ReusedFiles: 1, FailedFiles: 2, SelectedDirections: 3, CompletedDirections: 2}
		d.Rechecks = []finding.Recheck{
			{ID: "old1", Title: "并发写入时丢失更新", Path: "pkg/store.go", StartLine: 61, Kind: finding.KindBug, Severity: finding.SeverityError, Status: finding.RecheckOpen, Note: "仍需在写入前检查版本。"},
			{ID: "old2", Title: "重复发送通知", Status: finding.RecheckResolved},
		}
		if mode == "pending" {
			d.PendingRechecks = []string{"old1"}
		}
		*s = store.SummarizeDraft(d, false)
	case "local":
		d.Assessment = nil
		d.Findings = []finding.Finding{{ID: "local", Kind: finding.KindInvestigate, Severity: finding.SeverityInfo, Path: "pkg/io.go", StartLine: 82, Title: "确认部署环境是否启用缓存"}}
		d.RetryDrops = []string{"local"}
		*s = store.SummarizeDraft(d, false)
	}
	f.full[d.ID] = d
	return f
}

func deliveryWindowScoped(t *testing.T, f Client, w, h int, dark bool) (*App, *ui.Tester, func()) {
	t.Helper()
	a := NewApp(f)
	a.SetWindowVisible(true)
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.drain()
	a.openPR("klarkxy/dorothy", 7)
	tt, done := newScopedTester(t, a.View, float32(w), float32(h), ui.TesterOptions{Dark: dark})
	framesUntil(t, tt, func() bool { return a.prs.detail != nil && !a.prs.detail.loading && !a.prs.detail.fetching })
	settleFrames(tt)
	return a, tt, done
}

func deliveryWindow(t *testing.T, f Client, w, h int, dark bool) (*App, *ui.Tester) {
	t.Helper()
	a, tt, _ := deliveryWindowScoped(t, f, w, h, dark)
	return a, tt
}

func TestDeferredSelectionRequiresSuccessfulTransfer(t *testing.T) {
	for _, mode := range []string{"cancel", "conflict", "success"} {
		t.Run(mode, func(t *testing.T) {
			f := deliveryFixture("deferred")
			if mode == "conflict" {
				f.takeoverErr = errors.New("already posting")
			}
			a, tt := deliveryWindow(t, f, 1180, 980, false)
			if !tt.HasText(a.T("delivery.deferred")) || !strings.Contains(strings.Join(tt.Texts(), " "), "16:30:00") {
				t.Fatal(tt.Texts())
			}
			click(t, tt, a.T("severity.critical")+"   1")
			tt.Advance(time.Second)
			click(t, tt, a.T("pr.include"))
			if !a.prs.dialog.open || a.prs.dialog.action != "takeover" || len(a.prs.detail.drops()) != 0 || f.called("takeover draft-dorothy-7") {
				t.Fatal("edit committed before withdrawal was confirmed")
			}
			if mode == "cancel" {
				click(t, tt, a.T("common.cancel"))
				if len(a.prs.detail.drops()) != 0 || f.called("takeover draft-dorothy-7") {
					t.Fatal("cancel mutated the draft")
				}
				return
			}
			click(t, tt, a.T("delivery.confirm.takeover"))
			settle(t, a, func() bool { return !a.isBusy("pr.action") })
			if !f.called("takeover draft-dorothy-7") || f.called("post draft-dorothy-7") {
				t.Fatalf("transfer must not publish, calls=%v dialog=%+v", f.calls, a.prs.dialog)
			}
			if _, err := a.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			tt.Frame()
			framesUntil(t, tt, func() bool { return a.prs.detail != nil && !a.prs.detail.fetching })
			if mode == "conflict" {
				if len(a.prs.detail.drops()) != 0 {
					t.Fatal("lost transfer left an apparent exclusion")
				}
				return
			}
			if !slices.Equal(a.prs.detail.drops(), []string{"c1"}) {
				t.Fatalf("lost first selection: %v", a.prs.detail.drops())
			}
			click(t, tt, a.T("pr.publish"))
			framesUntil(t, tt, func() bool { return a.prs.dialog.open })
			click(t, tt, a.T("delivery.confirm.publish"))
			settle(t, a, func() bool { return !a.isBusy("pr.action") })
			if !f.called("confirmed review-v1") || !slices.Equal(f.sent, []string{"c1"}) {
				t.Fatalf("wrong confirmation or selection: %v", f.sent)
			}
		})
	}
}

func TestDeferredAllowsImmediateManualPostAndLegacyFallback(t *testing.T) {
	for _, mode := range []string{"deferred", "legacy"} {
		f := deliveryFixture(mode)
		a, tt := deliveryWindow(t, f, 1180, 800, false)
		if mode == "legacy" && !tt.HasText(a.T("delivery.legacy")) {
			t.Fatal(tt.Texts())
		}
		click(t, tt, a.T("pr.publish"))
		framesUntil(t, tt, func() bool { return a.prs.dialog.open })
		a.executeReview(a.prs.dialog)
		settle(t, a, func() bool { return !a.isBusy("pr.action") })
		if !f.called("post draft-dorothy-7") || f.called("takeover draft-dorothy-7") || f.called("confirmed review-v1") != (mode == "deferred") {
			t.Fatalf("invalid %s path", mode)
		}
	}
}

func TestDeliveryPendingRechecksRefreshSameDraft(t *testing.T) {
	f := deliveryFixture("pending")
	a, tt := deliveryWindow(t, f, 1180, 920, false)
	it, _ := a.selectedPR()
	if a.prs.detail.readyToPost(it) || !tt.HasText(a.Tf("delivery.pending", 1)) || tt.HasText(a.T("pr.clear")) {
		t.Fatal(tt.Texts())
	}
	f.mu.Lock()
	d := f.full[it.Draft.ID]
	d.PendingRechecks = nil
	d.Rechecks[0].Note = "Updated recheck"
	f.full[d.ID] = d
	f.drafts[0] = store.SummarizeDraft(d, false)
	f.mu.Unlock()
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	framesUntil(t, tt, func() bool { return tt.HasText("Updated recheck") })
	it, _ = a.selectedPR()
	if !a.prs.detail.readyToPost(it) || tt.HasText(a.T("pr.clear")) {
		t.Fatal("a completed recheck must allow explicit manual publication")
	}
	for _, want := range []string{a.Tf("delivery.timeoutFiles", "pkg/slow.go"), a.Tf("delivery.failedFiles", "pkg/index.go"), a.Tf("delivery.coverage", 6, 8, 2, 3), a.T("delivery.recheck.open"), a.T("delivery.recheck.resolved")} {
		if !tt.HasText(want) {
			t.Fatalf("missing %q in %q", want, tt.Texts())
		}
	}
	click(t, tt, a.T("pr.publish"))
	framesUntil(t, tt, func() bool { return a.prs.dialog.open })
	if !tt.HasText(a.T("delivery.confirmPartial")) {
		t.Fatal(tt.Texts())
	}
}

func TestLocalFindingHasNoPublicationChoice(t *testing.T) {
	f := deliveryFixture("local")
	a, tt := deliveryWindow(t, f, 1180, 760, false)
	click(t, tt, a.T("severity.info")+"   1")
	tt.Advance(time.Second)
	if !tt.HasText(a.T("delivery.local")) || tt.HasText(a.T("pr.include")) || len(a.prs.detail.drops()) != 0 {
		t.Fatal(tt.Texts())
	}
}

func TestReconciliationStaysWithOriginalHead(t *testing.T) {
	f := deliveryFixture("reconcile")
	a, tt := deliveryWindow(t, f, 1180, 760, false)
	click(t, tt, a.T("pr.reconcile"))
	q := a.prs.dialog
	if !tt.HasText(a.T("pr.ask.reconcile")) || !tt.HasText(a.Tf("delivery.otherHead", "aaa111")) || q.draftHead != "bb22ee33" {
		t.Fatal(tt.Texts())
	}
	it, _ := a.selectedPR()
	if !a.reviewValid(q) {
		t.Fatal("new head must not block checking the old receipt")
	}
	original := it.Draft.HeadSHA
	it.Draft.HeadSHA = "different"
	if a.reviewValid(q) {
		t.Fatal("retargeted draft accepted")
	}
	it.Draft.HeadSHA = original
	click(t, tt, a.T("delivery.confirm.reconcile"))
	settle(t, a, func() bool { return !a.isBusy("pr.action") })
	r := a.prs.receipts[it.Key]
	if !f.called("reconcile draft-dorothy-7 intent") || r.result.ReviewID != 42 || !r.matches(it, a.identity()) || r.head != original {
		t.Fatalf("wrong receipt %+v", r)
	}
	it.Draft = nil
	if r.matches(it, a.identity()) {
		t.Fatal("old receipt attached to new revision")
	}
}

func TestDeferredTimeMatchesExactDraft(t *testing.T) {
	at := time.Date(2026, 12, 27, 16, 30, 0, 0, time.Local)
	it := PRItem{Draft: &store.DraftSummary{ID: "d", HeadSHA: "h", PublishStatus: "deferred", PublishReason: "paused"}}
	it.View.Last = &engine.AttemptView{DraftID: "other", Head: "h", Publish: &state.Publication{Status: "deferred", Reason: "paused", RetryAt: at}}
	if !draftPublication(it, nil).RetryAt.IsZero() {
		t.Fatal("different draft supplied retry time")
	}
	it.View.Last.DraftID = "d"
	if !draftPublication(it, nil).RetryAt.Equal(at) {
		t.Fatal("legacy retry time lost")
	}
}

func TestDeliveryHistoryShowsPinnedDecisions(t *testing.T) {
	for _, workbench := range []bool{true, false} {
		f := deliveryFixture("history")
		f.status.Workbench = workbench
		a, tt := deliveryWindow(t, f, 1180, 760, false)
		a.openHistorical("older-review", a.prs.selected)
		framesUntil(t, tt, func() bool { return a.prs.dialog.open })
		if !tt.HasText(a.T("delivery.recheck.open")) || !tt.HasText(a.T("delivery.recheck.failed")) || tt.HasText("superseded status") || a.prs.dialog.head != "bb22ee33" {
			t.Fatalf("workbench=%t, historical decision lost: %q", workbench, tt.Texts())
		}
	}
}

func TestDeliveryPreviewInvalidatedByPendingRecheck(t *testing.T) {
	f := deliveryFixture("coverage")
	a, _ := deliveryWindow(t, f, 1180, 760, false)
	it, _ := a.selectedPR()
	a.previewPublication(it, a.prs.detail)
	settle(t, a, func() bool { return !a.isBusy("pr.preview") })
	q := a.prs.dialog
	if !a.reviewValid(q) {
		t.Fatal("valid partial review rejected")
	}
	q.preview.PendingRechecks = 1
	if a.reviewValid(q) {
		t.Fatal("pending recheck passed confirmation")
	}
	q.preview.PendingRechecks = 0
	q.detail.dropped["changed"] = true
	if a.reviewValid(q) {
		t.Fatal("selection changed after preview")
	}
}

func TestWorkbenchShotsDelivery(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir == "" {
		t.Skip("set MARGO_WORKBENCH_SHOTS to render delivery states")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"deferred", "legacy", "coverage", "pending", "reconcile", "takeover", "local", "preview", "history", "partial", "history-pending", "history-partial", "unavailable", "previous", "shortened"} {
		for _, dark := range []bool{false, true} {
			width, height := 1180, 760
			if mode == "deferred" || mode == "reconcile" || mode == "preview" || mode == "legacy" || mode == "shortened" || mode == "partial" {
				width, height = 800, 560
			}
			a, tt, done := deliveryWindowScoped(t, deliveryFixture(mode), width, height, dark)
			switch mode {
			case "history", "history-pending", "history-partial":
				a.openHistorical("older-review", a.prs.selected)
				framesUntil(t, tt, func() bool { return a.prs.dialog.open })
			case "local", "previous":
				click(t, tt, a.T("severity.info")+"   1")
			case "reconcile", "takeover":
				click(t, tt, a.T("pr."+mode))
			case "preview", "shortened":
				click(t, tt, a.T("pr.publish"))
				framesUntil(t, tt, func() bool { return a.prs.dialog.open })
			}
			tt.Advance(time.Second)
			name := "delivery-" + mode
			if dark {
				name += "-dark"
			}
			writePNG(t, filepath.Join(dir, name+".png"), tt)
			done()
		}
	}
}
