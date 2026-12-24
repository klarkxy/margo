package tray

import (
	"context"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestRunsAuditWideFilterKeepsExactSelection(t *testing.T) {
	failed := errorPRView("o/r", 7, "audit-failed")
	failed.Title = "Failed PR"
	failed.Current = &engine.RunStatus{State: "failed", Latest: failed.Last}
	other := testPRView("o/r", 8)
	other.Title = "Waiting PR"
	other.Current = &engine.RunStatus{State: "candidate"}
	m := jobsModel(t, &fakeClient{prs: []engine.PRView{failed, other}})
	v := ui.NewTester(m.View, 1180, 760)
	click := func(label string) {
		t.Helper()
		if err := v.Click(label); err != nil {
			t.Fatal(err)
		}
		v.Frame()
	}
	click(failed.Title)
	if !v.HasText(m.Text("jobRuntime")) {
		t.Fatalf("failed run not open: %q", v.Texts())
	}
	click(m.Text("qWaiting"))
	if v.HasText(m.Text("jobRuntime")) || v.HasText(m.Text("jobPROverview")) || !v.HasText(m.Text("auditQueueSelectRun")) {
		t.Fatalf("filter showed wrong detail: %q", v.Texts())
	}
	if repo, n := m.Selection(); repo != "o/r" || n != 7 {
		t.Fatalf("implicit selection changed to %s#%d", repo, n)
	}
	click(other.Title)
	if !v.HasText(m.Text("jobPROverview")) {
		t.Fatalf("clicked PR overview missing: %q", v.Texts())
	}
	click(m.Text("filterError"))
	if v.HasText(m.Text("jobPROverview")) || v.HasText(m.Text("jobRuntime")) {
		t.Fatalf("filtered PR detail stayed open: %q", v.Texts())
	}
	if repo, n := m.Selection(); repo != "o/r" || n != 8 {
		t.Fatalf("implicit selection changed to %s#%d", repo, n)
	}
}

type auditCanonicalReviewClient struct{ *fakeClient }

func (c auditCanonicalReviewClient) RequestReview(ctx context.Context, ref string, params state.ReviewParams, via string) (state.PRKey, string, error) {
	_, id, err := c.fakeClient.RequestReview(ctx, ref, params, via)
	return state.NewPRKey("new", "project", 42), id, err
}

func TestRunsAuditManualReceiptOpensAcceptedPRFromLive(t *testing.T) {
	for _, width := range []int{480, 1180} {
		m := NewModel(auditCanonicalReviewClient{&fakeClient{status: api.Status{Language: "en"}, prs: []engine.PRView{testPRView("o/r", 7)}}})
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.runsTab, m.queueFilter = runsLive, queueFilterFailed
		m.setManualReviewOpen(true)
		m.enqueuePR = "o/r#7"
		if err := m.prepareManualEnqueue()(t.Context()); err != nil {
			t.Fatal(err)
		}
		v := ui.NewTester(m.View, width, 760)
		v.Frame()
		if m.enqueueSuccess != "new/project#42" {
			t.Fatalf("receipt = %q; texts %q", m.enqueueSuccess, v.Texts())
		}
		if err := v.Click(m.Text("auditOpenAcceptedPR")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		repo, n := m.Selection()
		if repo != "new/project" || n != 42 || m.runsTab != runsQueue || m.queueFilter != queueFilterAll || !m.compactDetail || m.enqueueAdvOpen || !v.HasText("new/project#42") {
			t.Fatalf("accepted PR not opened at width %d: %s#%d, tab %d, filter %d, %q", width, repo, n, m.runsTab, m.queueFilter, v.Texts())
		}
	}
}

func TestRunsAuditPublicationStaysWithExactDraft(t *testing.T) {
	old := testAttempt("old-audit", "o/r", 7, state.OutcomeSucceeded)
	current := testAttempt("current-audit", "o/r", 7, state.OutcomeSucceeded)
	old.DraftID, current.DraftID = "old-draft", "current-draft"
	old.Publish = &state.Publication{Status: "failed"}
	pr := testPRView("o/r", 7)
	pr.Last = &current
	pr.Publishing = true
	pr.Current = &engine.RunStatus{State: "publish", Latest: &current}
	groups := []RepoGroup{{Repo: "o/r", Items: []PRItem{{Repo: "o/r", Number: 7, HasDraft: true, Summary: store.DraftSummary{ID: current.DraftID}, View: pr}}}}
	m := jobsModel(t, &fakeClient{})
	selected := old
	v := ui.NewTester(func(c *ui.Context) { m.jobDetail(c, selected, []engine.PRView{pr}, groups, nil) }, 1180, 760)
	hasAction := func(key string) bool {
		_, ok := v.AccessByRole(ui.RoleButton, m.Text(key))
		return ok
	}
	if v.HasText(m.Text("publishingDraft")) || hasAction("reconcileDraft") || hasAction("draftPreviewPublish") {
		t.Fatalf("historical draft inherited current actions: %q", v.Texts())
	}
	selected = current
	v.Frame()
	if !v.HasText(m.Text("publishingDraft")) || hasAction("reconcileDraft") || hasAction("draftPreviewPublish") {
		t.Fatalf("in-flight publication not displayed safely: %q", v.Texts())
	}
	pr.Publishing = false
	v.Frame()
	if v.HasText(m.Text("publishingDraft")) || hasAction("draftPreviewPublish") || hasAction("reconcileDraft") {
		t.Fatalf("read-only run detail must not expose publish actions: %q", v.Texts())
	}
	groups[0].Items[0].Summary.ID = "another-draft"
	v.Frame()
	if hasAction("draftPreviewPublish") || hasAction("reconcileDraft") {
		t.Fatalf("publication action appeared for wrong draft: %q", v.Texts())
	}
}

func TestRunsAuditRetrySettingsUseSameFailureFence(t *testing.T) {
	pr := errorPRView("o/r", 7, "audit-retry")
	pr.Last.Params = &state.ReviewParams{Effort: "high", Fresh: true}
	f := &fakeClient{prs: []engine.PRView{pr}}
	m := NewModel(f)
	if err := m.Retry(t.Context(), "o/r", 7, pr.Last.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.retryFailedReview(t.Context(), "o/r", 7, pr.Last.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := m.retryFailedReview(t.Context(), "o/r", 7, "stale-id", true); err == nil {
		t.Fatal("stale current-settings retry succeeded")
	}
	if got := f.reviewRequests; len(got) != 2 || got[0].params != (state.ReviewParams{Effort: "high"}) || got[1].params != (state.ReviewParams{}) {
		t.Fatalf("retry requests = %+v", got)
	}
}
