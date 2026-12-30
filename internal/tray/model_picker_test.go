package tray

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/llm"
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

func TestModelPickerDirectInput(t *testing.T) {
	for _, tc := range []struct {
		input, want string
		enter       bool
	}{
		{"gateway/org/beta", "gateway/org/beta", false},
		{"alpha", "gateway/alpha", true},
		{"custom-id", "custom-id", false},
		{"//vendor/name", "//vendor/name", true},
		{"missing/alpha", "@daily", false},
		{"gateway/", "@daily", false},
		{"unknown/", "@daily", true},
		{"@missing", "@daily", true},
		{"@broken", "@daily", false},
		{"gateway/unsupported", "@daily", true},
		{"", "", false},
	} {
		t.Run(tc.input, func(t *testing.T) {
			f := modelTestClient()
			f.config.Config.Pools["broken"] = store.PoolConfig{Models: []string{"unknown/id"}}
			a, tt := modelWindow(t, f)
			no := false
			a.models.catalog = map[string][]llm.ProviderModel{"gateway": {{ID: "unsupported", ToolCall: &no}}}
			click(t, tt, a.T("field.model"))
			if tc.input == "" {
				tt.Key(ui.Ctrl, ui.KeyA)
				tt.Key(0, ui.KeyBackspace)
			} else {
				tt.Type(tc.input)
			}
			tt.Frame()
			if f.called("save config") || a.cfg.work.Model != "@daily" {
				t.Fatal("typing a partial model wrote the draft")
			}
			for _, control := range tt.AccessAll() {
				if control.Name == a.T("field.model") && control.Value != tc.input {
					t.Errorf("input = %q, want %q", control.Value, tc.input)
				}
			}
			if tc.enter {
				tt.Key(0, ui.KeyEnter)
			} else {
				tt.Key(0, ui.KeyTab)
			}
			tt.Frame()
			waitForApplied(t, a, tt)
			if a.cfg.base.Model != tc.want || a.cfg.dirty() || f.called("save config") != (tc.want != "@daily") {
				t.Fatalf("base=%q draft=%q save=%t err=%q toasts=%q", a.cfg.base.Model, a.cfg.work.Model, f.called("save config"), a.cfg.saveErr, a.toasts)
			}
		})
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

func TestModelOptionsAndAliases(t *testing.T) {
	f := modelTestClient()
	cfg := &f.config.Config
	cfg.Models = map[string]store.ModelSettings{"alpha": {ContextWindow: 50000}, "gateway/alpha": {MaxOutput: 8000}}
	cfg.Pools["legacy"] = store.PoolConfig{Models: []string{"missing/id", "beta"}}
	cfg.Pools["incompatible"] = store.PoolConfig{Models: []string{"no-tools"}}
	cfg.Pools["duplicate"] = store.PoolConfig{Models: []string{"alpha", "gateway/alpha"}}
	a := newTestApp(f)
	a.drain()
	no := false
	a.models.catalog = map[string][]llm.ProviderModel{"gateway": {{ID: "alpha"}, {ID: "no-tools", ToolCall: &no}}}
	before := cloneConfig(a.cfg.work)
	if got := a.modelOptions(true); !slices.Equal(got, []string{"@daily", "gateway/alpha", "gateway/beta"}) {
		t.Fatalf("options = %v", got)
	}
	if !modelAliasExists(*cfg, "//alpha", "") || !modelAliasExists(*cfg, "alpha", "alpha") {
		t.Fatal("alias not detected")
	}
	if !reflect.DeepEqual(a.cfg.work, before) || f.called("save config") {
		t.Fatal("listing options rewrote legacy entries")
	}
}

func TestModelPickerInterruptions(t *testing.T) {
	for _, mode := range []string{"escape", "hidden", "tray", "reload", "external", "conflict", "reconnect", "account"} {
		t.Run(mode, func(t *testing.T) {
			f := modelTestClient()
			a, tt := modelWindow(t, f)
			click(t, tt, a.T("field.model"))
			tt.Type("partial")
			tt.Frame()
			switch mode {
			case "escape":
				tt.Key(0, ui.KeyEscape)
			case "hidden":
				tt.SetWindowHidden(true)
				tt.Frame()
				tt.SetWindowHidden(false)
			case "tray":
				a.SetWindowVisible(false)
				tt.SetFocused(false)
				a.SetWindowVisible(true)
				tt.SetFocused(true)
			case "reload":
				a.jumpSettings("overview")
				syncFrame(a, tt)
				a.jumpSettings("models")
			case "external":
				f.config.Revision = "external"
				if _, err := a.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}
				a.drain()
			case "conflict":
				a.cfg.remoteRev = "external"
			case "reconnect":
				a.snap.generation++
			case "account":
				a.snap.accountEpoch++
			}
			syncFrame(a, tt)
			tt.Key(0, ui.KeyTab)
			tt.Frame()
			waitForApplied(t, a, tt)
			if a.cfg.dirty() || a.cfg.work.Model != "@daily" || f.called("save config") {
				t.Fatalf("interruption committed a partial name: %q, %q", a.cfg.work.Model, a.cfg.saveErr)
			}
		})
	}
}

func TestModelPickerManualAndDialogDrafts(t *testing.T) {
	f := modelTestClient()
	a, tt := newWindow(t, f)
	click(t, tt, a.T("pr.manual"))
	settleFrames(tt)
	click(t, tt, a.T("field.model"))
	tt.Type("gateway/one-off")
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	if a.prs.manual.params.Model != "gateway/one-off" || a.cfg.dirty() || f.called("save config") {
		t.Fatalf("manual override=%q, default=%q", a.prs.manual.params.Model, a.cfg.work.Model)
	}
	click(t, tt, a.T("common.cancel"))
	a.jumpSettings("models")
	syncFrame(a, tt)
	a.openSingle("")
	syncFrame(a, tt)
	focusModelInput(t, a, tt)
	tt.Type("unknown/one-off")
	tt.Frame()
	click(t, tt, a.T("common.done"))
	if !a.models.individualOpen || !tt.HasText(a.T("model.badName")) || a.cfg.dirty() || f.called("save config") {
		t.Fatal("unknown provider accepted")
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

func TestModelOptionsPreserveEscapedAtPrefixedConcreteModel(t *testing.T) {
	f := modelTestClient()
	f.config.Config.Providers = []store.ProviderConfig{{Name: "", BaseURL: "https://unnamed.invalid", Protocol: store.ProtocolOpenAIChat}}
	f.config.Config.Model = "//@daily"
	f.config.Config.Pools = map[string]store.PoolConfig{"daily": {Models: []string{"//@daily"}}}
	a := newTestApp(f)
	a.drain()
	opts := a.modelOptions(false)
	if !slices.Contains(opts, "//@daily") || slices.Contains(opts, "@daily") {
		t.Fatalf("unnamed concrete @-model became pool syntax: %v", opts)
	}
	allOpts := a.modelOptions(true)
	if !slices.Contains(allOpts, "//@daily") || !slices.Contains(allOpts, "@daily") {
		t.Fatalf("missing distinct concrete and pool options: %v", allOpts)
	}
}

func TestModelPickerPreservesTypingAcrossUnrelatedSave(t *testing.T) {
	f := modelTestClient()
	a, tt := modelWindow(t, f)
	c := &orderedConfigClient{fakeClient: f, start: make(chan store.Config, 2), release: make(chan struct{})}
	a.client = c
	a.changeSetting(func() { a.cfg.work.Timeout = "14m" })
	select {
	case <-c.start:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout save did not start")
	}
	click(t, tt, a.T("field.model"))
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("gateway/custom-id")
	tt.Frame()
	close(c.release)
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	syncFrame(a, tt)
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	waitForApplied(t, a, tt)
	if a.cfg.base.Model != "gateway/custom-id" {
		t.Fatalf("unrelated save wiped typed model: base.Model=%q work.Model=%q", a.cfg.base.Model, a.cfg.work.Model)
	}
}

func TestModelPickerManualReviewBlocksInvalidAndCommitsBeforeConfirm(t *testing.T) {
	f := modelTestClient()
	a, tt := newWindow(t, f)
	click(t, tt, a.T("pr.manual"))
	settleFrames(tt)
	a.prs.manual.repo = "acme/web-app"
	a.prs.manual.number = "12"
	syncFrame(a, tt)
	click(t, tt, a.T("field.model"))
	tt.Type("missing/alpha")
	tt.Frame()
	// Clicking Start after typing an invalid model must keep dialog open and not submit.
	click(t, tt, a.T("pr.start"))
	if !a.prs.manual.open || f.called("review") {
		t.Fatalf("invalid model still submitted manual review: open=%v", a.prs.manual.open)
	}
	// Typing a valid model and confirming directly without blur (touch order) commits it.
	click(t, tt, a.T("field.model"))
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("gateway/custom-touch")
	tt.Frame()
	if !a.commitActiveModelPicker() {
		t.Fatal("commitActiveModelPicker rejected valid typed model")
	}
	if a.prs.manual.params.Model != "gateway/custom-touch" {
		t.Fatalf("manual model = %q, want gateway/custom-touch", a.prs.manual.params.Model)
	}
}
