package tray

import (
	"fmt"
	"os"
	"testing"

	"github.com/egoist/mygo/ui"
)

// The affected frame for a failure that waits for reconciliation: the pending
// draft block with its reconcile button and the attempt's next step together,
// in every language and both window widths.
func TestWorkbenchShots06ReconcileWaiting(t *testing.T) {
	if os.Getenv("MARGO_WORKBENCH_SHOTS") == "" {
		t.Skip()
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		for _, size := range []struct {
			name    string
			w, h    int
			compact bool
		}{
			{"wide", 1180, 760, false},
			{"narrow", 480, 750, true},
		} {
			m := reconcileStateModel(t, lang, true)
			step := m.Text("autoPostNextReconcile")
			button := m.Text("reconcileDraft")
			m.compactDetail = size.compact
			v := ui.NewTester(m.View, size.w, size.h)
			baselineSettle(t, m, v, func(v *ui.Tester) bool {
				return v.HasText(button) && v.HasText(step)
			})
			name := fmt.Sprintf("publication-reconcile-%s-%s", lang, size.name)
			baselineNoOverflow(t, v, baselineSize{name: name, w: size.w, h: size.h})
			baselineShot(t, name, v)
		}
	}
}
