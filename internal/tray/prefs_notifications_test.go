package tray

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestNotificationPrefsDefaultsAndPersistence(t *testing.T) {
	if defaultNotificationsEnabledForOS("windows") {
		t.Fatal("windows should disable desktop notifications by default")
	}
	for _, goos := range []string{"darwin", "linux"} {
		if !defaultNotificationsEnabledForOS(goos) {
			t.Fatalf("%s should enable desktop notifications by default", goos)
		}
	}

	var unset Prefs
	if unset.notificationsEnabledForOS("windows") {
		t.Fatal("unset prefs on windows should default to disabled")
	}
	if !unset.notificationsEnabledForOS("darwin") || !unset.notificationsEnabledForOS("linux") {
		t.Fatal("unset prefs on non-windows should default to enabled")
	}

	on, off := true, false
	for _, goos := range []string{"windows", "darwin", "linux"} {
		if !(Prefs{Notifications: &on}).notificationsEnabledForOS(goos) {
			t.Fatalf("explicit true ignored on %s", goos)
		}
		if (Prefs{Notifications: &off}).notificationsEnabledForOS(goos) {
			t.Fatalf("explicit false ignored on %s", goos)
		}
	}

	path := filepath.Join(t.TempDir(), "tray.json")
	prefs, err := LoadPrefs(path)
	if err != nil {
		t.Fatalf("load missing prefs: %v", err)
	}
	if prefs.Notifications != nil {
		t.Fatalf("missing prefs Notifications = %v, want nil", *prefs.Notifications)
	}
	if got, want := prefs.NotificationsEnabled(), runtime.GOOS != "windows"; got != want {
		t.Fatalf("missing prefs NotificationsEnabled() = %v, want %v", got, want)
	}

	if err := os.WriteFile(path, []byte(`{"theme":"dark"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	prefs, err = LoadPrefs(path)
	if err != nil {
		t.Fatalf("load legacy prefs: %v", err)
	}
	if prefs.Notifications != nil {
		t.Fatalf("legacy prefs Notifications = %v, want nil", *prefs.Notifications)
	}

	for _, want := range []bool{true, false} {
		v := want
		if err := SavePrefs(path, Prefs{Theme: "dark", Notifications: &v, Setup: SetupProgress{Hidden: true}}); err != nil {
			t.Fatalf("save prefs (%v): %v", want, err)
		}
		got, err := LoadPrefs(path)
		if err != nil {
			t.Fatalf("reload prefs (%v): %v", want, err)
		}
		if got.Notifications == nil || *got.Notifications != want {
			t.Fatalf("reloaded Notifications = %v, want %v", got.Notifications, want)
		}
		if got.Theme != "dark" || !got.Setup.Hidden {
			t.Fatalf("reload lost sibling prefs: %+v", got)
		}
	}
}

func TestSetNotificationsEnabledNotifiesOnlyOnChange(t *testing.T) {
	m := &Model{}
	initial := defaultNotificationsEnabled()
	if got := m.NotificationsEnabled(); got != initial {
		t.Fatalf("initial NotificationsEnabled() = %v, want %v", got, initial)
	}
	var calls []bool
	m.OnNotificationsChange = func(enabled bool) { calls = append(calls, enabled) }

	m.SetNotificationsEnabled(initial)
	m.SetNotificationsEnabled(!initial)
	m.SetNotificationsEnabled(!initial)
	m.SetNotificationsEnabled(initial)

	want := []bool{!initial, initial}
	if !slices.Equal(calls, want) {
		t.Fatalf("notification change calls = %v, want %v", calls, want)
	}
}

func TestSettingsUINotificationToggleAppliesImmediately(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tray.json")
	if err := os.WriteFile(path, []byte(`{"theme":"dark","setup":{"hidden":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m := NewModel(&fakeClient{
		status: api.Status{Language: "en", APIVersion: api.APIVersion},
		cfg:    store.DefaultConfig(),
		hasCfg: true,
	})
	m.BindPrefsFile(path)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubUI)

	initial := m.NotificationsEnabled()
	v := ui.NewTester(m.View, 1180, 760)
	if err := v.Click(m.Text("cfgNotifications")); err != nil {
		t.Fatalf("click notifications switch: %v", err)
	}
	if got := m.NotificationsEnabled(); got == initial {
		t.Fatalf("switch click did not toggle notifications: still %v", got)
	}
	if m.cfgDirty {
		t.Fatal("toggling tray notifications should not mark service config dirty")
	}
	prefs, err := LoadPrefs(path)
	if err != nil {
		t.Fatalf("load persisted prefs: %v", err)
	}
	if prefs.Notifications == nil || *prefs.Notifications != !initial {
		t.Fatalf("persisted Notifications = %v, want %v", prefs.Notifications, !initial)
	}
	if prefs.Theme != "dark" || !prefs.Setup.Hidden {
		t.Fatalf("toggling notifications clobbered sibling prefs: %+v", prefs)
	}
}

func TestBindPrefsFilePreservesCorruptFileOnNotificationToggle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tray.json")
	broken := `{"theme":"auto"}`
	if err := os.WriteFile(path, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	m := NewModel(&fakeClient{})
	m.BindPrefsFile(path)
	m.SetNotificationsEnabled(!m.NotificationsEnabled())
	data, err := os.ReadFile(path)
	if err != nil || string(data) != broken {
		t.Fatalf("corrupt prefs file overwritten: data=%q err=%v", string(data), err)
	}
}
