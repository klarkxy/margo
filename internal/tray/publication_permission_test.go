package tray

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

// permissionStateModel is the state a permission hold leaves behind: the
// publication is skipped, so nothing waits for a retry.
func permissionStateModel(t *testing.T, lang string) *Model {
	t.Helper()
	pr := testPRView("o/r", 171)
	pr.State = "open"
	run := testAttempt("run-171-"+lang, "o/r", 171, state.OutcomeSucceeded)
	run.Trigger = policy.TriggerWatch
	run.Publish = &state.Publication{Status: "skipped", Reason: "github_read_permission"}
	f := &fakeClient{
		status:   api.Status{Language: lang, APIVersion: api.APIVersion, FormatVersion: state.FormatVersion, Version: "dev"},
		prs:      []engine.PRView{pr},
		attempts: []engine.AttemptView{run},
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	// A skipped publication has no draft work, so the pull request lives in the
	// full list rather than the inbox.
	m.SetWBMode(wbModePRs)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.Select("o/r", 171)
	return m
}

// A permission hold is final for the draft: the detail says it is skipped, gives
// the access step, and never offers a retry or a manual publish.
func TestPermissionHoldNextStepMatchesTheBehaviour(t *testing.T) {
	for _, lang := range []string{"zh", "en", "ja"} {
		m := permissionStateModel(t, lang)
		reason := m.Text("pubReason_read_permission")
		step := m.Text("autoPostNextPermission")
		v := ui.NewTester(m.View, 1180, 760)
		baselineSettle(t, m, v, func(v *ui.Tester) bool {
			return v.HasText(reason) && v.HasText(step)
		})
		if !v.HasText(m.Text("autoPostSkipped")) {
			t.Fatalf("%s: permission hold is not shown as skipped: %q", lang, v.Texts())
		}
		if v.HasText(m.Text("autoPostNoRetry")) || v.HasText(m.Text("autoPostNextManual")) {
			t.Fatalf("%s: a permission hold still offers a retry or a manual publish", lang)
		}
		if v.HasText(m.Text("autoPostRetryPending")) {
			t.Fatalf("%s: a permission hold still promises an automatic retry", lang)
		}
	}
}
