package tray

import (
	"bytes"
	"context"
	"errors"
	"image/png"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestTerminalAttemptFirstSeenAfterBaselineNotifies(t *testing.T) {
	f := &fakeClient{status: api.Status{Language: "zh"}}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	readyAttempt := testAttempt("a9", "o/r", 7, state.OutcomeSucceeded)
	readyAttempt.DraftID = "d1"
	f.attempts = []engine.AttemptView{readyAttempt}
	f.drafts = []store.Draft{draft("d1")}
	events, err := m.Refresh(context.Background())
	if err != nil || len(events) != 1 {
		t.Fatalf("done events %#v %v", events, err)
	}
	if got, ok := events[0].(EventDraftReady); !ok || got.AttemptID != "a9" {
		t.Fatalf("event %#v", events[0])
	}

	m = NewModel(f)
	f.attempts = nil
	_, _ = m.Refresh(context.Background())
	f.attempts = []engine.AttemptView{testAttempt("a10", "o/r", 7, state.OutcomeFailed)}
	f.attempts[0].Error = "boom"
	events, _ = m.Refresh(context.Background())
	if len(events) != 1 {
		t.Fatalf("error events %#v", events)
	}
	if got, ok := events[0].(EventReviewError); !ok || got.AttemptID != "a10" {
		t.Fatalf("event %#v", events[0])
	}
}

func TestUniqueAttemptErrorsNotifyWithoutClearingDedupe(t *testing.T) {
	f := &fakeClient{status: api.Status{Language: "zh"}, attempts: []engine.AttemptView{testRunningAttempt("a1", "o/r", 7)}}
	m := NewModel(f)
	_, _ = m.Refresh(context.Background())
	f.attempts[0].Outcome = state.OutcomeFailed
	f.attempts[0].FinishedAt = time.Now()
	f.attempts[0].Error = "first"
	events, _ := m.Refresh(context.Background())
	if len(events) != 1 {
		t.Fatalf("first error %#v", events)
	}
	f.attempts = []engine.AttemptView{testRunningAttempt("a2", "o/r", 7)}
	_, _ = m.Refresh(context.Background())
	f.attempts[0].Outcome = state.OutcomeFailed
	f.attempts[0].FinishedAt = time.Now()
	f.attempts[0].Error = "second"
	events, _ = m.Refresh(context.Background())
	if len(events) != 1 {
		t.Fatalf("second error %#v", events)
	}
	if got := events[0].(EventReviewError).Error; got != "second" {
		t.Fatalf("second error event %#v", events[0])
	}
}

func TestActionErrorSurvivesRefreshAndConfirmStaysOpen(t *testing.T) {
	d := draft("d1")
	f := &fakeClient{status: api.Status{Language: "zh"}, drafts: []store.Draft{d}, postErr: errors.New("stale")}
	m := NewModel(f)
	if err := m.PreparePublish(context.Background(), "d1"); err != nil {
		t.Fatal(err)
	}
	if err := m.ConfirmPublish(context.Background(), m.publishState()); err == nil {
		t.Fatal("expected post error")
	}
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m.ActionError() == nil || m.ActionError().Error() != "stale" {
		t.Fatalf("action error %v", m.ActionError())
	}
	if confirm := m.publishState(); confirm == nil || confirm.draftID != "d1" {
		t.Fatalf("confirm state %+v", confirm)
	}
	f.postErr = nil
	if err := m.ConfirmPublish(context.Background(), m.publishState()); err != nil {
		t.Fatal(err)
	}
	if m.ActionError() != nil {
		t.Fatalf("action error not cleared %v", m.ActionError())
	}
}

func TestOldErrorOutOfScopeAndQueuedBadge(t *testing.T) {
	oldAttempt := testAttempt("a1", "old/repo", 1, state.OutcomeFailed)
	oldAttempt.FinishedAt = time.Now().Add(-8 * 24 * time.Hour)
	view := testPRView("old/repo", 1)
	view.Tracked = false
	view.State = "closed"
	view.Last = &oldAttempt
	f := &fakeClient{status: api.Status{Language: "zh"}, prs: []engine.PRView{view}, attempts: []engine.AttemptView{oldAttempt}}
	m := NewModel(f)
	_, _ = m.Refresh(context.Background())
	if len(m.Groups()) != 0 || m.TrayState() == StateError {
		t.Fatalf("old error groups %#v state %v", m.Groups(), m.TrayState())
	}

	queued := testPRView("o/r", 7)
	queued.Request = &state.Request{Via: "tray"}
	queued.Action = policy.ActionWait
	queued.Reason = policy.ReasonManualRequest
	f = &fakeClient{status: api.Status{Language: "zh"}, prs: []engine.PRView{queued}}
	m = NewModel(f)
	_, _ = m.Refresh(context.Background())
	if m.TrayState() != StateBusy {
		t.Fatalf("queued state %v", m.TrayState())
	}
	groups := m.Groups()
	if len(groups) != 1 || groups[0].Items[0].Badge != BadgeQueued {
		t.Fatalf("queued groups %#v", groups)
	}
	if tip := m.Tooltip(); !bytes.Contains([]byte(tip), []byte("1 排队中")) {
		t.Fatalf("tooltip %q", tip)
	}
}

func TestIconLightDarkHatSameDot(t *testing.T) {
	light, err := png.Decode(bytes.NewReader(StatusIcon(StateError, false)))
	if err != nil {
		t.Fatal(err)
	}
	dark, err := png.Decode(bytes.NewReader(StatusIcon(StateError, true)))
	if err != nil {
		t.Fatal(err)
	}
	lr, lg, lb, _ := light.At(15, 10).RGBA()
	dr, dg, db, _ := dark.At(15, 10).RGBA()
	if lr == dr && lg == dg && lb == db {
		t.Fatal("hat color does not follow dark mode")
	}
	lr, lg, lb, _ = light.At(25, 25).RGBA()
	dr, dg, db, _ = dark.At(25, 25).RGBA()
	if lr != dr || lg != dg || lb != db {
		t.Fatal("status dot color changed")
	}
}

func TestPostWarningsBoundToPRAndClearedByNewPreview(t *testing.T) {
	f := &fakeClient{status: api.Status{Language: "zh"}, drafts: []store.Draft{draft("d1"), draft("d2")}}
	m := NewModel(f)
	if err := m.PreparePublish(context.Background(), "d1"); err != nil {
		t.Fatal(err)
	}
	if err := m.ConfirmPublish(context.Background(), m.publishState()); err != nil {
		t.Fatal(err)
	}
	if got := m.WarningsForPR("o/r", 7); len(got) != 1 || got[0] != "warn" {
		t.Fatalf("warnings %#v", got)
	}
	if got := m.WarningsForPR("o/r", 8); len(got) != 0 {
		t.Fatalf("wrong PR warnings %#v", got)
	}
	if err := m.PreparePublish(context.Background(), "d2"); err != nil {
		t.Fatal(err)
	}
	if got := m.WarningsForPR("o/r", 7); len(got) != 0 {
		t.Fatalf("warnings not cleared %#v", got)
	}
}

func TestExternalPostingLeaseHidesReconciliationUntilExpired(t *testing.T) {
	ctx := context.Background()
	d := draft("external-post")
	d.Posting = true
	d.PublishIntent = &store.PublishIntent{ID: "intent"}
	f := &fakeClient{drafts: []store.Draft{d}}
	m := NewModel(f)
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if item := m.Groups()[0].Items[0]; item.Badge != BadgeRunning || item.hasDraftWork() || m.TrayState() != StateBusy {
		t.Fatalf("live external lease presented as actionable: %#v", item)
	}
	if err := m.preparePublish(ctx, d.ID, d.PublishIntent.ID); !errors.Is(err, store.ErrDraftBusy) {
		t.Fatalf("stale reconcile button should refuse preview: %v", err)
	}
	f.drafts[0].Posting = false
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if item := m.Groups()[0].Items[0]; item.Badge != BadgePending || len(item.PendingDrafts) != 1 {
		t.Fatalf("expired external lease hides reconciliation: %#v", item)
	}
}

func TestPublishingDraftHidesNewerSameHeadDraft(t *testing.T) {
	ctx := context.Background()
	posting, newer := draft("posting"), draft("newer")
	posting.HeadSHA, newer.HeadSHA = "same-head", "SAME-HEAD"
	posting.Posting = true
	posting.PublishIntent = &store.PublishIntent{ID: "intent"}
	newer.CreatedAt = posting.CreatedAt.Add(time.Minute)
	f := &fakeClient{drafts: []store.Draft{posting, newer}}
	m := NewModel(f)
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if item := m.Groups()[0].Items[0]; item.Badge != BadgeRunning || item.hasDraftWork() {
		t.Fatalf("same-head draft offered while publication is running: %#v", item)
	}
	f.drafts[0].Posting = false
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if item := m.Groups()[0].Items[0]; item.Badge != BadgePending || item.HasDraft || len(item.PendingDrafts) != 1 {
		t.Fatalf("expected only the pending draft after lease expiry: %#v", item)
	}
}

func TestOldDraftCannotRerunWhileCurrentHeadHasPublishWork(t *testing.T) {
	old, current := draft("old"), draft("current")
	old.HeadSHA, current.HeadSHA = "aaa", "bbb"
	item := PRItem{HeadSHA: current.HeadSHA, HasDraft: true, Summary: store.SummarizeDraft(old, false), PendingDrafts: []store.DraftSummary{store.SummarizeDraft(current, false)}}
	if item.canRerunDraft() {
		t.Fatal("old draft can rerun a head pending reconciliation")
	}
	item.PendingDrafts, item.publishingDrafts = nil, []store.DraftSummary{store.SummarizeDraft(current, true)}
	if item.canRerunDraft() {
		t.Fatal("old draft can rerun a head with an active publish")
	}
	item.publishingDrafts = nil
	if !item.canRerunDraft() {
		t.Fatal("old draft cannot rerun after publication completes")
	}
	item.Summary = store.SummarizeDraft(current, false)
	if !item.canRerunDraft() {
		t.Fatal("current draft lost its existing rerun action")
	}
}

func TestPublishErrorKeepsReceiptAndWarningsForThePR(t *testing.T) {
	ctx := context.Background()
	for _, reconcile := range []bool{false, true} {
		d := draft("d1")
		if reconcile {
			d.PublishIntent = &store.PublishIntent{ID: "intent"}
		}
		receipt := runner.PostResult{ReviewID: 123, HTMLURL: "https://example.test/review/123", Warnings: []string{"comment readback failed"}}
		wantErr := errors.New("needs reconciliation")
		f := &fakeClient{drafts: []store.Draft{d}, postErr: wantErr, postResult: &receipt}
		m := NewModel(f)
		if err := m.PreparePublish(ctx, d.ID); err != nil {
			t.Fatal(err)
		}
		if err := m.ConfirmPublish(ctx, m.publishState()); !errors.Is(err, wantErr) || !errors.Is(m.ActionError(), wantErr) {
			t.Fatalf("publish error: %v (action error %v)", err, m.ActionError())
		}
		got := m.publishFeedbackForDraft(store.SummarizeDraft(d, false))
		if got.ReviewID != receipt.ReviewID || got.HTMLURL != receipt.HTMLURL || len(got.Warnings) != 1 || got.Warnings[0] != receipt.Warnings[0] {
			t.Fatalf("missing receipt on reconcile=%v: %#v", reconcile, got)
		}
		if _, got := m.recentPublishFeedback("o/r", d.Number+1); got.ReviewID != 0 || len(got.Warnings) != 0 {
			t.Fatalf("receipt leaked to another PR: %#v", got)
		}
		generation := m.publishState()
		if id, url := m.publishDialogReceipt(generation); id != receipt.ReviewID || url != receipt.HTMLURL {
			t.Fatalf("failed publish dialog receipt: %d %q", id, url)
		}
		m.CancelPublish()
		f.drafts[0].PublishIntent = &store.PublishIntent{ID: "intent"}
		if err := m.PreparePublish(ctx, d.ID); err != nil {
			t.Fatal(err)
		}
		m.CancelPublish()
		if got := m.publishFeedbackForDraft(store.SummarizeDraft(d, false)); got.ReviewID != receipt.ReviewID || got.HTMLURL != receipt.HTMLURL {
			t.Fatalf("reopening preview dropped the receipt: %#v", got)
		}
	}
}

func TestPendingDraftReceiptIsVisibleAfterTrayRestart(t *testing.T) {
	ctx := context.Background()
	d := draft("receipt")
	d.Status = store.DraftPosted
	d.PublishIntent = &store.PublishIntent{ID: "intent"}
	d.Posted = &store.PostRecord{ReviewID: 123, HTMLURL: "https://example.test/review/123"}
	m := NewModel(&fakeClient{drafts: []store.Draft{d}})
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got := m.publishFeedbackForDraft(m.Groups()[0].Items[0].PendingDrafts[0]); got.ReviewID != d.Posted.ReviewID || got.HTMLURL != d.Posted.HTMLURL {
		t.Fatalf("saved receipt missing from details: %#v", got)
	}
	if err := m.PreparePublish(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	generation := m.publishState()
	if id, url := m.publishDialogReceipt(generation); id != d.Posted.ReviewID || url != d.Posted.HTMLURL {
		t.Fatalf("saved receipt missing from preview: %d %q", id, url)
	}
}

func TestPendingDraftFeedbackDoesNotMixReceiptsAndWarnings(t *testing.T) {
	ctx := context.Background()
	a, b, c := draft("a"), draft("b"), draft("c")
	for _, d := range []*store.Draft{&a, &b, &c} {
		d.HeadSHA = d.ID
		d.PublishIntent = &store.PublishIntent{ID: d.ID}
	}
	b.Status, c.Status = store.DraftPosted, store.DraftPosted
	b.Posted = &store.PostRecord{ReviewID: 111, HTMLURL: "https://example.test/review/111"}
	c.Posted = &store.PostRecord{ReviewID: 222, HTMLURL: "https://example.test/review/222"}
	f := &fakeClient{drafts: []store.Draft{a, b, c}, postResult: &runner.PostResult{Warnings: []string{"no matching review"}}}
	m := NewModel(f)
	if err := m.PreparePublish(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.ConfirmPublish(ctx, m.publishState()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	pending := m.Groups()[0].Items[0].PendingDrafts
	if len(pending) != 3 {
		t.Fatalf("pending drafts: %#v", pending)
	}
	for _, d := range pending {
		got := m.publishFeedbackForDraft(d)
		if d.ID == a.ID {
			if got.ReviewID != 0 || got.HTMLURL != "" || len(got.Warnings) != 1 {
				t.Fatalf("receipt from another draft mixed with warning: %#v", got)
			}
		} else if d.PostedReviewID == 0 || got.ReviewID != d.PostedReviewID || got.HTMLURL != d.PostedHTMLURL || len(got.Warnings) != 0 {
			t.Fatalf("incorrect feedback for draft %s: %#v", d.ID, got)
		}
	}
}
