package tray

import (
	"context"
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
	return modelSectionWindow(t, f, "models")
}

func modelSectionWindow(t *testing.T, f *fakeClient, section string) (*App, *ui.Tester) {
	t.Helper()
	a, tt := newWindow(t, f)
	a.jumpSettings(section)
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
			a, tt := modelSectionWindow(t, f, "defaultModel")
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

func TestModelLimitPreviewResolvesDraftAliases(t *testing.T) {
	f := modelTestClient()
	cfg := &f.config.Config
	cfg.Concurrency, cfg.WorkerConcurrency = 4, 32
	cfg.Models = map[string]store.ModelSettings{
		"gateway/alpha": {MaxPRConcurrency: 2},
		"alpha":         {MaxPRConcurrency: 8, MaxConcurrency: 12},
		"//alpha":       {MaxConcurrency: 6},
	}
	a, tt := modelWindow(t, f)
	a.openSingle("alpha")
	syncFrame(a, tt)
	settleFrames(tt)
	check := func(workers int) {
		t.Helper()
		want := a.Tf("model.effective", 2, workers) + " · " + a.Tf("model.cleared", 2, 6)
		if !tt.HasText(want) {
			t.Fatalf("missing %q in %q", want, tt.Texts())
		}
	}
	check(12)
	a.models.single.MaxConcurrency = 45
	syncFrame(a, tt)
	check(32)
	if a.cfg.work.Models["alpha"].MaxConcurrency != 12 || a.cfg.dirty() {
		t.Fatal("preview modified the saved model settings")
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
	edit("model.prConcurrency", "2")
	edit("model.concurrency", "3")
	if f.called("save config") || a.cfg.dirty() {
		t.Fatal("dialog edits leaked before Done")
	}
	click(t, tt, a.T("common.done"))
	waitForApplied(t, a, tt)
	want := store.ModelSettings{ContextWindow: 128037, MaxOutput: 8193, MaxPRConcurrency: 2, MaxConcurrency: 3}
	if got := a.cfg.base.Models["gateway/custom"]; got != want {
		t.Fatalf("settings=%+v, want %+v, error=%s", got, want, a.cfg.saveErr)
	}
	a.openSingle("gateway/custom")
	syncFrame(a, tt)
	for _, bad := range []string{"-4", "8.5", "99999999999999999999999999"} {
		edit("model.prConcurrency", bad)
		if a.models.single.MaxPRConcurrency != want.MaxPRConcurrency {
			t.Fatalf("accepted invalid PR limit %q", bad)
		}
		edit("model.maxOutput", bad)
		if a.models.single.MaxOutput != want.MaxOutput {
			t.Fatalf("accepted %q", bad)
		}
	}
	edit("model.prConcurrency", "0")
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
			a, tt := modelSectionWindow(t, f, "defaultModel")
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
				a.jumpSettings("defaultModel")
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

type unsuccessfulProbe struct{ *fakeClient }

func (f unsuccessfulProbe) ProbeProvider(_ context.Context, name, model string) ([]store.DoctorResult, string, error) {
	return []store.DoctorResult{
		{Provider: name, Model: model, Protocol: store.ProtocolOpenAIChat, Error: "unavailable"},
		{Provider: name, Model: model, Protocol: store.ProtocolAnthropic, SystemOK: true, CacheOK: true},
	}, store.ProtocolOpenAIChat, nil
}

func TestModelProbeDoesNotPromoteFallbackProtocol(t *testing.T) {
	f := modelTestClient()
	a, tt := modelWindow(t, f)
	a.client = unsuccessfulProbe{f}
	click(t, tt, a.T("common.more"))
	click(t, tt, a.T("model.test"))
	focusModelInput(t, a, tt)
	tt.Type("org/offline")
	tt.Frame()
	click(t, tt, a.T("model.run"))
	framesUntil(t, tt, func() bool { return !a.isBusy("provider.probe") })
	if !tt.HasText(a.T("model.testFailed")) || tt.HasText(a.T("model.testPassed")) || !tt.HasText("unavailable") {
		t.Fatalf("failed probe displayed as usable: %q", tt.Texts())
	}
	if slices.Contains(a.modelOptions(true), "gateway/org/offline") || a.cfg.dirty() || f.called("save config") {
		t.Fatal("failed probe promoted or selected the model")
	}
}

func TestModelProviderSelectionAndProbe(t *testing.T) {
	f := modelTestClient()
	a, tt := modelWindow(t, f)
	click(t, tt, a.T("common.more"))
	click(t, tt, a.T("model.test"))
	focusModelInput(t, a, tt)
	tt.Type("org/untagged")
	tt.Frame()
	click(t, tt, a.T("model.run"))
	framesUntil(t, tt, func() bool { return !a.isBusy("provider.probe") })
	if !f.called("probe gateway org/untagged") || !tt.HasText(a.T("model.testPassed")) {
		t.Fatalf("manual probe did not succeed: %q", tt.Texts())
	}
	click(t, tt, a.T("common.close"))
	if !slices.Contains(a.modelOptions(true), "gateway/org/untagged") || a.cfg.dirty() || f.called("save config") {
		t.Fatal("probe must only add a suggestion")
	}
	a.jumpSettings("defaultModel")
	syncFrame(a, tt)
	settleFrames(tt)
	click(t, tt, a.T("field.model"))
	click(t, tt, "gateway/org/untagged")
	waitForApplied(t, a, tt)
	if a.cfg.base.Model != "gateway/org/untagged" {
		t.Fatal("probed model could not be selected")
	}
}

func TestModelProviderOrder(t *testing.T) {
	f := modelTestClient()
	next := store.ProviderConfig{Name: "second", BaseURL: "https://second.example.org"}
	f.config.Config.Providers = append(f.config.Config.Providers, next)
	f.config.Config.Model = "alpha"
	f.config.Config.Repos[0].Model = "//vendor/id"
	a, tt := modelWindow(t, f)
	before := cloneConfig(a.cfg.work)
	for _, confirm := range []bool{false, true} {
		name, ok := tt.Find(next.Name)
		if !ok {
			t.Fatal("second provider not shown")
		}
		menu, ok := tt.Find(a.T("common.more"))
		if !ok {
			t.Fatal("missing provider actions")
		}
		p := menu.Center()
		p.Y = name.Center().Y
		tt.ClickAt(p)
		settleFrames(tt)
		click(t, tt, a.T("model.prefer"))
		if !tt.HasText(a.Tf("model.preferImpact", next.Name)) || f.called("save config") {
			t.Fatal("provider change did not explain the new destination")
		}
		if !confirm {
			click(t, tt, a.T("common.cancel"))
			if !reflect.DeepEqual(a.cfg.work, before) {
				t.Fatal("cancel changed routing")
			}
			continue
		}
		click(t, tt, a.T("common.confirm"))
		waitForApplied(t, a, tt)
		moveItem(before.Providers, 1, 0)
		if !reflect.DeepEqual(a.cfg.base, before) || a.cfg.dirty() {
			t.Fatal("provider order failed or model references changed")
		}
	}
}

func TestModelProviderOrderGuards(t *testing.T) {
	f := modelTestClient()
	a := newTestApp(f)
	a.drain()
	first := a.cfg.work.Providers[0]
	second := store.ProviderConfig{Name: "second", BaseURL: "https://second.example.org"}
	a.cfg.work.Providers = []store.ProviderConfig{first, second}
	if a.providerChangeIssue([]store.ProviderConfig{second}) == "" {
		t.Fatal("removed provider still used in a pool")
	}
	a.cfg.work.Pools["daily"] = store.PoolConfig{Models: []string{"alpha", "second/alpha"}}
	if a.providerChangeIssue([]store.ProviderConfig{second, first}) != "model.providerConflict" {
		t.Fatal("changing provider would duplicate a pool member")
	}
	a.cfg.work.Pools["daily"] = store.PoolConfig{Models: []string{"alpha"}}
	a.cfg.work.Models = map[string]store.ModelSettings{"alpha": {}, "second/alpha": {}}
	if a.providerChangeIssue([]store.ProviderConfig{second, first}) != "model.providerConflict" {
		t.Fatal("changing provider would duplicate per-model settings")
	}
	a.cfg.work.Models = nil
	first.Name = ""
	a.cfg.work.Providers = []store.ProviderConfig{first}
	a.cfg.work.Model = "second/upstream"
	if a.providerChangeIssue([]store.ProviderConfig{first, second}) == "" {
		t.Fatal("adding a provider captured an existing upstream ID")
	}
	a.cfg.work.Model = "//second/upstream"
	if issue := a.providerChangeIssue([]store.ProviderConfig{first, second}); issue != "" {
		t.Fatalf("escaped upstream ID prevented provider addition: %s", issue)
	}
	if a.providerChangeIssue([]store.ProviderConfig{second, first}) == "" {
		t.Fatal("unnamed provider could move away from position zero")
	}
}

func TestProviderChangeIssueDistinguishesSettingsAliasesAndPoolDuplicates(t *testing.T) {
	f := modelTestClient()
	f.config.Config.Providers = []store.ProviderConfig{
		{Name: "gateway", BaseURL: "https://gw.invalid", Protocol: store.ProtocolOpenAIChat},
		{Name: "second", BaseURL: "https://second.invalid", Protocol: store.ProtocolOpenAIChat},
	}
	f.config.Config.Model = "gateway/alpha"
	f.config.Config.Pools = nil
	f.config.Config.Models = map[string]store.ModelSettings{
		"second/beta": {MaxConcurrency: 2},
	}
	a := newTestApp(f)
	a.drain()
	if got := a.providerChangeIssue(f.config.Config.Providers[:1]); got != "" {
		t.Fatalf("unused per-model setting blocked provider removal: %q", got)
	}

	a.cfg.work.Models = map[string]store.ModelSettings{
		"alpha":         {MaxOutput: 1000},
		"//alpha":       {MaxOutput: 2000},
		"second/alpha":  {MaxOutput: 3000},
		" second/alpha": {MaxOutput: 4000},
	}
	swapped := []store.ProviderConfig{f.config.Config.Providers[1], f.config.Config.Providers[0]}
	if got := a.providerChangeIssue(swapped); got != "model.providerConflict" {
		t.Fatalf("collapsing alias groups returned %q, want model.providerConflict", got)
	}

	a.cfg.work.Models = nil
	a.cfg.work.Pools = map[string]store.PoolConfig{
		"legacy": {Models: []string{"missing/id", "alpha", "second/alpha"}},
	}
	if got := a.providerChangeIssue(swapped); got != "model.providerConflict" {
		t.Fatalf("leading invalid pool member masked duplicate: %q", got)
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
	a, tt := modelSectionWindow(t, f, "defaultModel")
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
