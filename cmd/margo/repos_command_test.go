package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

func TestReposSetAllFieldsListJSONAndClear(t *testing.T) {
	isolateModelsTest(t)
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Pools = map[string]store.PoolConfig{
		"daily": {Models: []string{"first/model-a", "second/model-b"}},
	}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	repoDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := runReposIO([]string{
		"set",
		"--watch", "include",
		"owner/repo",
		"--path", repoDir,
		"--model", "second/model-b",
		"--effort", "high",
		"--intensity", "heavy",
		"--plan", "groups",
		"--timeout", "20m",
		"--idle-timeout", "3m",
		"--language", "en",
		"--tokens-per-day", "2M",
		"--auto-post", "true",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repos set exit %d: %s", code, stderr.String())
	}

	cfg, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 1 {
		t.Fatalf("repos = %#v, want 1 entry", cfg.Repos)
	}
	r := cfg.Repos[0]
	if r.Name != "owner/repo" || r.Path != repoDir || !r.Watch || r.WatchMode != store.RepoWatchInclude ||
		r.Model != "second/model-b" || r.Effort != "high" || r.Intensity != "heavy" || r.Plan != "groups" ||
		r.Timeout != "20m" || r.IdleTimeout != "3m" || r.Language != "en" || r.TokensPerDay != 2_000_000 ||
		r.AutoPost == nil || !*r.AutoPost {
		t.Fatalf("saved repo = %#v", r)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runReposIO([]string{"list"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repos list exit %d: %s", code, stderr.String())
	}
	text := stdout.String()
	for _, want := range []string{
		"owner/repo", "watch=include", "path=" + repoDir, "model=second/model-b",
		"effort=high", "intensity=heavy", "plan=groups", "timeout=20m",
		"idle_timeout=3m", "language=en", "tokens_per_day=2M", "auto_post=true",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("repos list output %q missing %q", text, want)
		}
	}

	stdout.Reset()
	stderr.Reset()
	if code := runReposIO([]string{"list", "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repos list --json exit %d: %s", code, stderr.String())
	}
	var listed struct {
		Repos []store.RepoConfig `json:"repos"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &listed); err != nil {
		t.Fatalf("unmarshal repos list --json: %v (%s)", err, stdout.String())
	}
	if len(listed.Repos) != 1 || listed.Repos[0].TokensPerDay != 2_000_000 || listed.Repos[0].Language != "en" || listed.Repos[0].AutoPost == nil || !*listed.Repos[0].AutoPost {
		t.Fatalf("json repos = %#v", listed.Repos)
	}

	stdout.Reset()
	stderr.Reset()
	code = runReposIO([]string{
		"set", "owner/repo",
		"--model", "default",
		"--effort", "default",
		"--intensity", "default",
		"--plan", "default",
		"--timeout", "default",
		"--idle-timeout", "default",
		"--language", "default",
		"--tokens-per-day", "unlimited",
		"--auto-post", "default",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repos set clear fields exit %d: %s", code, stderr.String())
	}
	cfg, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	r = cfg.Repos[0]
	if r.HasReviewOverrides() {
		t.Fatalf("expected all review overrides cleared, got %#v", r)
	}
	if !r.Watch || r.WatchMode != store.RepoWatchInclude || r.Path != repoDir {
		t.Fatalf("watch/path should be preserved, got %#v", r)
	}

	stdout.Reset()
	stderr.Reset()
	code = runReposIO([]string{
		"set", "owner/repo",
		"--model", "@daily",
		"--effort", "medium",
		"--intensity", "light",
		"--plan", "survey",
		"--timeout", "0s",
		"--idle-timeout", "90s",
		"--language", "ja",
		"--tokens-per-day", "500k",
		"--auto-post", "off",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repos set @pool exit %d: %s", code, stderr.String())
	}
	cfg, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Repos[0].Model != "@daily" || cfg.Repos[0].TokensPerDay != 500_000 || cfg.Repos[0].Timeout != "0s" || cfg.Repos[0].AutoPost == nil || *cfg.Repos[0].AutoPost {
		t.Fatalf("unexpected repo after @pool set: %#v", cfg.Repos[0])
	}

	stdout.Reset()
	stderr.Reset()
	if code := runReposIO([]string{"list"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repos list off exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "auto_post=false") {
		t.Fatalf("repos list output %q missing auto_post=false", stdout.String())
	}

	// Verify margo config explain --repo reports repo.auto_post.
	origStdout := os.Stdout
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = pw
	explainCode := runConfigExplain([]string{"--repo", "owner/repo", "--json"})
	_ = pw.Close()
	os.Stdout = origStdout
	explainBytes, err := io.ReadAll(pr)
	_ = pr.Close()
	if err != nil {
		t.Fatal(err)
	}
	if explainCode != 0 {
		t.Fatalf("config explain exit %d: %s", explainCode, string(explainBytes))
	}
	var explained struct {
		Settings []store.EffectiveSetting `json:"settings"`
	}
	if err := json.Unmarshal(explainBytes, &explained); err != nil {
		t.Fatalf("unmarshal config explain json: %v (%s)", err, string(explainBytes))
	}
	foundAutoPost := false
	for _, s := range explained.Settings {
		if s.Key == "repo.auto_post" {
			foundAutoPost = true
			if s.Value != "false" || s.Source != "repos[0].auto_post" || s.Explicit != "false" {
				t.Fatalf("repo.auto_post explain = %+v", s)
			}
		}
	}
	if !foundAutoPost {
		t.Fatalf("config explain --repo missing repo.auto_post: %+v", explained.Settings)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runReposIO([]string{"clear", "owner/repo"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repos clear exit %d: %s", code, stderr.String())
	}
	cfg, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	r = cfg.Repos[0]
	if r.HasReviewOverrides() {
		t.Fatalf("repos clear left overrides: %#v", r)
	}
	if !r.Watch || r.WatchMode != store.RepoWatchInclude || r.Path != repoDir {
		t.Fatalf("repos clear should preserve watch/path: %#v", r)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runReposIO([]string{"set", "owner/repo", "--watch", "inherit", "--path", "clear"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repos set inherit + clear path exit %d: %s", code, stderr.String())
	}
	cfg, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Repos[0].Path != "" || cfg.Repos[0].EffectiveWatchMode() != store.RepoWatchInherit {
		t.Fatalf("expected cleared path and inherit watch, got %#v", cfg.Repos[0])
	}
}

func TestReposSetAndClearByLocalPath(t *testing.T) {
	isolateModelsTest(t)
	repoDir := initRepoWithRemote(t, "https://github.com/Owner/Local.git")

	var stdout, stderr bytes.Buffer
	if code := runReposIO([]string{"set", repoDir, "--language", "ja", "--tokens-per-day", "1.5M"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repos set by path exit %d: %s", code, stderr.String())
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 1 {
		t.Fatalf("repos = %#v", cfg.Repos)
	}
	r := cfg.Repos[0]
	if r.Name != "Owner/Local" || !runner.SameRepoPath(r.Path, repoDir) || r.Language != "ja" || r.TokensPerDay != 1_500_000 {
		t.Fatalf("repo = %#v", r)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runReposIO([]string{"clear", repoDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("repos clear by path exit %d: %s", code, stderr.String())
	}
	cfg, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Repos[0].Language != "" || cfg.Repos[0].TokensPerDay != 0 || !runner.SameRepoPath(cfg.Repos[0].Path, repoDir) {
		t.Fatalf("repo after clear = %#v", cfg.Repos[0])
	}
}

func TestReposValidationErrors(t *testing.T) {
	isolateModelsTest(t)
	cases := [][]string{
		{"set", "owner/repo"},
		{"set", "--effort", "high"},
		{"set", "owner/repo", "--watch", "bogus"},
		{"set", "owner/repo", "--effort", "extreme"},
		{"set", "owner/repo", "--intensity", "extreme"},
		{"set", "owner/repo", "--plan", "invalid"},
		{"set", "owner/repo", "--timeout", "-1m"},
		{"set", "owner/repo", "--idle-timeout", "notaduration"},
		{"set", "owner/repo", "--language", "fr"},
		{"set", "owner/repo", "--tokens-per-day", "-100"},
		{"set", "owner/repo", "--tokens-per-day", "bogus"},
		{"set", "owner/repo", "--auto-post", "bogus"},
		{"set", "owner/repo", "--model", "missing/model"},
		{"set", "owner/repo", "--model", "@missing-pool"},
		{"set", "owner/repo", "--watch", "include"},
		{"clear", "owner/not-configured"},
		{"clear"},
		{"bogus"},
	}
	for _, args := range cases {
		var stdout, stderr bytes.Buffer
		if code := runReposIO(args, &stdout, &stderr); code != 2 {
			t.Errorf("repos %v exit %d, want 2 (stdout=%q stderr=%q)", args, code, stdout.String(), stderr.String())
		}
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 0 {
		t.Fatalf("invalid repos commands mutated config: %#v", cfg.Repos)
	}
}

func TestReposSetBlankTargetDoesNotPanic(t *testing.T) {
	isolateModelsTest(t)
	for _, arg := range []string{"", "   ", "\t"} {
		var stdout, stderr bytes.Buffer
		code := runReposIO([]string{"set", arg, "--language", "en"}, &stdout, &stderr)
		if code != 2 || !strings.Contains(stderr.String(), "repository target is required") {
			t.Fatalf("repos set %q exit %d stderr %q", arg, code, stderr.String())
		}
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 0 {
		t.Fatalf("blank target mutated config: %#v", cfg.Repos)
	}
}

func TestReposSetLocalPathReusesNamedRepo(t *testing.T) {
	isolateModelsTest(t)
	repoDir := initRepoWithRemote(t, "https://github.com/Owner/Repo.git")
	var stdout, stderr bytes.Buffer
	if code := runReposIO([]string{"set", "Owner/Repo", "--language", "en"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repos set owner/repo exit %d: %s", code, stderr.String())
	}

	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err := os.Chdir(repoDir); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := runReposIO([]string{"set", ".", "--tokens-per-day", "2M"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repos set . exit %d: %s", code, stderr.String())
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 1 {
		t.Fatalf("repos = %#v, want one reused entry", cfg.Repos)
	}
	r := cfg.Repos[0]
	if r.Name != "Owner/Repo" || r.Language != "en" || r.TokensPerDay != 2_000_000 || !runner.SameRepoPath(r.Path, repoDir) {
		t.Fatalf("reused repo = %#v", r)
	}

	other := t.TempDir()
	stdout.Reset()
	stderr.Reset()
	if code := runReposIO([]string{"set", "Owner/Repo", "--path", other}, &stdout, &stderr); code != 0 {
		t.Fatalf("repos set path exit %d: %s", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := runReposIO([]string{"set", repoDir, "--effort", "high"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repos set local path exit %d: %s", code, stderr.String())
	}
	cfg, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 1 || cfg.Repos[0].Path != other || cfg.Repos[0].Effort != "high" || cfg.Repos[0].Language != "en" || cfg.Repos[0].TokensPerDay != 2_000_000 {
		t.Fatalf("existing path was not preserved: %#v", cfg.Repos)
	}
}

func TestReposSetLocalPathRejectsDuplicateNamedRepo(t *testing.T) {
	isolateModelsTest(t)
	repoDir := initRepoWithRemote(t, "https://github.com/Owner/Repo.git")
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Repos = []store.RepoConfig{
		{Name: "Owner/Repo", Language: "en"},
		{Name: "owner/repo", Language: "ja"},
	}
	path, err := store.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	type diskConfig struct {
		store.Config
		ModelSelectionsMigrated bool `json:"model_selections_migrated"`
	}
	data, err := json.MarshalIndent(diskConfig{Config: cfg, ModelSelectionsMigrated: true}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := runReposIO([]string{"set", repoDir, "--tokens-per-day", "2M"}, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "conflicting repository indices") {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(data) {
		t.Fatal("duplicate target mutated config")
	}
}

func TestReposSetRejectsBudgetOnUnnamedPath(t *testing.T) {
	isolateModelsTest(t)
	repoDir := initRepoWithRemote(t, "")
	var stdout, stderr bytes.Buffer
	if code := runReposIO([]string{"set", repoDir, "--language", "en"}, &stdout, &stderr); code != 0 {
		t.Fatalf("language set exit %d: %s", code, stderr.String())
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 1 || cfg.Repos[0].Name != "" || cfg.Repos[0].Language != "en" || !runner.SameRepoPath(cfg.Repos[0].Path, repoDir) {
		t.Fatalf("path-only repo = %#v", cfg.Repos)
	}
	for _, args := range [][]string{
		{"set", repoDir, "--tokens-per-day", "2M"},
		{"set", repoDir, "--auto-post", "true"},
		{"set", repoDir, "--auto-post", "false"},
	} {
		stdout.Reset()
		stderr.Reset()
		code := runReposIO(args, &stdout, &stderr)
		if code != 2 || !strings.Contains(stderr.String(), "require a GitHub owner/repo name") {
			t.Fatalf("repos %v exit %d stderr %q", args, code, stderr.String())
		}
	}
	cfg, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 1 || cfg.Repos[0].Language != "en" || cfg.Repos[0].TokensPerDay != 0 || cfg.Repos[0].AutoPost != nil {
		t.Fatalf("unnamed budget mutated config: %#v", cfg.Repos)
	}
}
