package tray

import (
	"context"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func setupTestStep(t *testing.T, steps []setupStep, key string) setupStep {
	t.Helper()
	for _, step := range steps {
		if step.Key == key {
			return step
		}
	}
	t.Fatalf("setup step %s missing", key)
	return setupStep{}
}

func passingDoctorResults() []store.DoctorResult {
	return []store.DoctorResult{{Provider: "auto", Model: "grok-4.7", Protocol: "openai-responses", SystemOK: true, ToolsOK: true, CacheOK: true}}
}

func TestSetupStepsStates(t *testing.T) {
	base := func() (*Model, api.ConfigSnapshot, api.Status, []repoRow) {
		m := NewModel(&fakeClient{})
		m.metrics = api.Metrics{Doctor: passingDoctorResults()}
		cfg := api.ConfigSnapshot{
			Config:           store.Config{Model: "auto/grok-4.7", Providers: []store.ProviderConfig{{Name: "auto"}}},
			ActiveGitHubUser: "octocat",
		}
		status := api.Status{Health: &api.DaemonHealth{}}
		rows := []repoRow{{Name: "o/r", Watched: true}}
		return m, cfg, status, rows
	}

	t.Run("all done", func(t *testing.T) {
		m, cfg, status, rows := base()
		steps := m.setupSteps(true, cfg, status, rows)
		if len(steps) != 5 {
			t.Fatalf("steps=%d, want 5", len(steps))
		}
		for _, step := range steps {
			if !step.Done || step.Pending {
				t.Fatalf("%s done=%v pending=%v, want done", step.Key, step.Done, step.Pending)
			}
		}
		if setupTestStep(t, steps, "setupConnect").Go != suggestNone ||
			setupTestStep(t, steps, "setupModel").Go != suggestModel ||
			setupTestStep(t, steps, "setupDoctor").Go != suggestModel ||
			setupTestStep(t, steps, "setupGitHub").Go != suggestPublish ||
			setupTestStep(t, steps, "setupRepo").Go != suggestRepos {
			t.Fatalf("unexpected suggestions: %#v", steps)
		}
	})

	t.Run("offline service", func(t *testing.T) {
		m, cfg, status, rows := base()
		step := setupTestStep(t, m.setupSteps(false, cfg, status, rows), "setupConnect")
		if step.Done || step.Pending {
			t.Fatalf("offline connect done=%v pending=%v", step.Done, step.Pending)
		}
	})

	t.Run("model missing and effective fallback", func(t *testing.T) {
		m, cfg, status, rows := base()
		cfg.Config.Model = ""
		step := setupTestStep(t, m.setupSteps(true, cfg, status, rows), "setupModel")
		if step.Done {
			t.Fatal("empty model marked done")
		}
		m.effectiveSettings = map[string]store.EffectiveSetting{"model": {Key: "model", Value: "auto/grok-4.7"}}
		step = setupTestStep(t, m.setupSteps(true, cfg, status, rows), "setupModel")
		if !step.Done {
			t.Fatal("effective model fallback not marked done")
		}
	})

	t.Run("doctor pending failed and passing", func(t *testing.T) {
		m, cfg, status, rows := base()
		m.metrics = api.Metrics{}
		step := setupTestStep(t, m.setupSteps(true, cfg, status, rows), "setupDoctor")
		if step.Done || !step.Pending {
			t.Fatalf("no doctor results done=%v pending=%v, want pending", step.Done, step.Pending)
		}

		m.metrics = api.Metrics{Doctor: []store.DoctorResult{
			{Provider: "auto", Model: "grok-4.7", Protocol: "anthropic", SystemOK: false, ToolsOK: true, CacheOK: false},
			{Provider: "auto", Model: "grok-4.7", Protocol: "openai-responses", SystemOK: true, ToolsOK: true, CacheOK: true},
			{Provider: "magpie", Model: "other/model", Protocol: "openai-chat", SystemOK: false, ToolsOK: false, CacheOK: false},
		}}
		step = setupTestStep(t, m.setupSteps(true, cfg, status, rows), "setupDoctor")
		if !step.Done || step.Pending {
			t.Fatalf("active model with one passing protocol done=%v pending=%v, want done", step.Done, step.Pending)
		}

		m.metrics = api.Metrics{Doctor: []store.DoctorResult{
			{Provider: "magpie", Model: "other/model", Protocol: "openai-chat", SystemOK: false, ToolsOK: false, CacheOK: false},
		}}
		step = setupTestStep(t, m.setupSteps(true, cfg, status, rows), "setupDoctor")
		if step.Done || !step.Pending {
			t.Fatalf("unprobed active model with unrelated failure done=%v pending=%v, want pending", step.Done, step.Pending)
		}

		m.metrics = api.Metrics{Doctor: []store.DoctorResult{
			{Provider: "auto", Model: "grok-4.7", Protocol: "openai-responses", SystemOK: true, ToolsOK: false, CacheOK: true},
		}}
		step = setupTestStep(t, m.setupSteps(true, cfg, status, rows), "setupDoctor")
		if step.Done || step.Pending {
			t.Fatalf("failed active model doctor done=%v pending=%v, want not done", step.Done, step.Pending)
		}

		cfg.Config.Model = "//klarkxy/deepseek-v4.1-flash"
		m.metrics = api.Metrics{Doctor: []store.DoctorResult{
			{Provider: "magpie", Model: "klarkxy/deepseek-v4.1-flash", Protocol: "anthropic", SystemOK: false, ToolsOK: true, CacheOK: false},
			{Provider: "magpie", Model: "klarkxy/deepseek-v4.1-flash", Protocol: "openai-responses", SystemOK: true, ToolsOK: true, CacheOK: true},
		}}
		step = setupTestStep(t, m.setupSteps(true, cfg, status, rows), "setupDoctor")
		if !step.Done || step.Pending {
			t.Fatalf("double-slash model doctor done=%v pending=%v, want done", step.Done, step.Pending)
		}

		m.metrics = api.Metrics{DoctorError: "probe failed"}
		step = setupTestStep(t, m.setupSteps(true, cfg, status, rows), "setupDoctor")
		if step.Done || step.Pending {
			t.Fatalf("doctor error done=%v pending=%v", step.Done, step.Pending)
		}
	})

	t.Run("github identity", func(t *testing.T) {
		m, cfg, status, rows := base()
		cfg.ActiveGitHubUser = ""
		step := setupTestStep(t, m.setupSteps(true, cfg, status, rows), "setupGitHub")
		if step.Done || !step.Pending {
			t.Fatalf("default credentials online without poll done=%v pending=%v, want pending", step.Done, step.Pending)
		}
		now := time.Now()
		status.Health.LastSuccessfulPollAt = &now
		step = setupTestStep(t, m.setupSteps(true, cfg, status, rows), "setupGitHub")
		if !step.Done || step.Pending {
			t.Fatalf("default credentials after successful poll done=%v pending=%v, want done", step.Done, step.Pending)
		}
		step = setupTestStep(t, m.setupSteps(false, cfg, status, rows), "setupGitHub")
		if step.Done || step.Pending {
			t.Fatalf("offline default credentials done=%v pending=%v, want not done", step.Done, step.Pending)
		}
		cfg.ActiveGitHubUser = "octocat"
		status.Health.PollSummary = &api.PollSummary{FailureKind: "identity"}
		step = setupTestStep(t, m.setupSteps(true, cfg, status, rows), "setupGitHub")
		if step.Done || step.Pending {
			t.Fatal("identity failure marked done or pending")
		}
	})

	t.Run("watched repository", func(t *testing.T) {
		m, cfg, status, rows := base()
		rows[0].Watched = false
		step := setupTestStep(t, m.setupSteps(true, cfg, status, rows), "setupRepo")
		if step.Done {
			t.Fatal("unwatched rows marked done")
		}
		cfg.Config.Watch.Owners = []string{"klarkxy"}
		step = setupTestStep(t, m.setupSteps(true, cfg, status, nil), "setupRepo")
		if step.Done {
			t.Fatal("unsynced owners marked done")
		}
		m.discovery.inventory.State = "complete"
		step = setupTestStep(t, m.setupSteps(true, cfg, status, nil), "setupRepo")
		if !step.Done {
			t.Fatal("a confirmed empty listing should complete setup")
		}
	})
}

func TestSetupChecklistHiddenWhenAllDone(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Model = "auto/grok-4.7"
	cfg.Providers = []store.ProviderConfig{{Name: "auto"}}
	cfg.Repos = []store.RepoConfig{{Name: "o/r", WatchMode: store.RepoWatchInclude}}
	f := &fakeClient{cfg: cfg, hasCfg: true}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.configSnap.ActiveGitHubUser = "octocat"
	m.metrics = api.Metrics{Doctor: passingDoctorResults()}

	tester := ui.NewTester(func(c *ui.Context) { m.sidebarInbox(c, nil, nil, m.setupGuide()) }, 420, 360)
	if tester.HasText("初始配置") {
		t.Fatal("setup checklist visible when every step is done")
	}
	if !tester.HasText("暂无待处理事项") {
		t.Fatal("empty inbox missing")
	}
}

func TestSetupChecklistRendersAndNavigates(t *testing.T) {
	cfg := store.DefaultConfig()
	f := &fakeClient{cfg: cfg, hasCfg: true}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.SetActivePage(PageWorkbench)
	tester := ui.NewTester(m.View, 480, 750)
	for _, key := range []string{"setupTitle", "setupModelTitle", "setupScopeTitle", "setupPublishTitle", "setupManual", "setupPicker", "setupKeepLocal", "setupStatePending", "setupStateNotDone"} {
		text := m.Text(key)
		if !tester.HasText(text) {
			t.Fatalf("setup guide missing %q", text)
		}
	}
	if err := tester.Click(m.Text("suggestModel")); err != nil {
		t.Fatalf("click model suggestion: %v", err)
	}
	if m.ActivePage() != PageConfig || m.ConfigSubPage() != ConfigSubModel {
		t.Fatalf("model suggestion page/subpage = %v/%v", m.ActivePage(), m.ConfigSubPage())
	}
}

func TestSetupChecklistPublishAndRepoNavigation(t *testing.T) {
	for _, tc := range []struct {
		name string
		want string
		page int
		sub  int
	}{
		{"publish", "setupPosting", PageConfig, ConfigSubPublish},
		{"repos", "setupPicker", PageRepos, ConfigSubModel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeClient{cfg: store.DefaultConfig(), hasCfg: true}
			m := NewModel(f)
			if _, err := m.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			m.SetActivePage(PageWorkbench)
			tester := ui.NewTester(m.View, 480, 750)
			if err := tester.Click(m.Text(tc.want)); err != nil {
				t.Fatalf("click %q: %v", tc.want, err)
			}
			assertSetupReadOnly(t, m, f)
			if tc.page == PageRepos && (!m.manualRepoOpen || len(m.cfgForm.Repos) > 0) {
				t.Fatal("expected empty repository picker")
			}
			if m.ActivePage() != tc.page {
				t.Fatalf("page=%v, want %v", m.ActivePage(), tc.page)
			}
			if tc.page == PageConfig && m.ConfigSubPage() != tc.sub {
				t.Fatalf("config subpage=%v, want %v", m.ConfigSubPage(), tc.sub)
			}
		})
	}
}
