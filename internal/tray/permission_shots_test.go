package tray

import (
	"fmt"
	"os"
	"testing"

	"github.com/egoist/mygo/ui"
)

// The affected frame for a permission hold: the detail reports the skipped
// publication, the access reason and the access step, with no retry promise.
func TestWorkbenchShots07PermissionHold(t *testing.T) {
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
			m := permissionStateModel(t, lang)
			reason := m.Text("pubReason_read_permission")
			step := m.Text("autoPostNextPermission")
			m.compactDetail = size.compact
			v := ui.NewTester(m.View, size.w, size.h)
			baselineSettle(t, m, v, func(v *ui.Tester) bool {
				return v.HasText(reason) && v.HasText(step)
			})
			name := fmt.Sprintf("publication-permission-%s-%s", lang, size.name)
			baselineNoOverflow(t, v, baselineSize{name: name, w: size.w, h: size.h})
			baselineShot(t, name, v)
		}
	}
}
