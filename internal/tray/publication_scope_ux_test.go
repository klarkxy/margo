package tray

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

func TestAutoPostRuleOnlyScope(t *testing.T) {
	cfg := store.DefaultConfig()
	yes := true
	cfg.Routes = []store.RouteConfig{{Name: "auto", Action: store.RouteActionReview, AutoPost: &yes}}
	for _, lang := range []string{"zh", "en", "ja"} {
		t.Run(lang, func(t *testing.T) {
			m, _ := onboardingModel(t, lang, nil)
			v := ui.NewTester(func(c *ui.Context) { m.autoPostScopeLines(c, cfg) }, 520, 350)
			if !v.HasText(m.Text("cfgAutoPostConfiguredRules")) || !v.HasText(m.Text("cfgAutoPostRulePrecedence")) || v.HasText(m.Text("cfgAutoPostScopeOff")) {
				t.Fatalf("misleading scope for rule-only auto-post: %v", v.Texts())
			}
		})
	}
}
