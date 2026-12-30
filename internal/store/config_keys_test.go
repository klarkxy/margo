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

func TestMigrationUpdatesCaseVariantKeysWithoutCreatingDuplicates(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{
			name: "rules migrated uppercase variant",
			raw:  `{"RULES_MIGRATED":false,"WATCH":{"OWNERS":["acme"]},"REPOS":[{"NAME":"acme/app","WATCH_MODE":"include"}]}`,
		},
		{
			name: "model selections migrated uppercase variant",
			raw:  `{"MODEL_SELECTIONS_MIGRATED":false,"model":"gateway/model"}`,
		},
		{
			name: "model override merge folds struct fields",
			raw:  `{"models":{"gateway/m":{"effort":"low","IDLE_TIMEOUT":"1m"},"//gateway/m":{"EFFORT":"high"}}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Cleanup(SetConfigDirForTest(dir))
			path := filepath.Join(dir, "config.json")
			if err := os.WriteFile(path, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			first, rev1, err := LoadConfigRevision()
			if err != nil {
				t.Fatalf("first LoadConfigRevision failed: %v", err)
			}
			second, rev2, err := LoadConfigRevision()
			if err != nil {
				t.Fatalf("second LoadConfigRevision failed: %v", err)
			}
			if rev1 != rev2 || first.Model != second.Model {
				t.Fatalf("reload mismatch: rev %q vs %q, model %q vs %q", rev1, rev2, first.Model, second.Model)
			}
		})
	}
}

func TestDuplicateKeyTakesPrecedenceOverUnknownKeyOnTypedSave(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	path := filepath.Join(dir, "config.json")
	raw := []byte(`{"future_setting":1,"model":"gateway/secret-one","MODEL":"gateway/secret-two"}`)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	err := SaveConfig(DefaultConfig())
	if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "duplicate") || !strings.Contains(err.Error(), "model") || strings.Contains(err.Error(), "unrecognized") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("expected duplicate-key ErrInvalidConfig ahead of unknown-key check, got %v", err)
	}
}
