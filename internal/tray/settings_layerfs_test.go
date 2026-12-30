package tray

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/store"
)

func layerFSWindow(t *testing.T, cfg store.FSConfig, lang string, w, h float32, dark bool) (*fakeClient, *App, *ui.Tester) {
	t.Helper()
	f := sampleClient()
	f.config.Config.FS = cfg
	a := newTestApp(f)
	a.drain()
	a.navigate(PageSettings)
	a.mu.Lock()
	a.lang = lang
	a.mu.Unlock()
	a.settings.search = "fs.layerfs"
	tt := openTester(t, a.View, w, h, ui.TesterOptions{Dark: dark})
	t.Cleanup(a.stopAssistantStream)
	settleFrames(tt)
	return f, a, tt
}

func TestLayerFSSettingsVisibilityAndSearch(t *testing.T) {
	f, a, tt := layerFSWindow(t, store.FSConfig{Backend: "local"}, "zh", 1180, 760, false)
	if !tt.HasText(a.T("set.backend")) || tt.HasText(a.T("set.layerfs.edit")) {
		t.Fatal("search must reach the backend without opening unused LayerFS settings")
	}
	for _, c := range []layerfs.Config{
		{Root: "/cache"}, {WSLDistro: "example"}, {SyncTimeout: "30s"}, {CallTimeout: "1s"},
		{Command: "hidden-program"}, {Args: []string{"hidden-argument"}},
	} {
		a.cfg.work.FS.LayerFS = c
		syncFrame(a, tt)
		if !tt.HasText(a.T("set.layerfs.edit")) {
			t.Fatal("an existing LayerFS override is inaccessible on another backend")
		}
	}
	a.cfg.work.FS.LayerFS = layerfs.Config{Command: "hidden-program", Args: []string{"hidden-argument"}}
	for _, key := range strings.Fields(layerFSFieldKeys) {
		for _, query := range []string{strings.Replace(key, "set.", "fs.", 1), a.T(key)} {
			a.settings.search = query
			syncFrame(a, tt)
			settleFrames(tt)
			if !tt.HasText(a.T("set.layerfs.edit")) || !tt.HasText(a.T("set.backend")) {
				t.Fatalf("missing LayerFS editor for %s", key)
			}
			for _, secret := range []string{"hidden-program", "hidden-argument"} {
				if tt.HasText(secret) || strings.Contains(a.settingsSummary("fs"), secret) || strings.Contains(a.settingsSummary("advanced"), secret) {
					t.Fatal("a program value appeared outside the isolated editor")
				}
			}
		}
	}
	for _, query := range []string{"hidden-program", "hidden-argument"} {
		a.settings.search = query
		syncFrame(a, tt)
		if tt.HasText(a.T("set.layerfs.edit")) {
			t.Fatal("search indexed the program or arguments")
		}
	}
	if f.called("save config") {
		t.Fatal("presentation changed configuration")
	}
}

func TestFSBackendCardsSelectAndDescribeAllBackends(t *testing.T) {
	for _, lang := range []string{"zh", "en", "ja"} {
		t.Run(lang, func(t *testing.T) {
			f := sampleClient()
			f.config.Config.FS = store.FSConfig{}
			a := newTestApp(f)
			a.drain()
			a.mu.Lock()
			a.lang = lang
			a.mu.Unlock()
			a.jumpSettings("fs")
			tt := openTester(t, a.View, 1180, 900, ui.TesterOptions{})
			defer a.stopAssistantStream()
			settleFrames(tt)

			if a.settingsSummary("fs") != a.T("opt.local") {
				t.Fatalf("default fs summary = %q, want %q", a.settingsSummary("fs"), a.T("opt.local"))
			}
			for _, opt := range fsBackendOptions {
				if !tt.HasText(a.T(opt.title)) || !tt.HasText(a.T(opt.desc)) {
					t.Fatalf("missing backend title or description for %s", opt.value)
				}
			}
			if tt.HasText(a.T("set.layerfs.edit")) {
				t.Fatal("LayerFS options should stay hidden on default local backend")
			}

			// Clicking the already-selected default local option must not dirty or save config.
			click(t, tt, a.T("set.fs.localTitle"))
			if a.cfg.dirty() || f.called("save config") {
				t.Fatal("clicking already-selected local backend triggered a write")
			}

			// Selecting git-tree saves immediately and keeps LayerFS fields hidden.
			click(t, tt, a.T("set.fs.gitTreeTitle"))
			waitForApplied(t, a, tt)
			if a.cfg.base.FS.Backend != "git-tree" || a.settingsSummary("fs") != a.T("opt.git-tree") || tt.HasText(a.T("set.layerfs.edit")) {
				t.Fatalf("git-tree selection failed: backend=%q summary=%q", a.cfg.base.FS.Backend, a.settingsSummary("fs"))
			}

			// Selecting LayerFS saves immediately and reveals LayerFS fields.
			click(t, tt, a.T("set.fs.layerfsTitle"))
			waitForApplied(t, a, tt)
			if a.cfg.base.FS.Backend != "layerfs" || a.settingsSummary("fs") != a.T("opt.layerfs") || !tt.HasText(a.T("set.layerfs.edit")) {
				t.Fatalf("layerfs selection failed: backend=%q summary=%q", a.cfg.base.FS.Backend, a.settingsSummary("fs"))
			}

			// Switching back to local commits and collapses unused LayerFS fields.
			click(t, tt, a.T("set.fs.localTitle"))
			waitForApplied(t, a, tt)
			if a.cfg.base.FS.Backend != "local" || a.settingsSummary("fs") != a.T("opt.local") || tt.HasText(a.T("set.layerfs.edit")) {
				t.Fatalf("local selection failed: backend=%q summary=%q", a.cfg.base.FS.Backend, a.settingsSummary("fs"))
			}
		})
	}

	// Verify keyboard arrow navigation inside the RadioGroup commits the new backend.
	t.Run("keyboard", func(t *testing.T) {
		f := sampleClient()
		f.config.Config.FS = store.FSConfig{}
		a := newTestApp(f)
		a.drain()
		a.jumpSettings("fs")
		tt := openTester(t, a.View, 1180, 900, ui.TesterOptions{})
		defer a.stopAssistantStream()
		settleFrames(tt)
		if err := tt.Focus(a.T("set.fs.localTitle")); err != nil {
			t.Fatal(err)
		}
		tt.Key(0, ui.KeyDown)
		tt.Frame()
		waitForApplied(t, a, tt)
		if a.cfg.base.FS.Backend != "git-tree" {
			t.Fatalf("Down arrow inside backend RadioGroup = %q, want git-tree", a.cfg.base.FS.Backend)
		}
	})
}

func TestLayerFSOrdinaryFieldsCommitOnBlur(t *testing.T) {
	original := layerfs.Config{Command: "private-program", Args: []string{"one", "", "one", " two "}}
	f, a, tt := layerFSWindow(t, store.FSConfig{Backend: "layerfs", LayerFS: original}, "en", 1180, 760, false)
	for key, def := range map[string]string{"set.layerfs.sync_timeout": "60s", "set.layerfs.call_timeout": "15s"} {
		field, ok := tt.AccessByRole(ui.RoleTextField, a.T(key))
		if !ok || field.Placeholder != a.Tf("common.defaultV", def) {
			t.Fatalf("missing default %s for %s", def, key)
		}
	}
	for _, tc := range []struct {
		key, value string
		read       func(layerfs.Config) string
	}{
		{"set.layerfs.root", "/var/cache/example", func(c layerfs.Config) string { return c.Root }},
		{"set.layerfs.wsl_distro", "example-distro", func(c layerfs.Config) string { return c.WSLDistro }},
		{"set.layerfs.sync_timeout", "2m", func(c layerfs.Config) string { return c.SyncTimeout }},
		{"set.layerfs.call_timeout", "500ms", func(c layerfs.Config) string { return c.CallTimeout }},
	} {
		rev := a.cfg.revision
		focusSetting(t, tt, a.T(tc.key))
		tt.Type(tc.value)
		tt.Frame()
		if a.cfg.revision != rev || a.isBusy("config.save") || tc.read(a.cfg.work.FS.LayerFS) != tc.value {
			t.Fatalf("%s did not remain a live draft", tc.key)
		}
		tt.Key(0, ui.KeyTab)
		tt.Frame()
		waitForApplied(t, a, tt)
		got := a.cfg.base.FS.LayerFS
		if a.cfg.revision != rev+"+1" || a.cfg.dirty() || tc.read(got) != tc.value ||
			got.Command != original.Command || !slices.Equal(got.Args, original.Args) {
			t.Fatalf("%s did not commit once with the program untouched", tc.key)
		}
	}
	if !f.called("save config") {
		t.Fatal("no write")
	}
}

func TestLayerFSValidateAndClearLastOverride(t *testing.T) {
	f, a, tt := layerFSWindow(t, store.FSConfig{Backend: "git-tree", LayerFS: layerfs.Config{SyncTimeout: "1m"}}, "zh", 1180, 760, false)
	label := a.T("set.layerfs.sync_timeout")
	for _, bad := range []string{"0s", "-2s", "nonsense"} {
		focusSetting(t, tt, label)
		tt.Key(ui.Ctrl, ui.KeyA)
		tt.Type(bad)
		tt.Key(0, ui.KeyTab)
		tt.Frame()
		waitForApplied(t, a, tt)
		if a.cfg.work.FS.LayerFS.SyncTimeout != bad || a.cfg.saveErr == "" || f.called("save config") {
			t.Fatal("invalid timeout lost or applied")
		}
	}
	focusSetting(t, tt, label)
	tt.Key(ui.Ctrl, ui.KeyA)
	tt.Key(0, ui.KeyBackspace)
	tt.Frame()
	if !tt.Focused(label) || f.called("save config") {
		t.Fatal("the last override vanished before blur")
	}
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	waitForApplied(t, a, tt)
	if a.cfg.dirty() || a.cfg.base.FS.LayerFS.SyncTimeout != "" || !f.called("save config") || tt.HasText(a.T("set.layerfs.edit")) {
		t.Fatal("last override did not clear on blur")
	}
}

func TestLayerFSProgramValidationAndStaleConsent(t *testing.T) {
	a := newTestApp(sampleClient())
	a.drain()
	for _, c := range []layerfs.Config{
		{Args: []string{""}}, {Command: "  "}, {Command: "invalid\r"}, {Command: "bad\n"}, {Command: "bad\x00"},
		{Command: "example", Args: []string{"bad\x00"}}, {Command: "example", Args: []string{"bad\n"}},
	} {
		e := newLayerFSProgramEdit(a.cfg.work.FS.LayerFS, a.snap.accountEpoch)
		e.next, e.approved = c, true
		if e.issue(a) == "" || e.canApply(a) {
			t.Fatal("accepted an invalid command pair")
		}
	}
	e := newLayerFSProgramEdit(a.cfg.work.FS.LayerFS, a.snap.accountEpoch)
	e.next = layerfs.Config{Command: "example", Args: []string{"", "a", "a", " "}}
	if e.canApply(a) {
		t.Fatal("accepted without consent")
	}
	e.approved = true
	if !e.canApply(a) {
		t.Fatal("valid explicit consent was refused")
	}
	a.cfg.work.FS.LayerFS.Root = "/cache"
	if !e.canApply(a) {
		t.Fatal("unrelated changes should be preserved")
	}
	a.cfg.remoteRev = "changed"
	if e.canApply(a) {
		t.Fatal("accepted on a conflicted revision")
	}
	a.cfg.remoteRev = ""
	e.epoch++
	if e.canApply(a) {
		t.Fatal("accepted after an account change")
	}
	e.epoch--
	a.cfg.work.FS.LayerFS.Command = "newer"
	if e.canApply(a) {
		t.Fatal("accepted after another writer changed the program")
	}
}

// Press the location of Done even when the native button is disabled.
func assertLayerFSDoneBlocked(t *testing.T, a *App, tt *ui.Tester) {
	t.Helper()
	r, ok := tt.Find(a.T("common.done"))
	if !ok {
		t.Fatal("missing confirmation action")
	}
	tt.ClickAt(r.Center())
	tt.Frame()
	settleFrames(tt)
	if !tt.HasText(a.T("set.layerfs.consent")) || a.cfg.dirty() || a.isBusy("config.save") {
		t.Fatal("incomplete or unapproved program changes escaped the dialog")
	}
}

func TestLayerFSProgramConsentAndAtomicSave(t *testing.T) {
	original := layerfs.Config{Command: "previous-program", Args: []string{"repeat", "", "repeat"}, Root: "/cache", CallTimeout: "5s"}
	f, a, tt := layerFSWindow(t, store.FSConfig{Backend: "layerfs", LayerFS: original}, "zh", 1180, 800, false)
	click(t, tt, a.T("set.layerfs.edit"))
	if !tt.HasText(a.T("set.layerfs.risk")) || tt.HasText(original.Command) || tt.HasText("repeat") {
		t.Fatal("risk or masking missing on entry")
	}
	focusSetting(t, tt, a.T("set.layerfs.command"))
	if state := tt.TextInputState(); !state.Traits.Secure || state.Text != "" {
		t.Fatal("command exposed to input method")
	}
	tt.Key(ui.Ctrl, ui.KeyA)
	tt.Type("updated-program")
	tt.Key(0, ui.KeyEnter)
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	if f.called("save config") || a.cfg.dirty() || a.cfg.typing != nil {
		t.Fatal("dialog submit or blur changed the shared configuration")
	}
	assertLayerFSDoneBlocked(t, a, tt)
	click(t, tt, a.T("set.layerfs.consent"))
	click(t, tt, a.T("set.layerfs.add"))
	assertLayerFSDoneBlocked(t, a, tt)
	focusSetting(t, tt, a.Tf("set.layerfs.arg", 4))
	if !tt.TextInputState().Traits.Secure {
		t.Fatal("argument not masked")
	}
	tt.Type(" two words ")
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	click(t, tt, a.T("set.layerfs.consent"))
	click(t, tt, a.Tf("set.layerfs.up", 4))
	assertLayerFSDoneBlocked(t, a, tt)
	if f.called("save config") || !slices.Equal(a.cfg.work.FS.LayerFS.Args, original.Args) {
		t.Fatal("editing arguments mutated the live configuration")
	}
	click(t, tt, a.T("set.layerfs.consent"))
	click(t, tt, a.T("common.done"))
	waitForApplied(t, a, tt)
	got := a.cfg.base.FS.LayerFS
	if !f.called("save config") || a.cfg.revision != "rev-1+1" || a.cfg.dirty() || got.Command != "updated-program" ||
		!slices.Equal(got.Args, []string{"repeat", "", " two words ", "repeat"}) || got.Root != "/cache" || got.CallTimeout != "5s" {
		t.Fatal("program and ordered arguments did not commit as one exact update")
	}
	if tt.HasText("updated-program") || tt.HasText("two words") {
		t.Fatal("saved values exposed in settings")
	}
}

func TestLayerFSProgramSavesVisibleUndo(t *testing.T) {
	original := layerfs.Config{Command: "initial-program", Args: []string{"initial-argument"}}
	f, a, tt := layerFSWindow(t, store.FSConfig{Backend: "layerfs", LayerFS: original}, "en", 1180, 760, false)
	click(t, tt, a.T("set.layerfs.edit"))
	click(t, tt, a.T("set.layerfs.reveal"))
	focusSetting(t, tt, a.T("set.layerfs.command"))
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("updated-program")
	focusSetting(t, tt, a.Tf("set.layerfs.arg", 1))
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("updated-argument")
	tt.Key(ui.Cmd, ui.KeyZ)
	if !tt.HasText(original.Args[0]) || tt.HasText("updated-argument") {
		t.Fatal("undo did not restore the visible argument")
	}
	click(t, tt, a.T("set.layerfs.consent"))
	click(t, tt, a.T("common.done"))
	waitForApplied(t, a, tt)
	got := a.cfg.base.FS.LayerFS
	if !f.called("save config") || a.cfg.revision != "rev-1+1" || a.cfg.dirty() ||
		got.Command != "updated-program" || !slices.Equal(got.Args, original.Args) {
		t.Fatal("Done did not commit the visible pair in one write")
	}
	if tt.HasText(got.Command) || tt.HasText(original.Args[0]) || tt.HasText("updated-argument") {
		t.Fatal("closing the editor exposed program values")
	}
}

func TestLayerFSProgramUndoRedoRevokesConsent(t *testing.T) {
	original := layerfs.Config{Command: "initial-program"}
	f, a, tt := layerFSWindow(t, store.FSConfig{Backend: "layerfs", LayerFS: original}, "en", 1180, 760, false)
	click(t, tt, a.T("set.layerfs.edit"))
	command := a.T("set.layerfs.command")
	focusSetting(t, tt, command)
	for _, value := range []string{"first-program", "second-program"} {
		tt.Key(ui.Cmd, ui.KeyA)
		tt.Type(value)
	}
	for _, step := range []struct {
		mod ui.Modifiers
		key ui.Key
	}{
		{ui.Cmd, ui.KeyZ},
		{ui.Cmd | ui.Shift, ui.KeyZ},
	} {
		click(t, tt, a.T("set.layerfs.consent"))
		focusSetting(t, tt, command)
		tt.Key(step.mod, step.key)
		if consent, ok := tt.AccessByRole(ui.RoleCheckBox, a.T("set.layerfs.consent")); !ok || consent.Checked || consent.Disabled {
			t.Fatal("a changed command must require fresh consent")
		}
		tt.Key(ui.Cmd, ui.KeyA)
		tt.Key(ui.Cmd, ui.KeyC)
		state := tt.TextInputState()
		field, ok := tt.AccessByRole(ui.RoleTextField, command)
		if !ok || !field.Password || field.Value != "" || !state.Traits.Secure || state.Text != "" || tt.Clipboard() != "" ||
			tt.HasText("first-program") || tt.HasText("second-program") {
			t.Fatal("history exposed a masked command")
		}
		assertLayerFSDoneBlocked(t, a, tt)
	}
	click(t, tt, a.T("set.layerfs.reveal"))
	if !tt.HasText("second-program") || f.called("save config") {
		t.Fatal("redo did not stay in the isolated editor")
	}
	click(t, tt, a.T("set.layerfs.consent"))
	click(t, tt, a.T("common.done"))
	waitForApplied(t, a, tt)
	if a.cfg.base.FS.LayerFS.Command != "second-program" || a.cfg.revision != "rev-1+1" || a.cfg.dirty() {
		t.Fatal("Done did not commit the redone command once")
	}
}

func TestLayerFSProgramReorderClearsStaleUndoHistory(t *testing.T) {
	original := layerfs.Config{Command: "prog", Args: []string{"alpha", "beta"}}
	f, a, tt := layerFSWindow(t, store.FSConfig{Backend: "layerfs", LayerFS: original}, "en", 1180, 760, false)
	click(t, tt, a.T("set.layerfs.edit"))
	click(t, tt, a.T("set.layerfs.reveal"))
	focusSetting(t, tt, a.Tf("set.layerfs.arg", 1))
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("gamma")
	click(t, tt, a.Tf("set.layerfs.down", 1))
	focusSetting(t, tt, a.Tf("set.layerfs.arg", 1))
	tt.Key(ui.Cmd, ui.KeyZ)
	click(t, tt, a.T("set.layerfs.consent"))
	click(t, tt, a.T("common.done"))
	waitForApplied(t, a, tt)
	got := a.cfg.base.FS.LayerFS.Args
	if !f.called("save config") || !slices.Equal(got, []string{"beta", "gamma"}) {
		t.Fatalf("undo after reorder corrupted moved argument: got %v, want [beta gamma]", got)
	}
}

func TestLayerFSProgramCancelReopenAndReset(t *testing.T) {
	original := layerfs.Config{Command: "private-program", Args: []string{"private-arg"}, WSLDistro: "example"}
	f, a, tt := layerFSWindow(t, store.FSConfig{Backend: "layerfs", LayerFS: original}, "en", 1180, 760, false)
	click(t, tt, a.T("set.layerfs.edit"))
	click(t, tt, a.T("set.layerfs.reveal"))
	if !tt.HasText(original.Command) || !tt.HasText(original.Args[0]) {
		t.Fatal("explicit reveal failed")
	}
	click(t, tt, a.Tf("set.layerfs.remove", 1))
	click(t, tt, a.T("set.layerfs.consent"))
	click(t, tt, a.T("common.cancel"))
	click(t, tt, a.T("set.layerfs.edit"))
	if tt.HasText(original.Command) || tt.HasText(original.Args[0]) || !tt.HasText(a.Tf("set.layerfs.arg", 1)) {
		t.Fatal("reopened dialog retained disclosure or cancelled edits")
	}
	focusSetting(t, tt, a.T("set.layerfs.command"))
	tt.Key(ui.Ctrl, ui.KeyA)
	tt.Key(0, ui.KeyBackspace)
	tt.Frame()
	if !tt.HasText(a.T("set.layerfs.missing")) {
		t.Fatal("missing command warning not shown")
	}
	assertLayerFSDoneBlocked(t, a, tt)
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	settleFrames(tt)
	if a.cfg.dirty() || f.called("save config") || tt.HasText(a.T("set.layerfs.consent")) {
		t.Fatal("cancel or escape did not discard the isolated edit")
	}
	click(t, tt, a.T("set.layerfs.edit"))
	click(t, tt, a.T("set.layerfs.reset"))
	assertLayerFSDoneBlocked(t, a, tt)
	click(t, tt, a.T("set.layerfs.consent"))
	click(t, tt, a.T("common.done"))
	waitForApplied(t, a, tt)
	got := a.cfg.base.FS.LayerFS
	if got.Command != "" || len(got.Args) != 0 || got.WSLDistro != "example" || a.cfg.revision != "rev-1+1" {
		t.Fatal("reset did not commit just the program and arguments")
	}
}

func TestWorkbenchShotsLayerFS(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir == "" {
		t.Skip("set MARGO_WORKBENCH_SHOTS to render LayerFS settings")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, dark := range []bool{false, true} {
		theme := "light"
		if dark {
			theme = "dark"
		}
		for _, lang := range []string{"zh", "en", "ja"} {
			t.Run(lang+"-"+theme, func(t *testing.T) {
				w, h := float32(800), float32(560)
				if lang == "zh" {
					w, h = 1164, 721
				}
				c := layerfs.Config{Command: "sample-program", Args: []string{"--option", ""}}
				f := sampleClient()
				f.config.Config.FS = store.FSConfig{Backend: "layerfs", LayerFS: c}
				a := newTestApp(f)
				a.drain()
				a.mu.Lock()
				a.lang = lang
				a.mu.Unlock()
				a.jumpSettings("fs")
				tt := openTester(t, a.View, w, h, ui.TesterOptions{Dark: dark})
				defer a.stopAssistantStream()
				settleFrames(tt)
				shot := func(name string) {
					settleFrames(tt)
					if tt.HasText(c.Command) || tt.HasText(c.Args[0]) {
						t.Fatal("would capture an unmasked program")
					}
					writePNG(t, filepath.Join(dir, "layerfs-"+lang+"-"+name+"-"+theme+".png"), tt)
				}
				shot("settings")
				if err := tt.Focus(a.T("set.layerfs.edit")); err != nil {
					t.Fatal(err)
				}
				tt.Key(0, ui.KeyEnter)
				settleFrames(tt)
				if !tt.HasText(a.T("set.layerfs.risk")) {
					t.Fatal("missing risk warning")
				}
				shot("program")
				if a.cfg.dirty() || f.called("save config") {
					t.Fatal("opening a dialog changed configuration")
				}
			})
		}
	}
}
