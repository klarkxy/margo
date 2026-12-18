package tray

import (
	"context"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Onboarding and empty-state screenshots live in their own file so parallel UI
// work does not edit the shared shot tests. PNGs are written only when
// MARGO_WORKBENCH_SHOTS names a directory.
func TestWorkbenchShotsOnboarding(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	sizes := []baselineSize{{"wide", 1180, 760}, {"detail", 480, 750}, {"list", 360, 550}}
	shot := func(name string, m *Model, size baselineSize, want func(*ui.Tester) bool) {
		t.Helper()
		v := ui.NewTester(m.View, size.w, size.h)
		baselineSettle(t, m, v, want)
		baselineNoOverflow(t, v, size)
		file, err := os.Create(filepath.Join(dir, fmt.Sprintf("onboarding-%s-%dx%d.png", name, size.w, size.h)))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if err := png.Encode(file, v.Image()); err != nil {
			t.Fatal(err)
		}
	}

	fresh := func(lang string) (*Model, *fakeClient) {
		cfg := store.DefaultConfig()
		f := &fakeClient{
			status: api.Status{Language: lang, APIVersion: api.APIVersion, FormatVersion: state.FormatVersion, Version: "dev"},
			cfg:    cfg, hasCfg: true,
		}
		m := NewModel(f)
		m.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
		m.SetWindowVisible(true)
		if _, err := m.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		m.SetActivePage(PageWorkbench)
		return m, f
	}

	for _, lang := range []string{"zh", "en", "ja"} {
		m, _ := fresh(lang)
		for _, size := range sizes {
			m, _ = fresh(lang)
			shot("start-"+lang, m, size, func(v *ui.Tester) bool { return v.HasText(m.Text("setupTitle")) })
		}
	}

	for _, size := range sizes {
		mm, ff := fresh("zh")
		ff.prs = []engine.PRView{errorPRView("klarkxy/margo", 154, "failed-run")}
		ff.prs[0].Title = "fix(tray): restore onboarding empty state after closed pull request"
		if _, err := mm.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		shot("pending-collapsed", mm, size, func(v *ui.Tester) bool {
			return v.HasText("初始配置") && !v.HasText(mm.Text("setupModelTitle"))
		})
	}
	for _, size := range sizes {
		mm, ff := fresh("zh")
		ff.prs = []engine.PRView{errorPRView("klarkxy/margo", 154, "failed-run")}
		ff.prs[0].Title = "fix(tray): restore onboarding empty state after closed pull request"
		if _, err := mm.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		mm.openSetupGuide()
		shot("pending-expanded", mm, size, func(v *ui.Tester) bool {
			return v.HasText(mm.Text("setupTitle")) && v.HasText(mm.Text("setupModelTitle"))
		})
	}

	hidden := func(lang string, tweak func(*fakeClient)) (*Model, *fakeClient) {
		m, f := fresh(lang)
		m.setup.progress.Hidden = true
		if tweak != nil {
			tweak(f)
		}
		if _, err := m.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		return m, f
	}
	for _, size := range sizes {
		m, _ := hidden("zh", nil)
		shot("empty", m, size, func(v *ui.Tester) bool { return v.HasText(m.Text("emptyHint")) })
	}
	for _, lang := range []string{"en", "ja"} {
		m, _ := hidden(lang, nil)
		shot("empty-"+lang, m, sizes[0], func(v *ui.Tester) bool { return v.HasText(m.Text("emptyHint")) })
	}

	m, _ := hidden("zh", func(f *fakeClient) {
		f.prs = []engine.PRView{testPRView("klarkxy/margo", 151)}
		f.prs[0].Title = "docs: keep the onboarding notes current"
	})
	shot("inbox-done", m, sizes[0], func(v *ui.Tester) bool { return v.HasText(m.Text("inboxEmpty")) })

	m, _ = hidden("zh", func(f *fakeClient) {
		f.prs = []engine.PRView{testPRView("klarkxy/margo", 151)}
		f.prs[0].Title = "docs: keep the onboarding notes current"
	})
	m.searchQuery = "no-such-pr"
	m.SetWBMode(wbModePRs)
	for _, size := range sizes[:2] {
		shot("no-matches", m, size, func(v *ui.Tester) bool { return v.HasText(m.Text("noMatches")) })
	}

	m, _ = hidden("zh", func(f *fakeClient) {
		f.status.RepoAccess = []gh.RepoAccess{{Repo: "private/tools", Reviewer: "margo", ReadPulls: gh.AccessNoAccess, WriteReview: gh.AccessAvailable, Blocked: true}}
	})
	shot("access-blocked", m, sizes[0], func(v *ui.Tester) bool { return v.HasText(m.Text("attnAccess")) })

	m, _ = hidden("zh", nil)
	m.StartService = func() {}
	m.setOffline(api.ErrNotRunning)
	for _, size := range sizes[:2] {
		shot("offline", m, size, func(v *ui.Tester) bool { return v.HasText(m.Text("startService")) })
	}
}
