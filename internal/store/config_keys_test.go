package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDuplicateConfigKeys(t *testing.T) {
	for _, tc := range []struct {
		raw, path string
	}{
		{`{"model":"secret-one","model":"secret-two"}`, "model"},
		{`{"mo\u0064el":null,"model":"secret"}`, "model"},
		{`{"MoDeL":"secret-one","MODEL":"secret-two"}`, "model"},
		{`{"rules_migrated":false,"RULES_MIGRATED":true}`, "rules_migrated"},
		{`{"WATCH":{"Limits":{"PER_HOUR":1,"per_hour":2}}}`, "watch.limits.per_hour"},
		{`{"repos":[{},{"name":"secret-one","Name":"secret-two"}]}`, "repos[1].name"},
		{`{"models":{"gateway/M":{},"gateway/M":{}}}`, `models["gateway/M"]`},
		{`{"models":{"gateway/M":{"effort":"secret","EFFORT":null}}}`, `models["gateway/M"].effort`},
		{`{"future":[{"nested":1,"nested":2}]}`, "future[0].nested"},
		{`{"a.b":null,"a.b":false}`, `["a.b"]`},
	} {
		_, err := UnknownConfigKeys([]byte(tc.raw))
		if err == nil || !strings.Contains(err.Error(), "duplicate") || !strings.Contains(err.Error(), tc.path) || strings.Contains(err.Error(), "secret") {
			t.Errorf("expected duplicate key at %s without values, got %v", tc.path, err)
		}
	}
}

func TestConfigKeyScopes(t *testing.T) {
	raw := []byte(`{"models":{"gateway/M":{"effort":"low"},"gateway/m":{"effort":"high"}},"repos":[{"name":"acme/one"},{"name":"acme/two"}],"future":{"x":1,"X":2}}`)
	unknown, err := UnknownConfigKeys(raw)
	if err != nil || len(unknown) != 1 || unknown[0].Path != "future" {
		t.Fatalf("separate objects, model IDs and unknown keys: %v, %v", unknown, err)
	}
}

func TestDuplicateConfigBlocksMigrationAndTypedSave(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	path := filepath.Join(dir, "config.json")
	raw := []byte(`{"model":"gateway/secret-one","model":"gateway/secret-two"}`)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	check := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "duplicate") || !strings.Contains(err.Error(), "model") || strings.Contains(err.Error(), "secret") {
			t.Fatalf("expected invalid config with duplicate model and no values, got %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != string(raw) {
			t.Fatalf("config changed: %v", err)
		}
	}
	_, rev, err := LoadConfigRevision()
	check(err)
	if rev != "" {
		t.Fatalf("unexpected revision without fallback: %q", rev)
	}
	lastGood := DefaultConfig()
	lastGood.Language = "en"
	got, rev, err := LoadConfigRevisionWithFallback(lastGood)
	check(err)
	if got.Language != lastGood.Language || rev != configRevision(raw) {
		t.Fatal("expected last good config and revision of rejected bytes")
	}
	check(SaveConfig(lastGood))
	_, err = SaveConfigAtRevision(lastGood, rev)
	check(err)
}

func TestDuplicateConfigSkipsLegacyNoticeValues(t *testing.T) {
	notices, err := LegacyConfigNotices([]byte(`{"repos":[{"path":"secret-one","path":"secret-two"}]}`))
	if err == nil || len(notices) != 0 || strings.Contains(err.Error(), "secret") {
		t.Fatal("duplicate paths must not produce notices with config values")
	}
}

func TestConfigSyntaxErrorStillRepairable(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	raw := []byte(`{"model":`)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveConfigAtRevision(DefaultConfig(), configRevision(raw)); err != nil {
		t.Fatalf("repair malformed config at exact revision: %v", err)
	}
	if _, err := LoadConfig(); err != nil {
		t.Fatal(err)
	}
}
