package store

import (
	"errors"
	"testing"

	"github.com/klarkxy/margo/internal/layerfs"
)

func TestSnapshotConfig(t *testing.T) {
	IsolateUserDirsForTest(t)
	cfg := DefaultConfig()
	check := func(want map[string]string, source string) {
		t.Helper()
		settings, err := ExplainConfig(cfg, ExplainScope{})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range settings {
			if value, ok := want[s.Key]; ok && s.Value == value && s.Source == source {
				delete(want, s.Key)
			}
		}
		if len(want) != 0 {
			t.Fatalf("missing %s settings %v", source, want)
		}
	}
	check(map[string]string{"snapshot_backend": "worktree", "layerfs.sync_timeout": "60s", "layerfs.call_timeout": "15s"}, "default")
	cfg.SnapshotBackend = "auto"
	cfg.LayerFS = layerfs.Config{Command: "custom", WSLDistro: "Ubuntu", SyncTimeout: "2m", CallTimeout: "9s"}
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig()
	if err != nil || got.SnapshotBackend != cfg.SnapshotBackend || got.LayerFS != cfg.LayerFS {
		t.Fatalf("loaded %q %+v, err %v", got.SnapshotBackend, got.LayerFS, err)
	}
	check(map[string]string{"snapshot_backend": "auto", "layerfs.command": "custom", "layerfs.wsl_distro": "Ubuntu", "layerfs.sync_timeout": "2m", "layerfs.call_timeout": "9s"}, "config")
	unknown, err := UnknownConfigKeys([]byte(`{"snapshot_backend":"auto","layerfs":{"command":"","wsl_distro":"","sync_timeout":"2m","call_timeout":"9s","typo":true}}`))
	if err != nil || len(unknown) != 1 || unknown[0].Path != "layerfs.typo" {
		t.Fatalf("unknown = %v, err %v", unknown, err)
	}
	for _, invalid := range []Config{
		{SnapshotBackend: "layerfs-strict"}, {SnapshotBackend: "unknown"},
		{LayerFS: layerfs.Config{CallTimeout: "0s"}}, {LayerFS: layerfs.Config{SyncTimeout: "-1m"}},
		{LayerFS: layerfs.Config{SyncTimeout: "invalid"}}, {LayerFS: layerfs.Config{Command: " "}},
	} {
		if err := SaveConfig(invalid); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("save %+v: %v", invalid, err)
		}
	}
}
