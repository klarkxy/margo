package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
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

func TestConfigVersionKeepsUnrepairedSelectors(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Watch.Authors = []string{" MEMBER "}
	raw, err := encodeConfigFile(cfg)
	if err != nil || !bytes.Contains(raw, []byte(`" MEMBER "`)) || bytes.Contains(raw, []byte("config_version")) {
		t.Fatalf("invalid legacy selectors normalized or dropped: %s, %v", raw, err)
	}
}

func TestConfigVersionRefusesUnknownFiles(t *testing.T) {
	t.Cleanup(SetConfigDirForTest(t.TempDir()))
	path, _ := ConfigPath()
	for _, v := range []string{"2", "-1", "0", "null", `"1"`, "true"} {
		raw := []byte(`{"config_version":` + v + `,"watch":{"auto_post":true}}`)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("read %s: %v", v, err)
		}
		if err := SaveConfig(DefaultConfig()); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("unconditional save %s: %v", v, err)
		}
		if _, err := SaveConfigAtRevision(DefaultConfig(), configRevision(raw)); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("revision save %s: %v", v, err)
		}
		if after, _ := os.ReadFile(path); !bytes.Equal(raw, after) {
			t.Fatalf("overwrote unsupported version %s", v)
		}
	}
}
