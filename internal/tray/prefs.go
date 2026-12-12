package tray

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

type Prefs struct {
	Theme string `json:"theme"`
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
