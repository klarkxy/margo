package tray

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
)

type recoverBatchPreviewClient struct {
	*batchUIClient
	fail bool
}

func (f *recoverBatchPreviewClient) PreviewBatchRetry(ctx context.Context, filter engine.BatchFilter) (engine.BatchPreview, error) {
	if f.fail {
		return engine.BatchPreview{}, errors.New("preview unavailable")
	}
	return f.batchUIClient.PreviewBatchRetry(ctx, filter)
}

func TestBatchCollapsedTimeErrorAndPreviewRecovery(t *testing.T) {
	for _, size := range batchRetrySizes {
		t.Run(size.name, func(t *testing.T) {
			m, client := batchUIFixture(t, "en")
			f := &recoverBatchPreviewClient{batchUIClient: client, fail: true}
			m.client = f
			if err := m.previewBatch(t.Context(), engine.BatchFilter{}); err == nil {
				t.Fatal("expected initial preview error")
			}
			v := ui.NewTester(func(c *ui.Context) { m.batchView(c, m.batchSnapshot()) }, size.w, size.h)
			v.Frame()
			if m.batchForm.filtersOpen {
				t.Fatal("filters should start collapsed")
			}
			button, ok := v.AccessByRole(ui.RoleButton, m.Text("batchPreview"))
			if !ok || button.Disabled {
				t.Fatal("collapsed error state needs enabled preview recovery")
			}
			f.fail = false
			if err := v.Click(m.Text("batchPreview")); err != nil {
				t.Fatal(err)
			}
			baselineSettle(t, m, v, func(*ui.Tester) bool { return m.batchSnapshot().Preview.ID != "" })
			m.batchForm.from = "invalid"
			v.Frame()
			if !v.HasText(m.Text("batchTimeError")) {
				t.Fatal("collapsed invalid time hides its error")
			}
			button, ok = v.AccessByRole(ui.RoleButton, m.Text("batchPreview"))
			if !ok || !button.Disabled {
				t.Fatal("invalid time must block refresh")
			}
			if err := v.Click(m.Text("batchAdvancedFilters")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if !m.batchForm.filtersOpen {
				t.Fatal("invalid input cannot be reopened for correction")
			}
		})
	}
}

func TestBatchVerifyRefreshPreservesScopeAndSelection(t *testing.T) {
	for _, size := range batchRetrySizes {
		t.Run(size.name, func(t *testing.T) {
			m, client := batchUIFixture(t, "en")
			filter := engine.BatchFilter{Repo: "studio/editor", AttemptIDs: []string{"run-41", "run-42", "run-43", "run-44"}}
			if err := m.previewBatch(t.Context(), filter); err != nil {
				t.Fatal(err)
			}
			m.toggleBatch([]string{"run-41", "run-42", "run-44"}, false)
			v := ui.NewTester(func(c *ui.Context) { m.batchView(c, m.batchSnapshot()) }, size.w, size.h)
			v.Frame()
			if err := v.Click(m.Text("batchCheckAgain")); err != nil {
				t.Fatal(err)
			}
			baselineSettle(t, m, v, func(*ui.Tester) bool { return !m.batchSnapshot().Busy })
			b := m.batchSnapshot()
			if !slices.Equal(b.Filter.AttemptIDs, filter.AttemptIDs) || len(b.Preview.Items) != 4 || b.Selected["run-41"] || b.Selected["run-42"] || b.Selected["run-44"] || !b.Selected["run-43"] || client.commits != 0 {
				t.Fatalf("refresh changed scope or selection: %+v", b)
			}
			m.toggleBatch([]string{"run-41"}, true)
			if !m.batchSnapshot().Selected["run-41"] {
				t.Fatal("unselected item cannot be restored")
			}
		})
	}
}

func TestLiveDetailsResetQueueAndHiddenWorkerFilters(t *testing.T) {
	for _, size := range batchRetrySizes {
		t.Run(size.name, func(t *testing.T) {
			f, _ := liveTestFixture()
			f.status.Language = "en"
			m := NewModel(f)
			m.navigate(navRuns)
			m.runsTab, m.queueFilter = runsLive, queueFilterFailed
			if _, err := m.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			m.liveFilterPR = "obsolete/repo#1"
			m.SetExpanded(liveWorkerDetailsKey, true)
			v := ui.NewTester(m.View, size.w, size.h)
			v.Frame()
			baselineReveal(t, v, m.Text("liveWorkerDetails"), size)
			if err := v.Click(m.Text("liveWorkerDetails")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if m.IsExpanded(liveWorkerDetailsKey) || m.liveFilterPR != "" {
				t.Fatal("collapsed worker section retained a hidden filter")
			}
			for _, attempts := range [][]engine.AttemptView{nil, f.attempts} {
				m.queueFilter = queueFilterFailed
				m.openLiveAttemptDetail(f.liveSnap.PRs[0], attempts)
				if m.queueFilter != queueFilterAll || m.runsTab != runsQueue || m.selectedAttempt.ID != f.liveSnap.PRs[0].AttemptID {
					t.Fatal("live details inherited stale queue filter")
				}
			}
		})
	}
}
