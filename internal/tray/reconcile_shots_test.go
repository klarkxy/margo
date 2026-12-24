package tray

import (
	"fmt"
	"os"
	"testing"

	"github.com/egoist/mygo/ui"
)

// The affected frame for a failure with an unconfirmed publish: the read-only
// Runs PR detail showing the reconciliation notice without manual action buttons,
// in every language and both window widths.
func TestWorkbenchShots06ReconcileWaiting(t *testing.T) {
	if os.Getenv("MARGO_WORKBENCH_SHOTS") == "" {
		t.Skip()
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		for _, size := range []struct {
			name string
			w, h int
		}{
			{"wide", 1180, 760},
			{"narrow", 480, 750},
		} {
			m := reconcileStateModel(t, lang, true)
			m.JumpToPR("klarkxy/margo", 170)
			notice := m.Text("reconciliationPending")
			v := ui.NewTester(m.View, size.w, size.h)
			baselineSettle(t, m, v, func(v *ui.Tester) bool {
				return v.HasText(notice)
			})
			if _, ok := v.AccessByRole(ui.RoleButton, m.Text("reconcileDraft")); ok {
				t.Fatalf("read-only detail exposed reconcile button in %s %s", lang, size.name)
			}
			name := fmt.Sprintf("publication-reconcile-%s-%s", lang, size.name)
			baselineNoOverflow(t, v, baselineSize{name: name, w: size.w, h: size.h})
			baselineShot(t, name, v)
		}
	}
}
