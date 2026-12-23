package tray

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/store"
)

func stopFixture(t *testing.T) (*Model, *fakeClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.Watch.AutoPost = true
	cfg.Watch.Authors = []string{}
	cfg.Watch.Limits.PerHour = 12
	cfg.Model = "base"
	cfg.Repos = []store.RepoConfig{{Name: "example/test", Model: "saved-model", WatchMode: store.RepoWatchInclude}}
	m, f := phaseBFixture(t, cfg)
	m.SetConfigSubPage(ConfigSubPublish)
	return m, f
}

func TestStopAutoPostRetainsInvalidAndConcurrentEdits(t *testing.T) {
	m, f := stopFixture(t)
	before := f.cfgSnapshot()
	saving, proceed := make(chan struct{}), make(chan struct{})
	c := &revisionClient{fakeClient: fakeClient{cfg: before, hasCfg: true, status: f.status}, revision: "current", saving: saving, proceed: proceed}
	m.client = c
	m.cfgForm.LimitPerHour = "99"
	m.cfgForm.Repos[0].Model = ""
	m.stageConfigEdit()
	view := ui.NewTester(m.View, 1180, 800)
	if err := view.Click(m.Text("cfgStopAutoPost")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-saving:
	case <-time.After(3 * time.Second):
		t.Fatal("save never started")
	}
	view.Frame()
	if !view.HasText(m.Text("topAutoPostOn")) || !view.HasText(m.Text("cfgAutoPostSaving")) || !m.cfgForm.WatchAutoPost || m.prepareStopAutoPost() != nil {
		t.Fatal("stop acknowledged early or allowed duplicate submit")
	}
	if err := m.prepareConfigSave(before, "current")(t.Context()); !errors.Is(err, store.ErrConfigConflict) {
		t.Fatalf("stale ordinary write: %v", err)
	}
	m.cfgForm.LimitPerDay = "25"
	m.stageConfigEdit()
	close(proceed)
	waitPhaseB(t, func() bool { view.Frame(); return !m.configSaveInFlight() && !m.cfgBase.Watch.AutoPost })
	expected := before
	expected.Watch.AutoPost = false
	if !reflect.DeepEqual(c.cfgSnapshot(), expected) || m.cfgRevision != "base" || !reflect.DeepEqual(m.cfgBase, expected) {
		t.Fatal("stop changed something besides watch.auto_post, or failed to adopt the new revision")
	}
	if m.cfgForm.WatchAutoPost || !m.cfgDirty || m.cfgForm.LimitPerHour != "99" || m.cfgForm.LimitPerDay != "25" || m.cfgForm.Repos[0].Model != "" || view.HasText(m.Text("cfgApplied")) {
		t.Fatal("lost draft or implied it had been applied")
	}
	m.cfgForm.Repos[0].Model = "updated-model"
	m.stageConfigEdit()
	m.saveForm()
	waitPhaseB(t, func() bool { return !m.configSaveInFlight() })
	m.syncConfigFormUI()
	saved := c.cfgSnapshot()
	if saved.Watch.AutoPost || saved.Watch.Limits.PerHour != 99 || saved.Watch.Limits.PerDay != 25 || saved.Repos[0].Model != "updated-model" || c.postCalls != 0 {
		t.Fatal("subsequent Apply lost edits, re-enabled auto-post or sent a post")
	}
}

func TestStopAutoPostFailureAndRetry(t *testing.T) {
	for _, err := range []error{store.ErrConfigConflict, api.ErrNotRunning, store.ErrInvalidConfig, errors.New("write failed")} {
		t.Run(err.Error(), func(t *testing.T) {
			m, f := stopFixture(t)
			m.cfgForm.LimitPerHour = "23"
			m.stageConfigEdit()
			f.saveErr = err
			if got := m.prepareStopAutoPost()(t.Context()); !errors.Is(got, err) {
				t.Fatalf("got %v", got)
			}
			view := ui.NewTester(m.View, 900, 850)
			if !view.HasText(m.Text("cfgReload")) || !view.HasText(m.Text("topAutoPostOn")) || !m.cfgForm.WatchAutoPost || !m.cfgDirty || !f.cfgSnapshot().Watch.AutoPost || m.configApplyError() != nil {
				t.Fatal("failure lost original state, recovery path or independent draft")
			}
			f.saveErr = nil
			if err := view.Click(m.Text("cfgStopAutoPost")); err != nil {
				t.Fatal(err)
			}
			waitPhaseB(t, func() bool { view.Frame(); return !m.configSaveInFlight() && !m.cfgForm.WatchAutoPost })
			if m.cfgForm.LimitPerHour != "23" || !m.cfgDirty || f.cfgSnapshot().Watch.Limits.PerHour != 12 || f.cfgSnapshot().Watch.AutoPost {
				t.Fatal("retry saved unrelated changes")
			}
		})
	}
}

func TestStopAutoPostPreconditionsAndLegacy(t *testing.T) {
	for _, scenario := range []string{"unknown", "repair", "offline", "stale", "missing", "provider-key", "provider-sync", "legacy", "unsupported"} {
		t.Run(scenario, func(t *testing.T) {
			m, f := stopFixture(t)
			switch scenario {
			case "unknown":
				m.unknownConfigKeys = []store.UnknownKey{{Path: "future.flag"}}
			case "repair":
				m.configRepair = true
				m.cfgRecovery = true
			case "offline":
				m.configConnectionErr = api.ErrNotRunning
			case "stale":
				m.configSnap.Revision = "changed"
			case "missing":
				m.configSnap.Revision = ""
				m.cfgRevision = ""
			case "provider-key":
				m.providerAddingName = "new"
			case "provider-sync":
				m.providerAddLastName = "new"
				m.pendingCfg = &pendingConfig{saved: true}
			case "legacy":
				m.status.APIVersion = 1
			case "unsupported":
				f.saveErr = &api.Error{Status: http.StatusNotFound, Message: "unsupported"}
				if err := m.prepareStopAutoPost()(t.Context()); err == nil {
					t.Fatal("service refused the save")
				}
			}
			if scenario == "legacy" || scenario == "unsupported" {
				view := ui.NewTester(m.View, 900, 760)
				if !view.HasText(m.Text("cfgStopAutoPostLegacy")) || view.HasText(m.Text("cfgStopAutoPost")) {
					t.Fatal("old service should explicitly fall back to Apply")
				}
				if err := view.Click(m.Text("cfgAutoPost")); err != nil {
					t.Fatal(err)
				}
				view.Frame()
				if !view.HasText(m.Text("cfgAutoPostPendingOff")) || !m.cfgDirty || m.cfgForm.WatchAutoPost {
					t.Fatal("legacy change not staged")
				}
			} else if m.prepareStopAutoPost() != nil {
				t.Fatal("unsafe baseline permitted write")
			}
			if !f.cfgSnapshot().Watch.AutoPost || len(f.actionOrderSnapshot()) != 0 {
				t.Fatal("changed configuration")
			}
		})
	}
}

func TestStopAutoPostReenableRequiresFreshConfirmation(t *testing.T) {
	for _, scenario := range []string{"identity", "revision", "inventory"} {
		t.Run(scenario, func(t *testing.T) {
			m, f := stopFixture(t)
			if err := m.prepareStopAutoPost()(t.Context()); err != nil {
				t.Fatal(err)
			}
			// The saved snapshot must be consumed before a stale Apply can be prepared.
			if err := m.prepareConfigSave(m.cfgBase, m.cfgRevision)(t.Context()); !errors.Is(err, store.ErrConfigConflict) {
				t.Fatal("queued stale save after stop")
			}
			m.syncConfigFormUI()
			f.inventory = discoveryF58(false)
			f.githubLogin = f.inventory.Login
			if err := m.prepareAutoPostConfirmation()(t.Context()); err != nil {
				t.Fatal(err)
			}
			if f.cfgSnapshot().Watch.AutoPost {
				t.Fatal("confirmation alone enabled posting")
			}
			switch scenario {
			case "identity":
				f.githubLogin = "another"
			case "revision":
				f.inventory.ConfigRevision = "changed"
			case "inventory":
				f.inventory.InventoryVersion = "changed"
			}
			m.enableAutoPost()
			waitPhaseB(t, func() bool { return m.autoPostState().enableDone })
			if m.autoPostState().enableErr == nil || f.cfgSnapshot().Watch.AutoPost || len(f.actionOrderSnapshot()) != 1 {
				t.Fatal("re-enabled with stale confirmation")
			}
		})
	}
}

type unconfirmedStopClient struct {
	*fakeClient
	reply api.ConfigSnapshot
}

func (c *unconfirmedStopClient) SaveConfig(context.Context, store.Config, string) (api.ConfigSnapshot, error) {
	return c.reply, nil
}

func TestStopAutoPostRejectsUnconfirmedResponse(t *testing.T) {
	for _, reply := range []api.ConfigSnapshot{{}, {Revision: "incomplete"}, {Revision: "previous", Config: store.Config{Watch: store.WatchConfig{AutoPost: true}}}} {
		m, f := stopFixture(t)
		m.client = &unconfirmedStopClient{fakeClient: f, reply: reply}
		if err := m.prepareStopAutoPost()(t.Context()); err == nil {
			t.Fatal("invalid response accepted")
		}
		m.syncConfigFormUI()
		snap, _ := m.ConfigAndMetrics()
		if !snap.Config.Watch.AutoPost || !m.cfgBase.Watch.AutoPost || !m.cfgForm.WatchAutoPost || m.configSaveInFlight() {
			t.Fatal("unconfirmed response updated displayed state")
		}
	}
}

type delayedReadStopClient struct {
	*fakeClient
	started, release chan struct{}
}

func (c *delayedReadStopClient) Config(ctx context.Context) (api.ConfigSnapshot, error) {
	snap, err := c.fakeClient.Config(ctx)
	close(c.started)
	select {
	case <-c.release:
		return snap, err
	case <-ctx.Done():
		return api.ConfigSnapshot{}, ctx.Err()
	}
}

func TestStopAutoPostIgnoresDelayedRead(t *testing.T) {
	m, f := stopFixture(t)
	c := &delayedReadStopClient{fakeClient: f, started: make(chan struct{}), release: make(chan struct{})}
	m.client = c
	done := make(chan error, 1)
	go func() { _, err := m.Refresh(t.Context()); done <- err }()
	select {
	case <-c.started:
	case <-time.After(3 * time.Second):
		t.Fatal("read did not start")
	}
	if err := m.prepareStopAutoPost()(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	close(c.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	snapshot, _ := m.ConfigAndMetrics()
	if snapshot.Config.Watch.AutoPost || m.cfgForm.WatchAutoPost || m.cfgBase.Watch.AutoPost {
		t.Fatal("pre-save read re-enabled auto-post")
	}
}

func TestStopAutoPostStagesWithRepairs(t *testing.T) {
	for _, scenario := range []string{"issue", "repair", "unknown"} {
		t.Run(scenario, func(t *testing.T) {
			m, f := stopFixture(t)
			var reason string
			switch scenario {
			case "issue":
				reason = "watch.owners[0]"
				m.cfgBase.Watch.Owners = []string{"@invalid"}
				m.cfgForm = newConfigForm(m.cfgBase)
				m.configSnap.Config = m.cfgBase
				m.configSnap.Issues = store.ConfigIssues(m.cfgBase)
			case "repair":
				reason = "invalid idle_timeout"
				m.configRepair, m.cfgRecovery = true, true
				m.refresh.config.record(&api.Error{Status: http.StatusBadRequest, Message: reason})
			case "unknown":
				reason = "future.flag"
				m.unknownConfigKeys = []store.UnknownKey{{Path: reason}}
			}
			if m.prepareStopAutoPost() != nil || errors.Is(m.stopAutoPostErr, store.ErrConfigConflict) {
				t.Fatal("allowed independent write or reported a spurious revision conflict")
			}
			view := ui.NewTester(m.View, 1040, 1050)
			if view.HasText(m.Text("cfgStopAutoPost")) || !strings.Contains(strings.Join(view.Texts(), " "), reason) {
				t.Fatalf("missing blocker: %v", view.Texts())
			}
			if err := view.Click(m.Text("cfgAutoPost")); err != nil {
				t.Fatal(err)
			}
			view.Frame()
			if !view.HasText(m.Text("cfgAutoPostPendingOff")) || !m.cfgDirty || m.cfgForm.WatchAutoPost || !f.cfgSnapshot().Watch.AutoPost || len(f.actionOrderSnapshot()) != 0 {
				t.Fatal("must stage without saving or claiming auto-post has stopped")
			}
			if scenario == "unknown" {
				// Only a compatible file/service can permit a typed save.
				return
			}
			if scenario == "issue" {
				m.cfgForm.WatchOwners = "example"
				m.cfgForm.ConfirmOwnerRepair = true
				m.stageConfigEdit()
			}
			label := "cfgApplyChanges"
			if scenario == "repair" {
				label = "cfgSaveRepair"
			}
			if err := view.Click(m.Text(label)); err != nil {
				t.Fatal(err)
			}
			waitPhaseB(t, func() bool { return !m.configSaveInFlight() })
			if f.cfgSnapshot().Watch.AutoPost || len(f.actionOrderSnapshot()) != 1 {
				t.Fatalf("repair must also stop auto-post: %v", m.configApplyError())
			}
		})
	}
}

func TestStopAutoPostHTTPNormalization(t *testing.T) {
	h := enginetest.New(t, enginetest.Options{})
	cfg := store.DefaultConfig()
	cfg.Watch.AutoPost = true
	cfg.Watch.Authors = []string{}
	cfg.Repos = []store.RepoConfig{{Name: " Acme/R ", WatchMode: store.RepoWatchInclude}}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	_, stop, err := api.ListenIn(t.Context(), api.NewServer(api.Backend{Engine: h.Engine}), "", dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	c, err := api.DiscoverIn(dir)
	if err != nil {
		t.Fatal(err)
	}
	m := NewModel(c)
	m.status.APIVersion = api.APIVersion
	if err := m.prepareConfigReload()(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	before := m.cfgBase
	revision := m.cfgRevision
	// These optional empty collections vanish from the v2 request on encoding.
	m.cfgBase.Watch.Owners = []string{}
	m.cfgBase.Pools = map[string]store.PoolConfig{}
	m.cfgForm.LimitPerHour = "23"
	m.stageConfigEdit()
	if err := m.prepareStopAutoPost()(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	got, rev, err := store.LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	if got.Watch.AutoPost || got.AnyAutoPostEnabled() || got.Watch.Limits.PerHour != cfg.Watch.Limits.PerHour ||
		len(got.Repos) != 1 || got.Repos[0].Name != "Acme/R" {
		t.Fatal("expected only the stop and v2 repository normalization on disk")
	}
	if m.cfgRevision != rev || rev == revision || m.cfgBase.Watch.AutoPost || m.cfgForm.WatchAutoPost ||
		m.cfgForm.LimitPerHour != "23" || !m.cfgDirty || before.Repos[0].Name != " Acme/R " {
		t.Fatal("did not rebase the normalized stop independently of the live draft")
	}
	next, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.prepareConfigSave(next, m.cfgRevision)(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, err := store.LoadConfig(); err != nil || got.Watch.AutoPost || got.Watch.Limits.PerHour != 23 {
		t.Fatalf("subsequent Apply failed: %v", err)
	}
}

func TestStopAutoPostRejectsChangedPolicyAndStaleActiveRevision(t *testing.T) {
	m, _ := stopFixture(t)
	want := m.cfgBase
	want.Watch.AutoPost = false
	reply := api.ConfigSnapshot{Revision: "new", ActiveRevision: "old", Config: want}
	if confirmsAutoPostStop(reply, want) {
		t.Fatal("accepted inactive revision")
	}
	reply.ActiveRevision = reply.Revision
	reply.Config.Routes = []store.RouteConfig{{Name: "changed", Action: store.RouteActionSkip}}
	if confirmsAutoPostStop(reply, want) {
		t.Fatal("accepted changed routes policy")
	}
}

func TestStopAutoPostWaitsForExplicitReload(t *testing.T) {
	m, f := stopFixture(t)
	reload := m.prepareConfigReload()
	if m.prepareStopAutoPost() != nil {
		t.Fatal("queued stop behind an outstanding reload")
	}
	if err := reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	if err := m.prepareStopAutoPost()(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.cfgSnapshot().Watch.AutoPost {
		t.Fatal("stop still blocked after reload")
	}
}

func TestLegacyConfigNoticesDoNotBlockSaveOrAutoPost(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Model = "base"
	cfg.Watch.AutoPost = true
	cfg.Watch.Authors = []string{}
	cfg.Watch.Limits.PerHour = 12
	cfg.Repos = []store.RepoConfig{{Name: "example/test", Model: "saved-model", WatchMode: store.RepoWatchInclude}}
	f := &fakeClient{status: api.Status{Language: "zh", APIVersion: api.APIVersion}, cfg: cfg, hasCfg: true}
	f.effective = api.EffectiveConfig{Notices: []store.ConfigNotice{
		{Field: "repos[2]", Code: store.NoticeLegacyPathOnlyRepo, Value: "D:/legacy"},
		{Field: "routes[0].repos[1]", Code: store.NoticeRoutePathPattern, Value: "D:/workspace/x"},
	}}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := m.ConfigNotices(); len(got) != 2 || got[0].Code != store.NoticeLegacyPathOnlyRepo || got[1].Code != store.NoticeRoutePathPattern {
		t.Fatalf("notices = %#v", got)
	}
	m.SetActivePage(PageRepos)
	view := ui.NewTester(m.View, 1180, 900)
	folded := fmt.Sprintf(m.Text("legacyNoticesFold"), 2)
	if !view.HasText(folded) || view.HasText(fmt.Sprintf(m.Text("noticeLegacyPathOnlyRepo"), "repos[2]", "D:/legacy")) {
		t.Fatalf("legacy notices should collapse into one counted entry: %q", view.Texts())
	}
	if err := view.Click(folded); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if !view.HasText(fmt.Sprintf(m.Text("noticeLegacyPathOnlyRepo"), "repos[2]", "D:/legacy")) ||
		!view.HasText(fmt.Sprintf(m.Text("noticeRoutePathPattern"), "routes[0].repos[1]", "D:/workspace/x")) ||
		!view.HasText("repos[2]") || !view.HasText("routes[0].repos[1]") ||
		!view.HasText(m.Text("noticeRepairAdd")) || !view.HasText(m.Text("noticeRepairRoutes")) {
		t.Fatalf("expanded legacy notices lost fields, explanations or repair actions: %q", view.Texts())
	}
	// Repos page draft save works with notices present.
	m.cfgForm.Model = "changed"
	m.stageConfigEdit()
	if !m.cfgDirty || len(m.UnknownConfigKeys()) != 0 {
		t.Fatalf("notices blocked draft: dirty=%t unknown=%v", m.cfgDirty, m.UnknownConfigKeys())
	}
	if next, err := m.cfgForm.toConfig(m.cfgBase); err != nil || next.Model != "changed" {
		t.Fatalf("notices blocked draft save: %+v, %v", next, err)
	}
	// Auto-post stop is not blocked by notices.
	m2, f2 := stopFixture(t)
	m2.mu.Lock()
	m2.configNotices = append([]store.ConfigNotice(nil), f.effective.Notices...)
	m2.mu.Unlock()
	if m2.ConfigNotices()[0].Code != store.NoticeLegacyPathOnlyRepo {
		t.Fatal("fixture notices missing")
	}
	if err := m2.prepareStopAutoPost()(t.Context()); err != nil {
		t.Fatalf("notices blocked auto-post stop: %v", err)
	}
	if f2.cfgSnapshot().Watch.AutoPost {
		t.Fatal("stop did not persist")
	}
}

func TestBlockedAutoPostSwitchClearsRepoOptIns(t *testing.T) {
	for _, globalOn := range []bool{false, true} {
		t.Run(fmt.Sprintf("global=%t", globalOn), func(t *testing.T) {
			cfg := store.DefaultConfig()
			cfg.Watch.AutoPost = globalOn
			cfg.Repos = []store.RepoConfig{
				{Name: "example/optin", WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(true)},
				{Name: "example/optout", WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(false)},
			}
			m, f := phaseBFixture(t, cfg)
			m.SetConfigSubPage(ConfigSubPublish)
			m.configRepair = true
			m.cfgRecovery = true
			view := ui.NewTester(m.View, 1040, 1050)
			if view.HasText(m.Text("cfgStopAutoPost")) || !strings.Contains(strings.Join(view.Texts(), " "), m.Text("cfgStopAutoPostRepair")) {
				t.Fatalf("blocked switch missing repair hint: %v", view.Texts())
			}
			if err := view.Click(m.Text("cfgAutoPost")); err != nil {
				t.Fatal(err)
			}
			view.Frame()
			if m.confirmAutoPost != nil {
				t.Fatal("turning the blocked switch off started global auto-post confirmation")
			}
			if m.cfgForm.WatchAutoPost || m.cfgForm.anyAutoPostEnabled() || !m.cfgDirty || !view.HasText(m.Text("cfgAutoPostPendingOff")) {
				t.Fatalf("switch did not stage a full auto-post stop: dirty=%v global=%v any=%v", m.cfgDirty, m.cfgForm.WatchAutoPost, m.cfgForm.anyAutoPostEnabled())
			}
			if m.cfgForm.Repos[0].AutoPost != nil {
				t.Fatalf("repo opt-in was not cleared: %+v", m.cfgForm.Repos[0].AutoPost)
			}
			if m.cfgForm.Repos[1].AutoPost == nil || *m.cfgForm.Repos[1].AutoPost {
				t.Fatalf("explicit opt-out was not preserved: %+v", m.cfgForm.Repos[1].AutoPost)
			}
			saved := f.cfgSnapshot()
			if saved.Watch.AutoPost != globalOn || saved.Repos[0].AutoPost == nil || !*saved.Repos[0].AutoPost || saved.Repos[1].AutoPost == nil || *saved.Repos[1].AutoPost {
				t.Fatalf("staged edit was written: %+v", saved)
			}
		})
	}
}

func TestStopAutoPostDisablesRepoOptInsAndPreservesOptOuts(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.AutoPost = false
	cfg.Watch.Limits.PerHour = 12
	cfg.Repos = []store.RepoConfig{
		{Name: "example/optin", WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(true)},
		{Name: "example/optout", WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(false)},
		{Name: "example/inherit", WatchMode: store.RepoWatchInclude},
	}
	m, f := phaseBFixture(t, cfg)
	m.SetConfigSubPage(ConfigSubPublish)
	m.cfgForm.LimitPerHour = "99"
	m.stageConfigEdit()

	view := ui.NewTester(m.View, 1180, 820)
	// Global is off, repo opt-in is on: status bar and stop control are shown, AND global switch remains visible.
	if !view.HasText(m.Text("topAutoPostOn")) || !view.HasText(m.Text("cfgStopAutoPost")) || !view.HasText(m.Text("cfgAutoPost")) {
		t.Fatalf("expected stop button and global switch when only repo opt-in is active: %v", view.Texts())
	}

	if err := view.Click(m.Text("cfgStopAutoPost")); err != nil {
		t.Fatal(err)
	}
	waitPhaseB(t, func() bool { view.Frame(); return !m.configSaveInFlight() && !m.cfgBase.AnyAutoPostEnabled() })

	saved := f.cfgSnapshot()
	if saved.Watch.AutoPost || saved.AnyAutoPostEnabled() || saved.Watch.Limits.PerHour != 12 {
		t.Fatalf("unexpected saved config after repo stop: %+v", saved)
	}
	if saved.Repos[0].AutoPost != nil {
		t.Fatalf("opt-in repo was not cleared: %+v", saved.Repos[0].AutoPost)
	}
	if saved.Repos[1].AutoPost == nil || *saved.Repos[1].AutoPost {
		t.Fatalf("explicit opt-out repo was not preserved: %+v", saved.Repos[1].AutoPost)
	}
	if m.cfgForm.Repos[0].AutoPost != nil || m.cfgForm.Repos[1].AutoPost == nil || *m.cfgForm.Repos[1].AutoPost {
		t.Fatalf("live form was not rebased properly: %+v", m.cfgForm.Repos)
	}
	if m.cfgForm.Repos[1].AutoPost == m.cfgBase.Repos[1].AutoPost {
		t.Fatal("form and base aliased explicit opt-out pointer")
	}
	if m.cfgForm.LimitPerHour != "99" || !m.cfgDirty {
		t.Fatalf("unrelated dirty edit lost: limit=%q dirty=%v", m.cfgForm.LimitPerHour, m.cfgDirty)
	}
	view.Frame()
	if !view.HasText(m.Text("topAutoPostOff")) || view.HasText(m.Text("cfgStopAutoPost")) {
		t.Fatalf("UI did not reflect stopped state: %v", view.Texts())
	}
}
