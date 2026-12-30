package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestConfigVersionControlsDefaults(t *testing.T) {
	for _, tc := range []struct {
		input string
		count int
	}{
		{`{"config_version":1}`, 0},
		{`{"config_version":1,"watch":{"auto_post":true},"routes":[]}`, 0},
		{`{"config_version":1,"routes":[{"who":["requested"],"action":"review"}]}`, 1},
		{`{"routes":[{"who":["requested"],"action":"review"}]}`, 2},
	} {
		dir := t.TempDir()
		t.Cleanup(SetConfigDirForTest(dir))
		path := filepath.Join(dir, "config.json")
		raw := []byte(tc.input)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		cfg, rev, err := LoadConfigRevision()
		if err != nil || len(cfg.Routes) != tc.count || rev != configRevision(raw) {
			t.Fatalf("initial routes=%+v err=%v", cfg.Routes, err)
		}
		if _, err := SaveConfigAtRevision(cfg, rev); err != nil {
			t.Fatal(err)
		}
		after, err := LoadConfig()
		if err != nil || !reflect.DeepEqual(EffectiveRoutes(cfg), EffectiveRoutes(after)) || cfg.Watch.AutoPost != after.Watch.AutoPost {
			t.Fatalf("round trip %+v: %v", after, err)
		}
	}
}

func TestCompactConfigPreservesOverrides(t *testing.T) {
	t.Cleanup(SetConfigDirForTest(t.TempDir()))
	cfg := DefaultConfig()
	off, zero := false, 0
	cfg.Language = "en"
	cfg.Watch.MaxRetries = &zero
	cfg.Watch.WaitForChecks = &off
	cfg.Watch.Limits.TokensPerDay = 9007199254740993
	cfg.Timeout = "0s"
	cfg.ConservativeFilter = &off
	cfg.Models = map[string]ModelSettings{"example": {}}
	cfg.Repos = []RepoConfig{{Name: "acme/app", AutoPost: &off}}
	cfg.Repos[0].SetWatchMode(RepoWatchInclude)
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	data, err := ReadConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	if unknown, err := UnknownConfigKeys(data); err != nil || len(unknown) != 0 {
		t.Fatalf("unknown=%+v err=%v", unknown, err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if string(doc["config_version"]) != "1" || strings.Contains(string(data), "_migrated") || strings.Contains(string(data), "max_jobs") || doc["logs"] != nil || doc["labels"] != nil || doc["github"] != nil || doc["effort"] != nil {
		t.Fatalf("verbose config: %s", data)
	}
	got, err := LoadConfig()
	if err != nil || !reflect.DeepEqual(cfg, got) {
		t.Fatalf("round trip mismatch: %#v / %#v, %v", cfg, got, err)
	}
}

func TestConfigUpgradeBacksUpExactRevision(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	path := filepath.Join(dir, "config.json")
	raw := []byte("{\n  \"watch\": {\"max_jobs\": 8, \"authors\": []}, \"concurrency\": 4\n}\n")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, rev, err := LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	backup := ConfigBackupPath(path, rev)
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatal("read created a backup")
	}
	if err := os.WriteFile(backup, []byte("different"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveConfigAtRevision(cfg, rev); err == nil {
		t.Fatal("overwrote mismatched backup")
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, got) {
		t.Fatal("unsuccessful backup changed config")
	}
	if err := os.Remove(backup); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveConfigAtRevision(cfg, rev); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(backup); err != nil || !bytes.Equal(raw, got) {
		t.Fatal("missing original bytes")
	}
	got, err := LoadConfig()
	if err != nil || len(EffectiveRoutes(got)) != 0 || got.Concurrency != 4 || got.Watch.MaxJobs != 0 {
		t.Fatalf("changed migrated settings: %+v %v", got, err)
	}
}

func TestConfigVersionRejectsUnrepairedSelectorsOnSave(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	path := filepath.Join(dir, "config.json")
	raw := []byte(`{"watch":{"authors":[" MEMBER "],"auto_post":true}}`)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, rev, err := LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	edited := cfg
	edited.Language = "en"
	if _, err := SaveConfigAtRevision(edited, rev); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for non-stop edit with unrepaired legacy selectors, got %v", err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, after) {
		t.Fatalf("rejected save modified file: %v", err)
	}
	// An exact emergency auto-post stop succeeds while preserving the malformed
	// legacy selector unversioned for repair.
	cfg.Watch.AutoPost = false
	if _, err := SaveConfigAtRevision(cfg, rev); err != nil {
		t.Fatalf("emergency auto-post stop failed: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(after, []byte(`" MEMBER "`)) || bytes.Contains(after, []byte("config_version")) {
		t.Fatalf("emergency stop normalized or versioned unrepaired selectors: %s, %v", after, err)
	}
}

func TestConfigVersionRefusesUnknownFiles(t *testing.T) {
	t.Cleanup(SetConfigDirForTest(t.TempDir()))
	path, _ := ConfigPath()
	for _, rawStr := range []string{
		`{"config_version":2,"watch":{"auto_post":true}}`,
		`{"config_version":-1,"watch":{"auto_post":true}}`,
		`{"config_version":0,"watch":{"auto_post":true}}`,
		`{"config_version":null,"watch":{"auto_post":true}}`,
		`{"config_version":"1","watch":{"auto_post":true}}`,
		`{"config_version":true,"watch":{"auto_post":true}}`,
		`{"config_version":2,"config_version":1,"routes":[]}`,
		`{"CONFIG_VERSION":2,"config_version":1,"routes":[]}`,
		`{"config_version":1,"config_version":1,"routes":[]}`,
	} {
		raw := []byte(rawStr)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("read %s: %v", rawStr, err)
		}
		if err := SaveConfig(DefaultConfig()); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("unconditional save %s: %v", rawStr, err)
		}
		if _, err := SaveConfigAtRevision(DefaultConfig(), configRevision(raw)); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("revision save %s: %v", rawStr, err)
		}
		if after, _ := os.ReadFile(path); !bytes.Equal(raw, after) {
			t.Fatalf("overwrote unsupported version %s", rawStr)
		}
	}
}

func TestLegacyConfigNoticesSkipsPreviewForInvalidOrVersionedFiles(t *testing.T) {
	for _, raw := range []string{
		`{"config_version":null,"repos":[{"name":"acme/app","watch_mode":"inherit"}]}`,
		`{"CONFIG_VERSION":1,"repos":[{"name":"acme/app","watch_mode":"inherit"}]}`,
		`{"config_version":2,"repos":[{"name":"acme/app","watch_mode":"inherit"}]}`,
	} {
		notices, err := LegacyConfigNotices([]byte(raw))
		if err != nil {
			t.Fatalf("LegacyConfigNotices(%s): %v", raw, err)
		}
		for _, n := range notices {
			if n.Code == NoticeLegacyInheritExcluded {
				t.Fatalf("unexpected legacy inherit exclusion notice for %s: %+v", raw, notices)
			}
		}
	}
}

func TestConfigBackupRefusesOverwritingBackupSymlinkTarget(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	path := filepath.Join(dir, "config.json")
	raw := []byte(`{"watch":{"owners":["acme"]},"repos":[{"name":"acme/app","watch":true}]}`)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, rev, err := LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SaveConfigAtRevision(cfg, rev); err != nil {
		t.Fatal(err)
	}
	backup := ConfigBackupPath(path, rev)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(backup, path); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("create symlink: %v", err)
		}
		t.Fatal(err)
	}
	rolledBack, rbRev, err := LoadConfigRevision()
	if err != nil || rbRev != rev {
		t.Fatalf("reload rolled-back symlink: rev=%q err=%v", rbRev, err)
	}
	rolledBack.Language = "en"
	if _, err := SaveConfigAtRevision(rolledBack, rbRev); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig when config symlink targets backup, got %v", err)
	}
	if got, err := os.ReadFile(backup); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("backup file was overwritten: %s, %v", got, err)
	}
}

func TestConfigBackupDetectsSymlinkRetargetToIdenticalFile(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	raw := []byte(`{"model":"old"}`)
	fileA := filepath.Join(dir, "a.json")
	fileB := filepath.Join(dir, "b.json")
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(fileA, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fileA, path); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("create symlink: %v", err)
		}
		t.Fatal(err)
	}
	cfg, rev, err := LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Model = "new"
	prevHook := testAfterLegacyBackup
	t.Cleanup(func() { testAfterLegacyBackup = prevHook })
	testAfterLegacyBackup = func() {
		_ = os.Remove(path)
		_ = os.Symlink(fileB, path)
	}
	if _, err := SaveConfigAtRevision(cfg, rev); !errors.Is(err, ErrConfigConflict) {
		t.Fatalf("expected ErrConfigConflict when symlink retargets during backup, got %v", err)
	}
	if got, err := os.ReadFile(fileA); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("a.json modified: %s, %v", got, err)
	}
	if got, err := os.ReadFile(fileB); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("b.json modified: %s, %v", got, err)
	}
}
