package tray

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

// crossPageClient keeps one config revision across reads and writes so the
// draft flow can drive conflicts, repair snapshots, and connection recovery.
type crossPageClient struct {
	fakeClient
	revision     string
	saveAttempts int
	conflicts    int
	readErr      error
}

func (c *crossPageClient) Config(context.Context) (api.ConfigSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return api.ConfigSnapshot{Config: c.cfg, Path: "/tmp/margo/config.json", Revision: c.revision}, c.readErr
}

func (c *crossPageClient) SaveConfig(_ context.Context, cfg store.Config, revision string) (api.ConfigSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.saveAttempts++
	if c.saveErr != nil {
		return api.ConfigSnapshot{}, c.saveErr
	}
	if revision != c.revision {
		c.conflicts++
		return api.ConfigSnapshot{}, store.ErrConfigConflict
	}
	c.cfg = cfg
	c.readErr = nil
	c.revision = fmt.Sprintf("rev-%d", c.saveAttempts)
	return api.ConfigSnapshot{Config: cfg, Path: "/tmp/margo/config.json", Revision: c.revision}, nil
}

func (c *crossPageClient) counts() (attempts, conflicts int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.saveAttempts, c.conflicts
}

func (c *crossPageClient) setServer(revision string, mutate func(*store.Config), readErr error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.revision = revision
	c.readErr = readErr
	if mutate != nil {
		mutate(&c.cfg)
	}
}

func newCrossPageModel(t *testing.T) (*Model, *crossPageClient, *ui.Tester) {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "svc", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1"}}
	cfg.Model = "svc/m1"
	cfg.Repos = []store.RepoConfig{{Name: "acme/app", WatchMode: store.RepoWatchInclude}}
	cfg.Watch.Owners = []string{"acme"}
	cfg.Concurrency = 2
	f := &crossPageClient{
		fakeClient: fakeClient{
			status: api.Status{Language: "zh", APIVersion: api.APIVersion},
			cfg:    cfg,
			hasCfg: true,
			providerStatuses: []api.ProviderStatus{{
				Name: "svc", Protocol: llm.ProtocolOpenAIResponses, BaseURL: cfg.Providers[0].BaseURL, KeySource: "keyring",
			}},
			providerModels: map[string][]llm.ProviderModel{"svc": {
				{ID: "m1", ContextWindow: 131072},
				{ID: "m2", ContextWindow: 131072},
			}},
		},
		revision: "r1",
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	m.SetActivePage(PageRepos)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	view := ui.NewTester(m.View, 1180, 760)
	baselineSettle(t, m, view, nil)
	return m, f, view
}

func waitCrossRedraw(t *testing.T, m *Model, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for configuration action")
	}
	_ = m
}

func TestUIConfigAcrossPages(t *testing.T) {
	ctx := context.Background()
	m, f, view := newCrossPageModel(t)
	click := func(label string) {
		t.Helper()
		if err := view.Click(label); err != nil {
			t.Fatalf("click %q: %v (texts=%q)", label, err, view.Texts())
		}
		view.Frame()
	}

	// Repository page: override the effort for acme/app.
	m.SetActivePage(PageRepos)
	view.Frame()
	click("acme/app")
	click(m.Text("repoAdvancedModel"))
	click(m.Text("effortHigh"))
	if m.cfgForm.Repos[0].Effort != "high" {
		t.Fatalf("repository edit was not staged: %+v", m.cfgForm.Repos)
	}

	// Models page: select a new default model.
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubModel)
	view.Frame()
	baselineSettle(t, m, view, func(*ui.Tester) bool { return m.providerStatusReady() })
	clickAccessByName(t, view, m.Text("modelChangeDefault"))
	clickTestFieldPlaceholder(t, view, "model-id")
	view.Key(ui.Cmd, ui.KeyA)
	view.Type("m2")
	view.Frame()
	click(m.Text("providerSetDefaultModel"))
	if m.cfgForm.Model != "svc/m2" {
		t.Fatalf("model edit was not staged: %q (texts=%q)", m.cfgForm.Model, view.Texts())
	}

	// Scheduling tab: raise concurrency.
	m.SetConfigSubPage(ConfigSubPolling)
	view.Frame()
	editLimit(t, view, m.Text("cfgConcurrency"), "3")
	if m.cfgForm.Concurrency != "3" {
		t.Fatalf("schedule edit was not staged: %q", m.cfgForm.Concurrency)
	}
	if attempts, _ := f.counts(); attempts != 0 {
		t.Fatalf("cross-page edits saved before Apply: %d", attempts)
	}
	checkDraftFields(t, m, "concurrency", "model", "repos.acme/app.effort")
	if !view.HasText(fmt.Sprintf(m.Text("cfgChangeCount"), 3)) || !view.HasText(m.Text("cfgApplyChanges")) {
		t.Fatalf("shared action bar missing: %q", view.Texts())
	}
	if m.changesOpen {
		t.Fatal("change list should start collapsed")
	}

	// Expanded summary lists object, field and values, and only stages undo.
	click(fmt.Sprintf(m.Text("cfgChangeCount"), 3))
	base := newConfigForm(m.cfgBase)
	for _, field := range []string{"concurrency", "model", "repos.acme/app.effort"} {
		change := m.configChange(field, &base)
		if change.object == "" || !view.HasText(change.label()) || !view.HasText(change.from+" → "+change.to) {
			t.Fatalf("change list missing %s object=%q title=%q from=%q to=%q: %q", field, change.object, change.title, change.from, change.to, view.Texts())
		}
	}
	repoChange := m.configChange("repos.acme/app.effort", &base)
	click(m.Text("cfgRevertOne") + " · " + repoChange.label())
	if m.cfgForm.Repos[0].Effort != "" || m.cfgForm.Model != "svc/m2" || m.cfgForm.Concurrency != "3" {
		t.Fatalf("scoped undo touched another draft item: repo=%q model=%q concurrency=%q", m.cfgForm.Repos[0].Effort, m.cfgForm.Model, m.cfgForm.Concurrency)
	}
	checkDraftFields(t, m, "concurrency", "model")

	// Collapse the summary to expose the effort control below the destination.
	click(fmt.Sprintf(m.Text("cfgChangeCount"), 2))
	m.SetActivePage(PageRepos)
	view.Frame()
	view.Scroll(850, 350, 0, 180)
	view.Frame()
	click(m.Text("effortHigh"))
	checkDraftFields(t, m, "concurrency", "model", "repos.acme/app.effort")
	m.SetConfigSubPage(ConfigSubPolling)
	view.Frame()

	done := make(chan struct{}, 16)
	m.Redraw = func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}

	// Version conflict: server moved forward while the draft stayed local.
	f.setServer("r2", func(cfg *store.Config) { cfg.Logs.KeepDays = 90 }, nil)
	clickConfigApply(t, m, view)
	waitPhaseB(t, func() bool {
		_, conflicts := f.counts()
		return conflicts == 1
	})
	waitPhaseB(t, func() bool { return m.configApplyError() != nil })
	view.Frame()
	if attempts, _ := f.counts(); attempts != 1 {
		t.Fatalf("conflict retried silently: save attempts=%d", attempts)
	}
	if !errors.Is(m.configApplyError(), store.ErrConfigConflict) || m.cfgRevision != "r1" || m.cfgBase.Logs.KeepDays != 0 {
		t.Fatalf("conflict changed local base or revision: err=%v revision=%q base=%d", m.configApplyError(), m.cfgRevision, m.cfgBase.Logs.KeepDays)
	}
	checkDraftFields(t, m, "concurrency", "model", "repos.acme/app.effort")
	if !view.HasText(m.Text("cfgStateConflict")) || !view.HasText(m.Text("cfgApplyConflict")) || view.HasText(m.Text("cfgApplied")) {
		t.Fatalf("conflict feedback wrong: %q", view.Texts())
	}
	if _, ok := view.Find(m.Text("cfgReload")); !ok {
		t.Fatal("conflict state did not offer a controlled reload")
	}

	// Network read failure and recovery keep the draft and never rebase it.
	f.setServer("server-2", func(cfg *store.Config) { cfg.Logs.KeepDays = 60 }, api.ErrNotRunning)
	_, _ = m.Refresh(ctx)
	m.syncConfigFormUI()
	view.Frame()
	if freshness, _ := m.configLoadState(); freshness.err == nil {
		t.Fatal("offline refresh did not surface the connection error")
	}
	checkDraftFields(t, m, "concurrency", "model", "repos.acme/app.effort")
	if view.HasText(m.Text("cfgApplied")) {
		t.Fatal("offline draft was shown as applied")
	}
	f.setServer("server-2", func(cfg *store.Config) { cfg.Logs.KeepDays = 60 }, nil)
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	view.Frame()
	checkDraftFields(t, m, "concurrency", "model", "repos.acme/app.effort")
	if m.cfgRevision != "r1" || m.cfgBase.Logs.KeepDays != 0 || view.HasText(m.Text("cfgApplied")) {
		t.Fatalf("healthy read replaced or rebased the draft: revision=%q base=%d texts=%q", m.cfgRevision, m.cfgBase.Logs.KeepDays, view.Texts())
	}

	// Repair snapshot while dirty retains the draft; only explicit reload
	// installs the repair form, which then exposes the repair action.
	repairErr := &api.Error{Status: http.StatusBadRequest, Message: "invalid idle_timeout"}
	f.setServer("corrupt", nil, repairErr)
	_, _ = m.Refresh(ctx)
	m.syncConfigFormUI()
	view.Frame()
	if freshness, _ := m.configLoadState(); freshness.err == nil {
		t.Fatal("repair snapshot did not surface the read error")
	}
	checkDraftFields(t, m, "concurrency", "model", "repos.acme/app.effort")
	if m.cfgRevision != "r1" || view.HasText(m.Text("cfgApplied")) || view.HasText(m.Text("cfgSaveRepair")) {
		t.Fatalf("repair snapshot replaced draft before explicit reload: revision=%q texts=%q", m.cfgRevision, view.Texts())
	}
	click(m.Text("cfgDiscardReload"))
	if !m.confirmReload {
		t.Fatal("controlled reload did not ask for confirmation")
	}
	view.Frame()
	click(m.Text("cfgReloadDiscard"))
	waitPhaseB(t, func() bool { return !m.confirmReload && m.cfgRevision == "corrupt" })
	view.Frame()
	if m.cfgDirty || !m.canRepairConfigForm() || !view.HasText(m.Text("cfgStateRepair")) || !view.HasText(m.Text("cfgSaveRepair")) {
		t.Fatalf("repair form state missing: dirty=%v repair=%v texts=%q", m.cfgDirty, m.canRepairConfigForm(), view.Texts())
	}
	click(m.Text("cfgSaveRepair"))
	waitPhaseB(t, func() bool {
		attempts, _ := f.counts()
		return attempts == 2 && !m.configSaveInFlight()
	})
	view.Frame()
	if m.cfgDirty || m.configApplyError() != nil || !view.HasText(m.Text("cfgApplied")) || view.HasText(m.Text("cfgStateRepair")) {
		t.Fatalf("repair save did not finish cleanly: dirty=%v err=%v texts=%q", m.cfgDirty, m.configApplyError(), view.Texts())
	}
}

func TestUIConfigUndoLastChangeRestoresCleanState(t *testing.T) {
	m, f, view := newCrossPageModel(t)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubPolling)
	view.Frame()
	click := func(label string) {
		t.Helper()
		if err := view.Click(label); err != nil {
			t.Fatalf("click %q: %v", label, err)
		}
		view.Frame()
	}
	editLimit(t, view, m.Text("cfgConcurrency"), "3")
	m.cfgForm.LogsKeepDays = "30"
	m.stageConfigEdit()
	view.Frame()
	checkDraftFields(t, m, "concurrency", "logs.keep_days")
	click(fmt.Sprintf(m.Text("cfgChangeCount"), 2))
	base := newConfigForm(m.cfgBase)
	for _, field := range []string{"concurrency", "logs.keep_days"} {
		change := m.configChange(field, &base)
		click(m.Text("cfgRevertOne") + " · " + change.label())
	}
	if m.cfgDirty || m.changesOpen {
		t.Fatalf("undoing the last change left dirty=%v open=%v", m.cfgDirty, m.changesOpen)
	}
	view.Frame()
	if view.HasText(m.Text("cfgApplyChanges")) || view.HasText(fmt.Sprintf(m.Text("cfgChangeCount"), 1)) || view.HasText(m.Text("cfgPendingChanges")) {
		t.Fatalf("clean state still occupies the action bar: %q", view.Texts())
	}
	if attempts, _ := f.counts(); attempts != 0 {
		t.Fatalf("undo wrote configuration: %d", attempts)
	}
}

func TestUIConfigActionBarDoesNotCoverLastItem(t *testing.T) {
	for _, size := range baselineSizes {
		t.Run(size.name, func(t *testing.T) {
			m, _, _ := newCrossPageModel(t)
			m.SetActivePage(PageConfig)
			m.SetConfigSubPage(ConfigSubReview)
			m.cfgForm.Concurrency = "3"
			m.cfgForm.MaxLines = "1000"
			m.stageConfigEdit()
			view := ui.NewTester(m.View, size.w, size.h)
			view.Frame()
			if !view.HasText(m.Text("cfgApplyChanges")) || m.changesOpen {
				t.Fatalf("collapsed action bar missing: %q", view.Texts())
			}
			barTop := float32(size.h)
			for _, n := range view.AccessAll() {
				if n.Role == ui.RoleButton && n.Name == m.Text("cfgApplyChanges") {
					barTop = n.Bounds.Y - 8
				}
			}
			if pos, ok := view.Find(fmt.Sprintf(m.Text("cfgChangeCount"), 2)); ok && pos.Y-8 < barTop {
				barTop = pos.Y - 8
			}
			// Scroll until the last review control’s custom editor sits above the bar.
			for i := 0; i < 60; i++ {
				if a, ok := fieldAccess(view, m.Text("qMaxLines")); ok && a.Bounds.H > 0 &&
					a.Bounds.Y >= 0 && a.Bounds.Y+a.Bounds.H <= barTop-2 {
					return
				}
				view.Scroll(float32(size.w)/2, float32(size.h)/2, 0, 140)
				view.Frame()
			}
			t.Fatalf("max_lines field never became reachable above the action bar (top=%v) at %dx%d: %q", barTop, size.w, size.h, view.Texts())
		})
	}
}

func TestUIConfigStatusPrompts(t *testing.T) {
	// Local validation gets its own badge and locate action without saving.
	m, f := phaseBFixture(t, store.DefaultConfig())
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubPolling)
	view := ui.NewTester(m.View, 1180, 900)
	m.cfgForm.Concurrency = "-2"
	m.stageConfigEdit()
	view.Frame()
	clickConfigApply(t, m, view)
	view.Frame()
	if f.saveCalls != 0 || !view.HasText(m.Text("cfgStateValidation")) || !view.HasText(m.Text("cfgLocate")) ||
		view.HasText(m.Text("cfgStatePartial")) || view.HasText(m.Text("cfgStateConflict")) {
		t.Fatalf("validation status wrong: %q", view.Texts())
	}

	// A daemon write failure is distinct from local validation.
	m, f = phaseBFixture(t, store.DefaultConfig())
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubPolling)
	f.saveErr = errors.New("settings save rejected")
	view = ui.NewTester(m.View, 1180, 900)
	m.cfgForm.Concurrency = "3"
	m.stageConfigEdit()
	done := make(chan struct{}, 4)
	m.Redraw = func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}
	clickConfigApply(t, m, view)
	waitPhaseB(t, func() bool { return m.configApplyError() != nil })
	view.Frame()
	if !view.HasText(m.Text("cfgStatePartial")) ||
		!view.HasText(fmt.Sprintf(m.Text("cfgApplyFailed"), "settings save rejected")) ||
		view.HasText(m.Text("cfgStateValidation")) || !view.HasText(m.Text("cfgApplyChanges")) {
		t.Fatalf("partial failure status wrong: %q", view.Texts())
	}

	// A daemon HTTP 400 validation rejection is still a validation error.
	m, f = phaseBFixture(t, store.DefaultConfig())
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubPolling)
	f.saveErr = &api.Error{Status: http.StatusBadRequest, Message: "invalid concurrency"}
	view = ui.NewTester(m.View, 1180, 900)
	m.cfgForm.Concurrency = "3"
	m.stageConfigEdit()
	m.Redraw = func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}
	clickConfigApply(t, m, view)
	waitPhaseB(t, func() bool { return m.configApplyError() != nil })
	view.Frame()
	if !view.HasText(m.Text("cfgStateValidation")) || view.HasText(m.Text("cfgStatePartial")) ||
		view.HasText(m.Text("cfgStateConflict")) ||
		!view.HasText(fmt.Sprintf(m.Text("cfgApplyFailed"), "invalid concurrency")) {
		t.Fatalf("HTTP 400 validation status wrong: %q", view.Texts())
	}
}

func TestUIConfigChangeObjectMapping(t *testing.T) {
	m, _ := phaseBFixture(t, store.DefaultConfig())
	cases := map[string]string{
		"model": m.Text("cfgObjectModel"), "models": m.Text("cfgObjectModel"),
		"effort": m.Text("cfgObjectReview"), "plan": m.Text("cfgObjectReview"), "intensity": m.Text("cfgObjectReview"),
		"timeout": m.Text("cfgObjectReview"), "idle_timeout": m.Text("cfgObjectReview"), "max_lines": m.Text("cfgObjectReview"),
		"concurrency": m.Text("subPolling"), "worker_concurrency": m.Text("subPolling"), "watch.interval": m.Text("subPolling"), "watch.debounce": m.Text("subPolling"),
		"watch.job_timeout": m.Text("subPolling"), "watch.limits.per_hour": m.Text("subPolling"),
		"watch.limits.per_day": m.Text("subPolling"), "watch.limits.tokens_per_day": m.Text("subPolling"),
		"watch.wait_for_checks": m.Text("subPolling"),
		"watch.auto_post":       m.Text("cfgObjectPublish"), "labels.approved": m.Text("cfgObjectPublish"),
		"inline_min_severity": m.Text("cfgObjectPublish"),
		"watch.owners":        m.Text("cfgReposSec"), "watch.authors": m.Text("cfgReposSec"), "watch.who": m.Text("cfgReposSec"),
		"language": m.Text("cfgObjectGeneral"), "logs.keep_days": m.Text("cfgObjectGeneral"),
		"providers": m.Text("cfgProvSec"), "people": m.Text("cfgPeopleSec"), "pools": m.Text("poolsSectionTitle"),
		"routes": m.Text("routesTab"), "repos": m.Text("cfgReposSec"),
	}
	for key, want := range cases {
		if got := m.configChangeObject(key); got != want {
			t.Errorf("configChangeObject(%q) = %q, want %q", key, got, want)
		}
	}
}

func TestUIConfigLocateBuiltinProviderAdvanced(t *testing.T) {
	for _, tc := range []struct {
		name      string
		keySource string
		wantFocus bool
	}{
		{"editable", "env", true},
		{"keyring read-only", "keyring", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := store.DefaultConfig()
			cfg.Providers = []store.ProviderConfig{providerTemplates[1]}
			cfg.Model = "openai/gpt-5"
			m, f := phaseBFixture(t, cfg)
			f.providerStatuses = []api.ProviderStatus{{
				Name: "openai", Protocol: llm.ProtocolOpenAIResponses, BaseURL: cfg.Providers[0].BaseURL,
				KeySource: tc.keySource, APIKeyEnv: "OPENAI_API_KEY", EnvSet: true,
			}}
			m.ensureProviderStatuses()
			waitPhaseB(t, func() bool { return m.providerStatusReady() })
			m.SetActivePage(PageRepos)
			view := ui.NewTester(m.View, 1180, 900)
			view.Frame()
			if m.providerDetailTarget.Name != "" {
				t.Fatal("builtin detail panel should not be mounted before locate")
			}
			m.jumpToConfigField("provider.url.openai")
			view.Frame()
			if m.ActivePage() != PageConfig || m.ConfigSubPage() != ConfigSubModel ||
				m.selectedProvider != "openai" || !m.providerDetailAdvanced ||
				m.providerDetailTarget != cfg.Providers[0] || m.focusConfigKey != "" {
				t.Fatalf("builtin locate state: page=%d sub=%d selected=%q advanced=%v target=%+v focus=%q",
					m.ActivePage(), m.ConfigSubPage(), m.selectedProvider, m.providerDetailAdvanced, m.providerDetailTarget, m.focusConfigKey)
			}
			if tc.wantFocus && !focusedTextField(view) {
				t.Fatalf("editable builtin provider URL did not receive focus: %q", view.Texts())
			}
			if !tc.wantFocus && focusedTextField(view) {
				t.Fatalf("read-only builtin provider kept focus: %q", view.Texts())
			}
		})
	}
}

func TestUIConfigNarrowErrorStatesReachable(t *testing.T) {
	size := baselineSize{name: "narrow", w: 360, h: 550}
	t.Run("validation", func(t *testing.T) {
		m, f := phaseBFixture(t, store.DefaultConfig())
		m.SetActivePage(PageConfig)
		m.SetConfigSubPage(ConfigSubPolling)
		m.cfgForm.Concurrency = "-2"
		m.stageConfigEdit()
		view := ui.NewTester(m.View, size.w, size.h)
		view.Frame()
		clickConfigApply(t, m, view)
		view.Frame()
		if f.saveCalls != 0 || !view.HasText(m.Text("cfgStateValidation")) ||
			!view.HasText(fmt.Sprintf(m.Text("cfgApplyFailed"), "invalid concurrency \"-2\": expected a non-negative integer")) ||
			!view.HasText(m.Text("cfgLocate")) {
			t.Fatalf("narrow validation state wrong: %q", view.Texts())
		}
		baselineNoOverflow(t, view, size)
		if err := view.Click(m.Text("cfgLocate")); err != nil {
			t.Fatalf("narrow locate action unreachable: %v", err)
		}
		view.Frame()
	})
	t.Run("conflict", func(t *testing.T) {
		m, f, _ := newCrossPageModel(t)
		m.SetActivePage(PageConfig)
		m.SetConfigSubPage(ConfigSubPolling)
		m.cfgForm.Concurrency = "3"
		m.stageConfigEdit()
		f.setServer("r2", nil, nil)
		view := ui.NewTester(m.View, size.w, size.h)
		view.Frame()
		if err := view.Click(m.Text("cfgApplyChanges")); err != nil {
			t.Fatalf("narrow apply action unreachable: %v", err)
		}
		waitPhaseB(t, func() bool {
			_, conflicts := f.counts()
			return conflicts == 1 && m.configApplyError() != nil
		})
		view.Frame()
		if !view.HasText(m.Text("cfgStateConflict")) || !view.HasText(m.Text("cfgApplyConflict")) ||
			!view.HasText(m.Text("cfgReload")) {
			t.Fatalf("narrow conflict state wrong: %q", view.Texts())
		}
		baselineNoOverflow(t, view, size)
		if err := view.Click(m.Text("cfgReload")); err != nil {
			t.Fatalf("narrow reload action unreachable: %v", err)
		}
		view.Frame()
		if !m.confirmReload {
			t.Fatal("narrow reload action did not open the controlled reload confirmation")
		}
	})
}

func TestUIConfigLocateJumpsByFieldType(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "svc", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1"}}
	cfg.Repos = []store.RepoConfig{{Name: "acme/app", WatchMode: store.RepoWatchInclude}}
	cfg.Watch.Owners = []string{"acme"}
	m, f := phaseBFixture(t, cfg)
	f.providerStatuses = []api.ProviderStatus{{Name: "svc", Protocol: llm.ProtocolOpenAIResponses, BaseURL: cfg.Providers[0].BaseURL, KeySource: "none"}}
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubModel)
	view := ui.NewTester(m.View, 1180, 900)
	view.Frame()
	waitPhaseB(t, func() bool { return m.providerStatusReady() })

	for _, tc := range []struct {
		key        string
		page, sub  int
		check      func() bool
		needsFocus bool
		prepare    func()
	}{
		{"watch.authors", PageRepos, -1, func() bool { return m.repoTab == reposRoutes }, false, nil},
		{"watch.owners", PageRepos, -1, func() bool { return m.repoTab == reposList && m.autoDiscoveryOpen }, true, nil},
		{"repos.acme/app.timeout", PageRepos, -1, func() bool {
			return m.IsExpanded("repo-advanced:acme/app:resources") && m.repoQuery == "acme/app"
		}, true, nil},
		{"provider.url.svc", PageConfig, ConfigSubModel, func() bool {
			return m.selectedProvider == "svc" && !m.customProvOpen && m.providerAddKey == "" && m.providerDetailAdvanced
		}, true, func() {
			m.customProvOpen = true
			m.providerAddKey = "do-not-keep"
		}},
		{"watch.job_timeout", PageConfig, ConfigSubPolling, func() bool { return m.advPollingOpen }, true, nil},
		{"logs.keep_days", PageConfig, ConfigSubUI, func() bool { return true }, true, nil},
		{"idle_timeout", PageConfig, ConfigSubReview, func() bool { return m.advReviewOpen }, true, nil},
	} {
		t.Run(tc.key, func(t *testing.T) {
			m.SetActivePage(PageWorkbench)
			m.focusConfigKey = ""
			if tc.prepare != nil {
				tc.prepare()
			}
			m.jumpToConfigField(tc.key)
			view.Frame()
			if m.ActivePage() != tc.page || tc.sub >= 0 && m.ConfigSubPage() != tc.sub || !tc.check() {
				t.Fatalf("locate %s landed page=%d sub=%d check=%v", tc.key, m.ActivePage(), m.ConfigSubPage(), tc.check())
			}
			if m.focusConfigKey != "" {
				t.Fatalf("locate %s did not consume its one-shot focus: %q", tc.key, m.focusConfigKey)
			}
			modeLabel := map[string]string{"watch.job_timeout": "qJobTimeout", "logs.keep_days": "qKeepDays", "idle_timeout": "qIdleTimeout"}[tc.key]
			if modeLabel != "" {
				want := m.Text(modeLabel) + ": " + m.Text("limitFollowDefault")
				for _, a := range view.AccessAll() {
					if a.Role == ui.RoleButton && a.Name == want && a.Focused {
						return
					}
				}
				t.Fatalf("locate %s did not focus source %q", tc.key, want)
			}
			if tc.needsFocus && !focusedTextField(view) {
				t.Fatalf("locate %s left no focused editor: %q", tc.key, view.Texts())
			}
		})
	}
}

func focusedTextField(view *ui.Tester) bool {
	for _, a := range view.AccessAll() {
		if a.Role == ui.RoleTextField && a.Focused {
			return true
		}
	}
	return false
}

func fieldAccess(view *ui.Tester, placeholder string) (ui.AccessInfo, bool) {
	for _, a := range view.AccessAll() {
		if a.Role == ui.RoleTextField && (a.Placeholder == placeholder || strings.Contains(a.Name, placeholder)) {
			return a, true
		}
	}
	return ui.AccessInfo{}, false
}

func TestUIConfigSavingRejectsRepeatClick(t *testing.T) {
	saving, proceed := make(chan struct{}), make(chan struct{})
	cfg := store.DefaultConfig()
	f := &revisionClient{fakeClient: fakeClient{status: api.Status{Language: "zh", APIVersion: api.APIVersion}, cfg: cfg, hasCfg: true}, revision: "initial"}
	m := NewModel(f)
	m.SetWindowVisible(true)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubPolling)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	// Block the first save inside SaveConfig so the bar stays in progress.
	f.saving, f.proceed = saving, proceed
	f.revision = "initial"
	m.cfgForm.Concurrency = "3"
	m.cfgForm.LogsKeepDays = "30"
	m.stageConfigEdit()
	view := ui.NewTester(m.View, 480, 750)
	view.Frame()
	done := make(chan struct{}, 2)
	m.Redraw = func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}
	if err := view.Click(m.Text("cfgApplyChanges")); err != nil {
		t.Fatal(err)
	}
	waitCrossRedraw(t, m, saving)
	view.Frame()
	if !view.HasText(m.Text("cfgApplying")) || !m.configSaveInFlight() {
		t.Fatalf("saving progress missing: %q", view.Texts())
	}
	// The apply action is disabled and a second click cannot start another save.
	seq := m.cfgSaveSeq
	_ = view.Click(m.Text("cfgApplyChanges"))
	if m.cfgSaveSeq != seq {
		t.Fatal("repeated click started another save")
	}
	close(proceed)
	waitPhaseB(t, func() bool { return !m.configSaveInFlight() })
	view.Frame()
	if !view.HasText(m.Text("cfgApplied")) || !slices.Contains(view.Texts(), m.Text("cfgApplied")) {
		t.Fatalf("success status missing after save: %q", view.Texts())
	}
}
