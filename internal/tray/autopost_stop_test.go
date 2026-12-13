package tray

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func stopFixture(t *testing.T) (*Model, *fakeClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.Watch.AutoPost = true
	cfg.Watch.Authors = []string{}
	cfg.Watch.Limits.PerHour = 12
	cfg.Model = "base"
	cfg.Repos = []store.RepoConfig{{Name: "example/test", Path: "/saved", WatchMode: store.RepoWatchInclude}}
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
	m.cfgForm.Repos[0].Path = ""
	m.editingRepoPaths["example/test"] = true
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
	if m.cfgForm.WatchAutoPost || !m.cfgDirty || m.cfgForm.LimitPerHour != "99" || m.cfgForm.LimitPerDay != "25" || m.cfgForm.Repos[0].Path != "" || !m.editingRepoPaths["example/test"] || view.HasText(m.Text("cfgApplied")) {
		t.Fatal("lost draft or implied it had been applied")
	}
	m.cfgForm.Repos[0].Path = "/updated"
	m.finishRepoPathEditByName("example/test")
	m.saveForm()
	waitPhaseB(t, func() bool { return !m.configSaveInFlight() })
	m.syncConfigFormUI()
	saved := c.cfgSnapshot()
	if saved.Watch.AutoPost || saved.Watch.Limits.PerHour != 99 || saved.Watch.Limits.PerDay != 25 || saved.Repos[0].Path != "/updated" || c.postCalls != 0 {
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
	for _, scenario := range []string{"unknown", "repair", "offline", "stale", "missing", "legacy", "unsupported"} {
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
