package main

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

func isolateModelsTest(t *testing.T) {
	t.Helper()
	restoreConfig := store.SetConfigDirForTest(t.TempDir())
	t.Cleanup(restoreConfig)
	if err := store.SaveConfig(store.DefaultConfig()); err != nil {
		t.Fatal(err)
	}
	original := listToolModels
	listToolModels = func(ctx context.Context, cfg store.Config) ([]llm.MagpieModel, error) {
		return []llm.MagpieModel{{ID: "model-a", ToolCall: true, ContextWindow: 1000}, {ID: "model-b", ToolCall: true, ContextWindow: 2000}}, nil
	}
	t.Cleanup(func() { listToolModels = original })
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	fn()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stdout = old
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestModelsSetSavesGlobalModel(t *testing.T) {
	isolateModelsTest(t)
	var code int
	out := captureStdout(t, func() {
		code = runModels([]string{"--set", "model-b"})
	})
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "model-b" {
		t.Fatalf("model %q", cfg.Model)
	}
	if !strings.Contains(out, "default model saved: model-b") || !strings.Contains(out, "global default") {
		t.Fatalf("output does not say what was saved and where: %q", out)
	}
}

func TestModelsSetRejectsConcurrentConfigEdit(t *testing.T) {
	isolateModelsTest(t)
	listToolModels = func(_ context.Context, cfg store.Config) ([]llm.MagpieModel, error) {
		cfg.Repos = append(cfg.Repos, store.RepoConfig{Name: "other/repo"})
		if err := store.SaveConfig(cfg); err != nil {
			return nil, err
		}
		return []llm.MagpieModel{{ID: "model-b", ToolCall: true}}, nil
	}
	if code := runModels([]string{"--set", "model-b"}); code != 1 {
		t.Fatalf("exit %d, want 1 for a stale revision", code)
	}
	cfg, err := store.LoadConfig()
	if err != nil || cfg.Model != "" || len(cfg.Repos) != 1 || cfg.Repos[0].Name != "other/repo" {
		t.Fatalf("config after stale selection: %#v, %v", cfg, err)
	}
}

func TestModelsSetRejectsUnknownModel(t *testing.T) {
	isolateModelsTest(t)
	if code := runModels([]string{"--set", "missing"}); code != 2 {
		t.Fatalf("exit %d", code)
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "" {
		t.Fatalf("unknown model was saved: %q", cfg.Model)
	}
}

func TestModelsSetRepoByNameCreatesAndReusesEntry(t *testing.T) {
	isolateModelsTest(t)
	if code := runModels([]string{"--set", "model-a", "--repo", "Owner/Repo"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if code := runModels([]string{"--set", "model-b", "--repo", "owner/repo"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 1 {
		t.Fatalf("repos %#v", cfg.Repos)
	}
	entry := cfg.Repos[0]
	if entry.Name != "Owner/Repo" || entry.Model != "model-b" || entry.Path != "" {
		t.Fatalf("repo entry %#v", entry)
	}
}

func TestModelsSetRepoByPathCreatesEntryFromRemote(t *testing.T) {
	isolateModelsTest(t)
	repoDir := initRepoWithRemote(t, "https://github.com/Owner/Repo.git")
	var code int
	out := captureStdout(t, func() {
		code = runModels([]string{"--set", "model-a", "--repo", repoDir})
	})
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 1 {
		t.Fatalf("repos %#v", cfg.Repos)
	}
	entry := cfg.Repos[0]
	if entry.Name != "Owner/Repo" || entry.Model != "model-a" || !runner.SameRepoPath(entry.Path, repoDir) {
		t.Fatalf("repo entry %#v", entry)
	}
	if !strings.Contains(out, "model saved: model-a") || !strings.Contains(out, "repo Owner/Repo") {
		t.Fatalf("output does not say what was saved and where: %q", out)
	}
}
