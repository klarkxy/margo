package tray

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

func modelTestClient() *fakeClient {
	f := sampleClient()
	f.config.Config.Providers = []store.ProviderConfig{{Name: "gateway", BaseURL: "https://gateway.example.org/v1"}}
	f.config.Config.Pools = map[string]store.PoolConfig{"daily": {Models: []string{"gateway/alpha"}}}
	f.providers[0].Name = "gateway"
	f.providers[0].BaseURL = f.config.Config.Providers[0].BaseURL
	return f
}

func modelWindow(t *testing.T, f *fakeClient) (*App, *ui.Tester) {
	t.Helper()
	a, tt := newWindow(t, f)
	a.jumpSettings("models")
	syncFrame(a, tt)
	settleFrames(tt)
	return a, tt
}

func focusModelInput(t *testing.T, a *App, tt *ui.Tester) {
	t.Helper()
	settleFrames(tt)
	input, ok := tt.AccessByRole(ui.RoleComboBox, a.T("pr.model"))
	if !ok || input.Offscreen || input.Disabled {
		t.Fatalf("missing usable model input in %q", tt.Texts())
	}
	tt.ClickAt(input.Bounds.Center())
	tt.Frame()
	if !tt.Focused(a.T("pr.model")) || !tt.TextInputState().Active {
		t.Fatalf("model input did not take focus at %+v", input.Bounds)
	}
}

func TestModelSettingsLimits(t *testing.T) {
	f := modelTestClient()
	a, tt := modelWindow(t, f)
	a.openSingle("")
	syncFrame(a, tt)
	focusModelInput(t, a, tt)
	tt.Type("gateway/custom")
	tt.Frame()
	edit := func(key, value string) {
		t.Helper()
		focusSetting(t, tt, a.T(key))
		tt.Key(ui.Ctrl, ui.KeyA)
		if value == "" {
			tt.Key(0, ui.KeyBackspace)
		} else {
			tt.Type(value)
		}
		tt.Frame()
		tt.Key(0, ui.KeyTab)
		tt.Frame()
	}
	edit("model.contextWindow", "128037")
	edit("model.maxOutput", "8193")
	edit("model.concurrency", "3")
	if f.called("save config") || a.cfg.dirty() {
		t.Fatal("dialog edits leaked before Done")
	}
	click(t, tt, a.T("common.done"))
	waitForApplied(t, a, tt)
	want := store.ModelSettings{ContextWindow: 128037, MaxOutput: 8193, MaxConcurrency: 3}
	if got := a.cfg.base.Models["gateway/custom"]; got != want {
		t.Fatalf("settings=%+v, want %+v, error=%s", got, want, a.cfg.saveErr)
	}
	a.openSingle("gateway/custom")
	syncFrame(a, tt)
	for _, bad := range []string{"-4", "8.5", "99999999999999999999999999"} {
		edit("model.maxOutput", bad)
		if a.models.single.MaxOutput != want.MaxOutput {
			t.Fatalf("accepted %q", bad)
		}
	}
	edit("model.contextWindow", "")
	edit("model.maxOutput", "")
	click(t, tt, a.T("common.done"))
	waitForApplied(t, a, tt)
	if got := a.cfg.base.Models["gateway/custom"]; got != (store.ModelSettings{MaxConcurrency: 3}) {
		t.Fatalf("clear changed other settings or retained a limit: %+v", got)
	}
}

func TestModelPoolRejectsAliasesAndInvalidMembers(t *testing.T) {
	f := modelTestClient()
	f.config.Config.Pools["broken"] = store.PoolConfig{Models: []string{"missing/model"}}
	f.config.Config.Models = map[string]store.ModelSettings{"alpha": {MaxOutput: 1234}}
	a, tt := modelWindow(t, f)
	a.openPool("broken")
	syncFrame(a, tt)
	click(t, tt, a.T("common.done"))
	if !a.models.poolOpen || !tt.HasText(a.T("model.badName")) {
		t.Fatal("old pool member accepted")
	}
	click(t, tt, a.T("common.cancel"))
	a.openPool("daily")
	a.models.member = "alpha"
	syncFrame(a, tt)
	click(t, tt, a.T("common.add"))
	if !tt.HasText(a.T("model.duplicateMember")) || len(a.models.pool.Models) != 1 {
		t.Fatal("canonical duplicate added to pool")
	}
	click(t, tt, a.T("common.done"))
	if !a.models.poolOpen {
		t.Fatal("Done discarded an unresolved member")
	}
	click(t, tt, a.T("common.cancel"))
	a.openSingle("")
	syncFrame(a, tt)
	focusModelInput(t, a, tt)
	tt.Type("gateway/alpha")
	tt.Frame()
	click(t, tt, a.T("common.done"))
	if !a.models.individualOpen || !tt.HasText(a.T("model.duplicateSetting")) || a.cfg.dirty() || f.called("save config") {
		t.Fatal("canonical duplicate overwrote an existing model")
	}
}
