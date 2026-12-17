package tray

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"runtime"
)

type Prefs struct {
	Theme         string        `json:"theme"`
	Notifications *bool         `json:"notifications,omitempty"`
	Setup         SetupProgress `json:"setup,omitzero"`
}

func defaultNotificationsEnabled() bool {
	return defaultNotificationsEnabledForOS(runtime.GOOS)
}

func defaultNotificationsEnabledForOS(goos string) bool {
	return goos != "windows"
}

func (p Prefs) NotificationsEnabled() bool {
	return p.notificationsEnabledForOS(runtime.GOOS)
}

func (p Prefs) notificationsEnabledForOS(goos string) bool {
	if p.Notifications != nil {
		return *p.Notifications
	}
	return defaultNotificationsEnabledForOS(goos)
}

func (p Prefs) ThemeMode() int {
	switch p.Theme {
	case "light":
		return 1
	case "dark":
		return 2
	default:
		return 0
	}
}

func PrefsForThemeMode(mode int) Prefs {
	switch mode {
	case 1:
		return Prefs{Theme: "light"}
	case 2:
		return Prefs{Theme: "dark"}
	default:
		return Prefs{Theme: "system"}
	}
}

func DefaultPrefsPath() string {
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, "margo", "tray.json")
}

func LoadPrefs(path string) (Prefs, error) {
	prefs := Prefs{Theme: "system"}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return prefs, nil
	}
	if err != nil {
		return prefs, err
	}
	if err := json.Unmarshal(data, &prefs); err != nil {
		return Prefs{Theme: "system"}, err
	}
	switch prefs.Theme {
	case "":
		prefs.Theme = "system"
	case "system", "light", "dark":
	default:
		return Prefs{Theme: "system"}, errors.New("unknown tray theme preference")
	}
	return prefs, nil
}

func SavePrefs(path string, prefs Prefs) error {
	if prefs.Theme == "" {
		prefs.Theme = "system"
	}
	switch prefs.Theme {
	case "system", "light", "dark":
	default:
		return errors.New("unknown tray theme preference")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(prefs, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".tray-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	ok = true
	return nil
}

// SetupProgress records only local onboarding decisions. It has no authority
// over model selection, repository scope, credentials or auto-post settings.
type SetupProgress struct {
	SkipModel   bool `json:"skip_model,omitempty"`
	SkipScope   bool `json:"skip_scope,omitempty"`
	SkipPublish bool `json:"skip_publish,omitempty"`
	ManualOnly  bool `json:"manual_only,omitempty"`
	KeepLocal   bool `json:"keep_local,omitempty"`
	Hidden      bool `json:"hidden,omitempty"`
}

// BindPrefsFile reloads before each explicit edit. Never replace unreadable
// preferences; once repaired, apply only the user's change to the current file.
func (m *Model) BindPrefsFile(path string) {
	m.bindPrefs(func() (Prefs, error) {
		prefs, err := LoadPrefs(path)
		if err != nil {
			log.Printf("read tray preferences %s: %v", path, err)
		}
		return prefs, err
	}, func(p Prefs) error {
		err := SavePrefs(path, p)
		if err != nil {
			log.Printf("save tray preferences %s: %v", path, err)
		}
		return err
	})
}

// BindPrefs installs both UI callbacks over the same loaded preferences.
func (m *Model) BindPrefs(prefs Prefs, save func(Prefs) error) {
	m.bindPrefs(func() (Prefs, error) { return prefs, nil }, func(next Prefs) error {
		if err := save(next); err != nil {
			return err
		}
		prefs = next
		return nil
	})
}

func (m *Model) bindPrefs(load func() (Prefs, error), save func(Prefs) error) {
	prefs, _ := load()
	m.SetThemeMode(prefs.ThemeMode())
	m.SetNotificationsEnabled(prefs.NotificationsEnabled())
	m.setup.progress = prefs.Setup
	m.OnThemeChange = func(mode int) {
		if next, err := load(); err == nil {
			next.Theme = PrefsForThemeMode(mode).Theme
			_ = save(next)
		}
	}
	m.OnNotificationsChange = func(enabled bool) {
		if next, err := load(); err == nil {
			v := enabled
			next.Notifications = &v
			_ = save(next)
		}
	}
	m.setup.persist = func(change func(*SetupProgress)) (SetupProgress, error) {
		next, err := load()
		if err != nil {
			return SetupProgress{}, err
		}
		change(&next.Setup)
		return next.Setup, save(next)
	}
}
