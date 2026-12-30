package tray

import (
	"fmt"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

// The two optional limits belong to the single-model dialog. Verify the
// actual editors in every locale in addition to testing their round trip.
func TestUniqueModelLimitEditors(t *testing.T) {
	for _, lang := range []string{"zh", "en", "ja"} {
		t.Run(lang, func(t *testing.T) {
			f := modelTestClient()
			f.config.Config.Models = map[string]store.ModelSettings{"gateway/alpha": {ContextWindow: 64000, MaxOutput: 8192}}
			a := newTestApp(f)
			a.drain()
			a.mu.Lock()
			a.lang = lang
			a.mu.Unlock()
			a.jumpSettings("models")
			a.openSingle("gateway/alpha")
			tt := openTester(t, a.View, 1180, 760, ui.TesterOptions{})
			settleFrames(tt)
			for field, value := range map[string]int{"model.contextWindow": 64000, "model.maxOutput": 8192} {
				found := 0
				for _, n := range tt.AccessAll() {
					if n.Role == ui.RoleTextField && n.Name == a.T(field) {
						found++
						if n.Disabled || n.Offscreen || n.Value != fmt.Sprint(value) {
							t.Errorf("wrong binding for %s: %q", field, n.Value)
						}
					}
				}
				if found != 1 {
					t.Fatalf("got %d inputs for %s", found, field)
				}
			}
			if a.cfg.dirty() || f.called("save config") {
				t.Fatal("inspecting limits changed configuration")
			}
		})
	}
}
