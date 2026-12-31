package store

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/layerfs"
)

func TestValidFSBackend(t *testing.T) {
	for _, valid := range []string{"local", "git-tree", "layerfs"} {
		if !ValidFSBackend(valid) {
			t.Errorf("ValidFSBackend(%q) = false, want true", valid)
		}
		if !ValidCLIFSBackend(valid) {
			t.Errorf("ValidCLIFSBackend(%q) = false, want true", valid)
		}
	}
	if ValidFSBackend("layerfs-strict") {
		t.Error("ValidFSBackend(layerfs-strict) = true, want false")
	}
	if !ValidCLIFSBackend("layerfs-strict") {
		t.Error("ValidCLIFSBackend(layerfs-strict) = false, want true")
	}
	for _, invalid := range []string{"", "auto", "worktree", "unknown"} {
		if ValidFSBackend(invalid) {
			t.Errorf("ValidFSBackend(%q) = true, want false", invalid)
		}
		if ValidCLIFSBackend(invalid) {
			t.Errorf("ValidCLIFSBackend(%q) = true, want false", invalid)
		}
	}
}

func TestFSConfig(t *testing.T) {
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
	check(map[string]string{
		"fs.backend":              "git-tree",
		"fs.layerfs.command":      "layerfs",
		"fs.layerfs.args":         "(none)",
		"fs.layerfs.root":         "(default)",
		"fs.layerfs.wsl_distro":   "(default)",
		"fs.layerfs.sync_timeout": "60s",
		"fs.layerfs.call_timeout": "15s",
	}, "default")

	if data, err := json.Marshal(cfg); err != nil {
		t.Fatal(err)
	} else if strings.Contains(string(data), `"fs"`) {
		t.Fatalf("zero FSConfig should be omitted via omitzero, got %s", data)
	}

	cfg.FS = FSConfig{
		Backend: "layerfs",
		LayerFS: layerfs.Config{
			Command:     "docker",
			Args:        []string{"exec", "-i", "margo-layerfs", "layerfs"},
			Root:        "/data/layerfs",
			WSLDistro:   "Ubuntu",
			SyncTimeout: "2m",
			CallTimeout: "9s",
		},
	}
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got.FS.Backend != cfg.FS.Backend ||
		got.FS.LayerFS.Command != cfg.FS.LayerFS.Command ||
		!slices.Equal(got.FS.LayerFS.Args, cfg.FS.LayerFS.Args) ||
		got.FS.LayerFS.Root != cfg.FS.LayerFS.Root ||
		got.FS.LayerFS.WSLDistro != cfg.FS.LayerFS.WSLDistro ||
		got.FS.LayerFS.SyncTimeout != cfg.FS.LayerFS.SyncTimeout ||
		got.FS.LayerFS.CallTimeout != cfg.FS.LayerFS.CallTimeout {
		t.Fatalf("loaded %+v, want %+v", got.FS, cfg.FS)
	}
	check(map[string]string{
		"fs.backend":              "layerfs",
		"fs.layerfs.command":      "docker",
		"fs.layerfs.args":         "exec -i margo-layerfs layerfs",
		"fs.layerfs.root":         "/data/layerfs",
		"fs.layerfs.wsl_distro":   "Ubuntu",
		"fs.layerfs.sync_timeout": "2m",
		"fs.layerfs.call_timeout": "9s",
	}, "config")

	cfg.FS.LayerFS.Args = []string{"exec", "-i", "my container", "layerfs"}
	check(map[string]string{
		"fs.layerfs.args": `exec -i "my container" layerfs`,
	}, "config")

	for _, backend := range []string{"local", "git-tree", "layerfs"} {
		c := DefaultConfig()
		c.FS.Backend = backend
		if err := SaveConfig(c); err != nil {
			t.Fatalf("SaveConfig backend %q: %v", backend, err)
		}
	}

	validJSON := []byte(`{"fs":{"backend":"layerfs","layerfs":{"command":"docker","args":["exec","-i","margo-layerfs","layerfs"],"root":"/data/layerfs","wsl_distro":"","sync_timeout":"2m","call_timeout":"9s"}}}`)
	if unknown, err := UnknownConfigKeys(validJSON); err != nil || len(unknown) != 0 {
		t.Fatalf("valid fs config unknown = %v, err %v", unknown, err)
	}

	unknown, err := UnknownConfigKeys([]byte(`{"snapshot_backend":"auto","layerfs":{"command":"x"},"fs":{"backend":"layerfs","layerfs":{"typo":true}}}`))
	if err != nil {
		t.Fatalf("UnknownConfigKeys: %v", err)
	}
	gotPaths := make([]string, len(unknown))
	for i, k := range unknown {
		gotPaths[i] = k.Path
	}
	wantPaths := []string{"fs.layerfs.typo", "layerfs", "snapshot_backend"}
	if !slices.Equal(gotPaths, wantPaths) {
		t.Fatalf("unknown paths = %v, want %v", gotPaths, wantPaths)
	}

	for _, tc := range []struct {
		name string
		cfg  Config
		want string
	}{
		{"legacy auto", Config{FS: FSConfig{Backend: "auto"}}, "local, git-tree, or layerfs"},
		{"legacy worktree", Config{FS: FSConfig{Backend: "worktree"}}, "local, git-tree, or layerfs"},
		{"cli-only strict", Config{FS: FSConfig{Backend: "layerfs-strict"}}, "local, git-tree, or layerfs"},
		{"unknown backend", Config{FS: FSConfig{Backend: "unknown"}}, "local, git-tree, or layerfs"},
		{"zero call_timeout", Config{FS: FSConfig{LayerFS: layerfs.Config{CallTimeout: "0s"}}}, "fs.layerfs.call_timeout"},
		{"neg sync_timeout", Config{FS: FSConfig{LayerFS: layerfs.Config{SyncTimeout: "-1m"}}}, "fs.layerfs.sync_timeout"},
		{"bad sync_timeout", Config{FS: FSConfig{LayerFS: layerfs.Config{SyncTimeout: "invalid"}}}, "fs.layerfs.sync_timeout"},
		{"blank command", Config{FS: FSConfig{LayerFS: layerfs.Config{Command: " "}}}, "fs.layerfs.command"},
		{"newline command", Config{FS: FSConfig{LayerFS: layerfs.Config{Command: "docker\n"}}}, "fs.layerfs.command"},
		{"blank root", Config{FS: FSConfig{LayerFS: layerfs.Config{Root: " \t"}}}, "fs.layerfs.root"},
		{"nul root", Config{FS: FSConfig{LayerFS: layerfs.Config{Root: "/data\x00"}}}, "fs.layerfs.root"},
		{"blank wsl_distro", Config{FS: FSConfig{LayerFS: layerfs.Config{WSLDistro: " "}}}, "fs.layerfs.wsl_distro"},
		{"cr wsl_distro", Config{FS: FSConfig{LayerFS: layerfs.Config{WSLDistro: "Ubuntu\r"}}}, "fs.layerfs.wsl_distro"},
		{"args without command", Config{FS: FSConfig{LayerFS: layerfs.Config{Args: []string{"exec"}}}}, "fs.layerfs.args requires fs.layerfs.command"},
		{"args with blank command", Config{FS: FSConfig{LayerFS: layerfs.Config{Command: "   ", Args: []string{"exec"}}}}, "fs.layerfs.command"},
		{"arg with nul", Config{FS: FSConfig{LayerFS: layerfs.Config{Command: "docker", Args: []string{"exec", "bad\x00"}}}}, "fs.layerfs.args[1]"},
		{"arg with cr", Config{FS: FSConfig{LayerFS: layerfs.Config{Command: "docker", Args: []string{"exec\r"}}}}, "fs.layerfs.args[0]"},
		{"arg with lf", Config{FS: FSConfig{LayerFS: layerfs.Config{Command: "docker", Args: []string{"exec", "-i\n"}}}}, "fs.layerfs.args[1]"},
	} {
		err := SaveConfig(tc.cfg)
		if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("%s: save %+v: err = %v, want ErrInvalidConfig", tc.name, tc.cfg, err)
		}
		if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %q, want substring %q", tc.name, err.Error(), tc.want)
		}
	}
}
