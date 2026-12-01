package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadConfigIgnoresLegacyVerifyField(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("APPDATA", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	configDir := filepath.Join(dir, "margo")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"model":"model","language":"en","verify":"independent","plan":"groups"}` + "\n")
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "model" || cfg.Language != "en" || cfg.Plan != "groups" || cfg.Concurrency != 3 {
		t.Fatalf("bad config: %#v", cfg)
	}
}
