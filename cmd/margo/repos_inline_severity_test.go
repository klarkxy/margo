package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestReposSetInlineMinSeverity(t *testing.T) {
	isolateModelsTest(t)
	var stdout, stderr bytes.Buffer
	if code := runReposIO([]string{"set", "owner/repo", "--inline-min-severity", "error"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repos set --inline-min-severity exit %d: %s", code, stderr.String())
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 1 || cfg.Repos[0].InlineMinSeverity != "error" {
		t.Fatalf("saved repo = %#v", cfg.Repos)
	}
	stdout.Reset()
	stderr.Reset()
	if code := runReposIO([]string{"list"}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "inline_min_severity=error") {
		t.Fatalf("repos list exit %d output %q", code, stdout.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := runReposIO([]string{"set", "owner/repo", "--inline-min-severity", "none"}, &stdout, &stderr); code != 0 {
		t.Fatalf("summary only exit %d: %s", code, stderr.String())
	}
	cfg, err = store.LoadConfig()
	if err != nil || store.InlineMinSeverityFor(cfg, store.FindRepo(cfg, "owner/repo")) != "none" {
		t.Fatalf("summary only override not saved: %v, %v", cfg.Repos, err)
	}
	if code := runReposIO([]string{"set", "owner/repo", "--inline-min-severity", "default"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repos set --inline-min-severity default exit %d: %s", code, stderr.String())
	}
	cfg, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Repos[0].InlineMinSeverity != "" || cfg.Repos[0].HasReviewOverrides() {
		t.Fatalf("default did not clear the override: %#v", cfg.Repos[0])
	}
	for _, bad := range []string{"severe", "high", "medium", "low", "3"} {
		stdout.Reset()
		stderr.Reset()
		if code := runReposIO([]string{"set", "owner/repo", "--inline-min-severity", bad}, &stdout, &stderr); code != 2 {
			t.Fatalf("repos set --inline-min-severity %q exit %d, want 2", bad, code)
		}
	}
	cfg, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Repos[0].InlineMinSeverity != "" {
		t.Fatalf("an invalid value mutated the config: %#v", cfg.Repos[0])
	}
	stdout.Reset()
	stderr.Reset()
	if code := runReposIO([]string{"set", "owner/repo", "--inline-min-severity", "warning"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repos set warning exit %d: %s", code, stderr.String())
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
	if cfg.Repos[0].InlineMinSeverity != "" {
		t.Fatalf("repos clear did not reset inline_min_severity: %#v", cfg.Repos[0])
	}
}

func TestReposSetHelpDescribesInlineMinSeverity(t *testing.T) {
	t.Setenv("MARGO_UI_LANG", "en")
	var stdout, help bytes.Buffer
	runReposIO([]string{"set", "-h"}, &stdout, &help)
	if !strings.Contains(help.String(), "--inline-min-severity") || !strings.Contains(help.String(), "inline review comment") {
		t.Fatalf("repos set help = %q", help.String())
	}
}
