package tray

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

func TestRepoResetExclusionAndRemoval(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"klarkxy"}
	cfg.Watch.AutoPost = true
	cfg.Repos = []store.RepoConfig{
		{Name: "External/App.v2", Watch: true, WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(false), Model: "review-model", Effort: "high", Intensity: "light", Plan: "survey", Language: "en", Timeout: "30m", IdleTimeout: "5m", TokensPerDay: 100000, MaxLines: 800, InlineMinSeverity: "warning"},
		{Name: "klarkxy/ds-dot", WatchMode: store.RepoWatchExclude, AutoPost: boolPtr(false), Model: "other"},
	}
	const key = "external/app.v2"
	const other = "klarkxy/ds-dot"
	t.Run("reset preserves pending name repair", func(t *testing.T) {
		m, _ := discoveryT10Fixture(t, cfg, nil)
		m.cfgForm.Repos[0].Name = "bad-name"
		m.repositoryChoices("bad-name").Rename = "acme/service"
		m.openRepoAction(repoReset, m.cfgForm.Repos[0])
		m.applyRepoAction(m.repoAction)
		if m.cfgForm.Repos[0].Model != "" || m.repositoryChoices("bad-name").Rename != "acme/service" {
			t.Fatal("reset lost pending rename or retained model")
		}
	})
	t.Run("dotted row and field undo separately", func(t *testing.T) {
		m, _ := discoveryT10Fixture(t, cfg, nil)
		before := []store.RepoConfig{{Name: "org/app", Model: "a"}, {Name: "org/app.model", Model: "b"}}
		m.cfgForm.Repos = []store.RepoConfig{{Name: "org/app"}}
		fields := changedRepoFields(before, m.cfgForm.Repos)
		if len(fields) != 2 || fields[0] == fields[1] {
			t.Fatal(fields)
		}
		m.repoChange(fields[0], before).undo()
		if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].Model != "a" {
			t.Fatal(m.cfgForm.Repos)
		}
		m.repoChange(fields[1], before).undo()
		if !slices.EqualFunc(before, m.cfgForm.Repos, store.EqualRepoConfig) {
			t.Fatal(m.cfgForm.Repos)
		}
	})
	t.Run("reset then exclude and undo", func(t *testing.T) {
		m, f := discoveryT10Fixture(t, cfg, nil)
		form := &m.cfgForm
		m.repositoryChoices(other).Model = 2
		form.RepoTokenInputs = map[string]string{key: "bad", other: "2K"}
		form.RepoMaxLinesInputs = map[string]string{key: "1234", other: "456"}
		v := ui.NewTester(func(c *ui.Context) {
			m.repoEditor(c, pal(c), repoRow{Name: key, Index: 0})
			m.configConfirmDialog(c)
		}, 1164, 751)
		click := func(label string) {
			t.Helper()
			if err := v.Click(m.Text(label)); err != nil {
				t.Fatal(err)
			}
			v.Frame()
		}
		click("repoResetSettings")
		texts := strings.Join(v.Texts(), "|")
		for _, want := range []string{m.Text("repoResetSource"), m.Text("repoAutoPostSummaryOff"), "bad", "1234", m.Text("discoveryKeep")} {
			if !strings.Contains(texts, want) {
				t.Fatalf("missing %q in reset preview: %s", want, texts)
			}
		}
		slices.Reverse(form.Repos)
		click("repoResetConfirm")
		want := store.RepoConfig{Name: "External/App.v2", Watch: true, WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(false)}
		if !store.EqualRepoConfig(form.Repos[1], want) || !store.EqualRepoConfig(form.Repos[0], cfg.Repos[1]) {
			t.Fatalf("reset: %+v", form.Repos)
		}
		if m.repositoryChoices(other).Model != 2 || v.HasText(m.Text("repoResetSettings")) {
			t.Fatal("reset affected another conflict or left an empty reset action")
		}
		if len(form.RepoTokenInputs) != 1 || form.RepoTokenInputs[other] != "2K" || len(form.RepoMaxLinesInputs) != 1 || form.RepoMaxLinesInputs[other] != "456" {
			t.Fatalf("inputs: %v %v", form.RepoTokenInputs, form.RepoMaxLinesInputs)
		}
		next, err := form.toConfig(m.cfgBase)
		if err != nil || !store.EqualRepoConfig(next.Repos[1], want) || next.Repos[0].MaxLines != 456 || next.Repos[0].TokensPerDay != 2000 {
			t.Fatalf("draft: %+v, %v", next.Repos, err)
		}
		click("repoWatchExclude")
		if form.Repos[1].EffectiveWatchMode() != store.RepoWatchExclude || *form.Repos[1].AutoPost {
			t.Fatal("stop must explicitly exclude and preserve draft-only publishing")
		}
		base := newConfigForm(m.cfgBase)
		undoWatch := m.configChange("repos."+key+".watch", &base).undo
		slices.Reverse(form.Repos)
		undoWatch()
		slices.Reverse(form.Repos)
		if !store.EqualRepoConfig(form.Repos[1], want) {
			t.Fatalf("watch undo: %+v", form.Repos)
		}
		for _, field := range []string{"model", "effort", "intensity", "plan", "timeout", "idle_timeout", "max_lines", "inline_min_severity", "language", "tokens_per_day"} {
			m.configChange("repos."+key+"."+field, &base).undo()
		}
		if !store.EqualRepoConfig(form.Repos[1], cfg.Repos[0]) || !store.EqualRepoConfig(form.Repos[0], cfg.Repos[1]) || f.saveCalls != 0 {
			t.Fatalf("field undo: %+v saves=%d", form.Repos, f.saveCalls)
		}
	})
	t.Run("remove excluded rule and preview expansion", func(t *testing.T) {
		m, f := discoveryT10Fixture(t, cfg, discoveryF58(false))
		m.openRepoAction(repoRemove, m.cfgForm.Repos[1])
		v := ui.NewTester(m.configConfirmDialog, 480, 750)
		if !v.HasText(fmt.Sprintf(m.Text("repoRemovalPost"), m.Text("repoAutoPostSummaryOn"))) || !v.HasText(fmt.Sprintf(m.Text("watchVia"), "klarkxy")) {
			t.Fatal(v.Texts())
		}
		slices.Reverse(m.cfgForm.Repos)
		if err := v.Click(m.Text("cfgDelete")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if len(m.cfgForm.Repos) != 1 || !store.EqualRepoConfig(m.cfgForm.Repos[0], cfg.Repos[0]) || f.saveCalls != 0 {
			t.Fatalf("removed wrong rule or saved: %+v", m.cfgForm.Repos)
		}
		base := newConfigForm(m.cfgBase)
		m.configChange("repos."+other, &base).undo()
		if !slices.EqualFunc(m.cfgForm.Repos, cfg.Repos, store.EqualRepoConfig) {
			t.Fatalf("remove undo: %+v", m.cfgForm.Repos)
		}
	})
	t.Run("retain conflict choices after removal", func(t *testing.T) {
		m, _ := discoveryT10Fixture(t, cfg, nil)
		m.cfgForm.Repos = append(m.cfgForm.Repos, store.RepoConfig{Name: "third/repo", Model: "unrelated"}, store.RepoConfig{Name: other, Model: "chosen"})
		m.repositoryChoices(other).Model = 2
		m.openRepoAction(repoRemove, m.cfgForm.Repos[0])
		v := ui.NewTester(m.configConfirmDialog, 480, 750)
		if err := v.Click(m.Text("cfgDelete")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		m.resolveRepoConflict([]int{0, 2}, *m.repositoryChoices(other))
		if len(m.cfgForm.Repos) != 2 || m.cfgForm.Repos[0].Model != "chosen" || m.cfgForm.Repos[1].Model != "unrelated" {
			t.Fatal(m.cfgForm.Repos)
		}
	})
	t.Run("removing only the publish opt-out requires confirmation", func(t *testing.T) {
		base := cfg
		base.Repos = []store.RepoConfig{{Name: other, WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(false)}}
		m, f := discoveryT10Fixture(t, base, discoveryF58(false))
		m.openRepoAction(repoRemove, m.cfgForm.Repos[0])
		v := ui.NewTester(m.configConfirmDialog, 480, 750)
		if err := v.Click(m.Text("cfgDelete")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		m.saveForm()
		waitPhaseB(t, func() bool { return m.autoPostState().done })
		if f.saveCalls != 0 || m.confirmAutoPost == nil {
			t.Fatal("removing opt-out bypassed publish confirmation")
		}
	})
	for _, scenario := range []string{"cancel", "deleted", "duplicate", "changed", "input"} {
		t.Run(scenario, func(t *testing.T) {
			m, f := discoveryT10Fixture(t, cfg, nil)
			m.openRepoAction(repoRemove, m.cfgForm.Repos[1])
			v := ui.NewTester(m.configConfirmDialog, 480, 750)
			if !v.HasText(m.Text("repoRemovalInherit")) {
				t.Fatal(v.Texts())
			}
			button := "cfgDelete"
			switch scenario {
			case "cancel":
				button = "cancel"
			case "deleted":
				m.cfgForm.Repos = m.cfgForm.Repos[:1]
			case "duplicate":
				m.cfgForm.Repos = append(m.cfgForm.Repos, store.RepoConfig{Name: " KLARKXY/DS-DOT "})
			case "changed":
				*m.cfgForm.Repos[1].AutoPost = true
			case "input":
				m.cfgForm.RepoMaxLinesInputs = map[string]string{other: "invalid"}
			}
			before := store.CloneRepos(m.cfgForm.Repos)
			if err := v.Click(m.Text(button)); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if scenario != "cancel" {
				v.Frame()
				if !v.HasText(m.Text("repoActionChanged")) || v.HasText(m.Text("cfgDelete")) {
					t.Fatal(v.Texts())
				}
				if err := v.Click(m.Text("repoActionDismiss")); err != nil {
					t.Fatal(err)
				}
				v.Frame()
			}
			if !slices.EqualFunc(before, m.cfgForm.Repos, store.EqualRepoConfig) || m.repoAction != nil || f.saveCalls != 0 {
				t.Fatalf("unexpected mutation: %+v", m.cfgForm.Repos)
			}
		})
	}
}
