package tray

import (
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestRepoAdvancedDisclosuresAndPreview(t *testing.T) {
	const name = "klarkxy/margo"
	for _, lang := range []string{"zh", "en", "ja"} {
		t.Run(lang, func(t *testing.T) {
			m, f := repoTaskFixture(t, lang)
			m.openRepoList(name)
			v := ui.NewTester(m.View, 1164, 2100)
			v.Frame()
			click := func(key string) {
				t.Helper()
				if err := v.Click(m.Text(key)); err != nil {
					t.Fatal(err)
				}
				v.Frame()
			}
			for _, pair := range [][2]string{
				{"repoAdvancedInline", "inlineMinSeverityLabel"},
				{"repoAdvancedResources", "quotaTokensDay"},
				{"repoAdvancedModel", "cfgPlan"},
			} {
				if v.HasText(m.Text(pair[1])) {
					t.Fatalf("%s visible before expansion", pair[1])
				}
				click(pair[0])
				if !v.HasText(m.Text(pair[1])) {
					t.Fatalf("%s missing after expansion", pair[1])
				}
				click(pair[0])
			}
			click("repoAdvancedModel")
			m.runPreviewRepo = "previous/sample"
			click("repoAdvancedPreview")
			if m.repoReturn == nil || m.repoReturn.preview.runPreviewRepo != "previous/sample" {
				t.Fatal("navigation replaced the previous simulation")
			}
			if m.repoTab != reposRoutes || m.runPreviewRepo != name || !v.HasText(m.Text("runPreviewAuthor")) {
				t.Fatal("simulator did not open with the selected repository")
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if m.cfgDirty || f.saveCalls != 0 {
				t.Fatal("inspection changed the configuration")
			}
		})
	}
}

func TestRepoAdvancedInvalidDraftFocus(t *testing.T) {
	const name = "klarkxy/margo"
	for _, tc := range []struct{ field, label, raw string }{
		{"timeout", "cfgTimeout", "-1m"},
		{"idle_timeout", "qIdleTimeout", "bad"},
		{"max_lines", "qMaxLines", "-8"},
		{"tokens_per_day", "quotaTokensDay", "5x"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			m, f := repoTaskFixture(t, "en")
			m.syncConfigFormUI()
			m.cfgForm.Model = "default-model"
			m.openRepoList(name)
			v := ui.NewTester(m.View, 1164, 1900)
			v.Frame()
			toggle := func() {
				t.Helper()
				if err := v.Click(m.Text("repoAdvancedResources")); err != nil {
					t.Fatal(err)
				}
				v.Frame()
			}
			toggle()
			label := name + " · " + m.Text(tc.label)
			field, ok := v.AccessByRole(ui.RoleTextField, label)
			if !ok {
				t.Fatal(label)
			}
			b := field.Bounds
			v.ClickAt(b.X+b.W/2, b.Y+b.H/2)
			v.Key(ui.Cmd, ui.KeyA)
			v.Type(tc.raw)
			toggle()
			if _, ok := v.AccessByRole(ui.RoleTextField, label); ok {
				t.Fatal("resource editor still mounted")
			}
			key := "repos." + name + "." + tc.field
			base := newConfigForm(m.cfgBase)
			if change := m.configChange(key, &base); change.to != tc.raw {
				t.Fatalf("change bar shows %q instead of %q", change.to, tc.raw)
			}
			v.SetSize(480, 750)
			v.Frame()
			m.saveForm()
			v.Frame()
			v.Frame()
			if !m.hasConfigFieldError(key) || !v.HasText(m.Text("cfgLocate")) {
				t.Fatal("missing field error or locate action")
			}
			if active, _ := v.TextInputActive(); !active || m.repoDetailScroll.Y <= 0 {
				t.Fatal("invalid field did not receive focus and scroll into view")
			}
			v.Key(ui.Cmd, ui.KeyA)
			v.Type("0")
			v.Frame()
			cfg, err := m.cfgForm.toConfig(m.cfgBase)
			if err == nil {
				err = validateConfigDraft(cfg)
			}
			if err != nil {
				t.Fatalf("typing at the error did not repair the draft: %v", err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.saveCalls != 0 {
				t.Fatal("invalid draft reached the service")
			}
		})
	}
}

func TestRepoAdvancedApplyReturnsFromSimulation(t *testing.T) {
	const name = "klarkxy/margo"
	m, _ := repoTaskFixture(t, "en")
	m.openRepoList(name)
	v := ui.NewTester(m.View, 1164, 751)
	v.Frame()
	m.repoQuery = "margo"
	previous := routePreviewState{runPreviewRepo: "other/sample", runPreviewAuthor: "alice", runPreviewRoleIdx: 1, previewOpen: true, previewDetails: true}
	m.routePreviewState = previous
	m.cfgForm.RepoTokenInputs = map[string]string{name: "5x"}
	m.stageConfigEdit()
	m.openRepoSettings(name, reposRoutes)
	v.Frame()
	m.saveForm()
	v.Frame()
	v.Frame()
	if m.routePreviewState != previous || m.repoQuery != "margo" || m.repoTab != reposList {
		t.Fatalf("lost simulation or filter: %+v %q", m.routePreviewState, m.repoQuery)
	}
	if active, _ := v.TextInputActive(); !active {
		t.Fatal("budget did not receive focus")
	}
	v.Key(ui.Cmd, ui.KeyA)
	v.Type("123")
	v.Frame()
	if m.cfgForm.RepoTokenInputs[name] != "123" {
		t.Fatalf("repair missed the draft: %v", m.cfgForm.RepoTokenInputs)
	}
}
