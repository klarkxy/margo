package tray

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestRepoChangeImpactAndPublishGuard(t *testing.T) {
	fixture := func(t *testing.T) (*Model, *fakeClient) {
		t.Helper()
		cfg := store.DefaultConfig()
		cfg.Watch.AutoPost = true
		cfg.Watch.Owners = []string{"klarkxy"}
		cfg.Repos = []store.RepoConfig{{Name: "klarkxy/margo", WatchMode: store.RepoWatchInherit, AutoPost: boolPtr(false)}}
		m, f := discoveryT10Fixture(t, cfg, discoveryF58(false))
		f.preview = api.WatchPreview{Added: []string{}, Removed: []string{}, UnknownOwners: []string{}, RequiresConfirmation: true}
		m.cfgForm.WatchAuthors = strings.Join(knownRoles, ", ")
		m.cfgForm.UseDefaultAuthors = false
		m.stageConfigEdit()
		return m, f
	}
	preview := func(t *testing.T, m *Model) {
		t.Helper()
		m.saveForm()
		waitPhaseB(t, func() bool { return m.autoPostState().done })
	}
	check := func(t *testing.T, v *ui.Tester, labels ...string) {
		t.Helper()
		text := strings.Join(v.Texts(), " | ")
		for _, label := range labels {
			if !strings.Contains(text, label) {
				t.Fatalf("missing %q in %s", label, text)
			}
		}
	}
	t.Run("more authors with no repository change", func(t *testing.T) {
		m, f := fixture(t)
		added := fmt.Sprintf(m.Text("impactMoreAuthors"), strings.Join([]string{m.Text("roleContrib"), m.Text("roleFirstContrib"), m.Text("roleFirstTimer"), m.Text("roleNone")}, m.Text("pickerRoleSep")))
		m.changesOpen = true
		v := ui.NewTester(m.View, 480, 660)
		check(t, v, m.Text("impactPR"), m.Text("repoScopeGlobal"), added)
		m.changesOpen = false
		preview(t, m)
		v.Frame()
		check(t, v, fmt.Sprintf(m.Text("impactCounts"), "0", "0"), added, "@reviewer[bot]")
		m.enableAutoPost()
		m.enableAutoPost()
		waitPhaseB(t, func() bool { return m.autoPostState().enableDone })
		m.enableAutoPost()
		if state := m.autoPostState(); state.enableErr != nil || f.saveCalls != 1 || len(f.cfgSnapshot().Watch.Authors) != 7 {
			t.Fatalf("confirmation error %v, saves %d", state.enableErr, f.saveCalls)
		}
	})
	t.Run("unknown source and removed publication override", func(t *testing.T) {
		m, f := fixture(t)
		m.cfgForm.WatchOwners = "klarkxy, new-org"
		m.cfgForm.Repos = nil
		m.stageConfigEdit()
		f.preview.UnknownOwners = []string{"new-org"}
		f.preview.Added = nil
		preview(t, m)
		v := ui.NewTester(m.View, 360, 550)
		check(t, v, m.Text("impactRepos"), m.Text("impactPublish"), "klarkxy/margo · "+m.Text("repoAutoPostLabel"), m.Text("cfgOff")+" → "+m.Text("followDefault")+" · "+m.Text("cfgOn"), "@reviewer[bot]", fmt.Sprintf(m.Text("impactCounts"), m.Text("impactUnknown"), "0"), "new-org", m.Text("impactDiscover"))
		if err := v.Click(m.Text("cancel")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		m.enableAutoPost()
		if f.saveCalls != 0 || !m.cfgDirty || m.cfgForm.WatchOwners != "klarkxy, new-org" || len(m.cfgForm.Repos) != 0 {
			t.Fatal("cancel saved or replaced draft")
		}
	})
	for _, reason := range []string{"timeout", "identity", "inventory", "revision", "edit"} {
		t.Run(reason, func(t *testing.T) {
			m, f := fixture(t)
			if reason == "timeout" {
				f.watchErr = context.DeadlineExceeded
			}
			preview(t, m)
			switch reason {
			case "identity":
				f.githubLogin = "another-user"
			case "inventory":
				f.inventory.InventoryVersion = "changed"
			case "revision":
				m.cfgRevision = "changed"
			case "edit":
				m.cfgForm.WatchOwners = "new-org"
				m.stageConfigEdit()
			}
			m.enableAutoPost()
			waitPhaseB(t, func() bool { return m.autoPostState().enableDone })
			m.enableAutoPost()
			if m.autoPostState().enableErr == nil || f.saveCalls != 0 || !m.cfgDirty || m.cfgForm.WatchAuthors != strings.Join(knownRoles, ", ") || reason == "edit" && m.cfgForm.WatchOwners != "new-org" {
				t.Fatal("stale confirmation saved or replaced draft")
			}
		})
	}
	t.Run("draft changes while confirmation waits for write lock", func(t *testing.T) {
		m, f := fixture(t)
		preview(t, m)
		m.cfgOpMu.Lock()
		m.enableAutoPost()
		m.cfgForm.WatchOwners = "new-org"
		m.stageConfigEdit()
		m.cfgOpMu.Unlock()
		waitPhaseB(t, func() bool { return m.autoPostState().enableDone })
		if m.autoPostState().enableErr == nil || f.saveCalls != 0 || !m.cfgDirty || m.cfgForm.WatchOwners != "new-org" {
			t.Fatal("queued confirmation saved or replaced newer draft")
		}
	})
	for _, remove := range []bool{false, true} {
		t.Run(fmt.Sprintf("watch rule removal=%t", remove), func(t *testing.T) {
			cfg := store.DefaultConfig()
			cfg.Watch.AutoPost = true
			cfg.Watch.Owners = []string{"klarkxy"}
			repo := store.RepoConfig{Name: "klarkxy/DeepSeek-Bot", WatchMode: store.RepoWatchExclude}
			if remove {
				cfg.Repos = []store.RepoConfig{repo}
			}
			m, f := discoveryT10Fixture(t, cfg, discoveryF58(false))
			from, to := store.RepoWatchExclude, store.RepoWatchInherit
			if remove {
				m.cfgForm.Repos = nil
			} else {
				from, to = store.RepoWatchInherit, store.RepoWatchInclude
				repo.WatchMode = to
				m.cfgForm.Repos = []store.RepoConfig{repo}
			}
			m.stageConfigEdit()
			f.preview = api.WatchPreview{Added: []string{repo.Name}, Removed: []string{}, UnknownOwners: []string{}}
			preview(t, m)
			check(t, ui.NewTester(m.View, 480, 660), m.Text("impactRepos"), repo.Name, m.modeLabel(from)+" → "+m.modeLabel(to), fmt.Sprintf(m.Text("impactCounts"), "1", "0"))
			if f.saveCalls != 0 {
				t.Fatal("saved before confirmation")
			}
		})
	}
	t.Run("undo entire repository rule", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Repos = []store.RepoConfig{{Name: "acme/app.v2", WatchMode: store.RepoWatchExclude, AutoPost: boolPtr(true), InlineMinSeverity: store.InlineMinSeverityHigh}}
		m, f := discoveryT10Fixture(t, cfg, discoveryF58(false))
		m.cfgForm.Repos = nil
		m.stageConfigEdit()
		m.changesOpen = true
		v := ui.NewTester(m.View, 1164, 1200)
		check(t, v, m.Text("repoWatchMode"), m.Text("repoAutoPostLabel"), m.Text("inlineMinSeverityLabel"), m.inlineMinSeverityLabel(store.InlineMinSeverityHigh))
		v.Scroll(500, 1090, 0, 450)
		v.Frame()
		if err := v.Click(m.Text("impactUndoRule")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if len(m.pendingConfigFields()) != 0 || f.saveCalls != 0 {
			t.Fatal("undo did not restore entire rule locally")
		}
	})
	t.Run("offline draft and emergency stop", func(t *testing.T) {
		m, f := fixture(t)
		f.watchErr = context.DeadlineExceeded
		m.cfgForm.WatchAuthors = ""
		m.stageConfigEdit()
		m.changesOpen = true
		check(t, ui.NewTester(m.View, 480, 660), m.Text("impactNoAuthors"))
		if f.saveCalls != 0 || m.confirmAutoPost != nil {
			t.Fatal("draft opened confirmation or saved")
		}
		stop := m.prepareStopAutoPost()
		if stop == nil {
			t.Fatal("stop blocked")
		}
		if err := stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.syncConfigFormUI()
		if f.cfgSnapshot().AnyAutoPostEnabled() || m.cfgForm.WatchAuthors != "" || !m.cfgDirty {
			t.Fatal("stop failed or replaced draft")
		}
	})
}
