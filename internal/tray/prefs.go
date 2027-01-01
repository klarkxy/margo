package tray

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sync"

	"github.com/klarkxy/margo/internal/state"
)

// Prefs are the preferences of this computer's window, kept apart from the
// service configuration.
type Prefs struct {
	Removed       map[string]map[string]removedPR `json:"removed_prs,omitempty"`
	Language      string                          `json:"language,omitempty"`
	Theme         string                          `json:"theme"`
	Notifications *bool                           `json:"notifications,omitempty"`
	Setup         SetupProgress                   `json:"setup,omitzero"`
}

// SetupProgress records only local onboarding decisions.
type SetupProgress struct {
	Hidden bool `json:"hidden,omitempty"`
}

// ThemeMode is 0 for the system appearance, 1 for light and 2 for dark.
func (p Prefs) ThemeMode() int {
	switch p.Theme {
	case "light":
		return 1
	case "dark":
		return 2
	}
	return 0
}

func themeName(mode int) string {
	switch mode {
	case 1:
		return "light"
	case 2:
		return "dark"
	}
	return "system"
}

// DefaultPrefsPath is where the window keeps its preferences.
func DefaultPrefsPath() string {
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, "margo", "tray.json")
}

// LoadPrefs reads preferences; a missing file gives the defaults.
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

// SavePrefs writes preferences atomically.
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
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := state.RenameFile(tmpName, path); err != nil {
		return err
	}
	ok = true
	return nil
}

// prefsBinding reloads before each edit so an unreadable file is never
// replaced, and applies only the user's change.
type prefsBinding struct {
	mu   sync.Mutex
	load func() (Prefs, error)
	save func(Prefs) error
}

func (b *prefsBinding) update(change func(*Prefs)) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.load == nil || b.save == nil {
		return nil
	}
	next, err := b.load()
	if err != nil {
		return err
	}
	change(&next)
	return b.save(next)
}

// BindPrefsFile loads preferences from path and saves edits back to it.
func (a *App) BindPrefsFile(path string) {
	a.BindPrefs(func() (Prefs, error) {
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

// BindPrefsUnavailable records that local preferences cannot be persisted so
// actions requiring durability fail instead of silently succeeding in memory.
func (a *App) BindPrefsUnavailable(err error) {
	if err == nil {
		err = errors.New("preferences storage unavailable")
	}
	a.BindPrefs(func() (Prefs, error) { return Prefs{Theme: "system"}, err }, func(Prefs) error { return err })
}

// BindPrefs installs preference storage. Call it before the window shows.
func (a *App) BindPrefs(load func() (Prefs, error), save func(Prefs) error) {
	prefs, _ := load()
	a.prefs.mu.Lock()
	a.prefs.load, a.prefs.save = load, save
	a.prefs.mu.Unlock()
	a.theme = prefs.ThemeMode()
	a.setup.hidden = prefs.Setup.Hidden
	a.mu.Lock()
	a.removed = prefs.Removed
	a.uiLang = prefs.Language
	if a.uiLang != "" {
		a.lang = normalizeLanguage(a.uiLang)
	}
	a.notifyOn = prefs.Notifications != nil && *prefs.Notifications
	if a.last != nil {
		a.last = a.last.withRemoved(a.removed)
		a.summary = summarize(a.last)
	}
	a.mu.Unlock()
	if a.snap != nil {
		a.snap = a.snap.withRemoved(a.removed)
	}
}

// setThemeMode changes and persists the theme preference. UI thread.
func (a *App) setThemeMode(mode int) {
	a.theme = mode
	name := themeName(mode)
	a.prefs.update(func(p *Prefs) { p.Theme = name })
}

// setSetupHidden persists dismissing the first-run checklist. UI thread.
func (a *App) setSetupHidden(hidden bool) {
	a.setup.hidden = hidden
	a.prefs.update(func(p *Prefs) { p.Setup.Hidden = hidden })
}
