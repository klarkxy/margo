package tray

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
)

func TestLiveDetailsResetQueueAndHiddenWorkerFilters(t *testing.T) {
	for _, size := range baselineSizes {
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
