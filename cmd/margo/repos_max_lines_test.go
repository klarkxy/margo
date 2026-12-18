package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestReposSetMaxLines(t *testing.T) {
	isolateModelsTest(t)
	var stdout, stderr bytes.Buffer
	if code := runReposIO([]string{"set", "owner/repo", "--max-lines", "5000"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repos set --max-lines exit %d: %s", code, stderr.String())
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 1 || cfg.Repos[0].MaxLines != 5000 {
		t.Fatalf("saved repo = %#v", cfg.Repos)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runReposIO([]string{"list"}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "max_lines=5000") {
		t.Fatalf("repos list exit %d output %q", code, stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := runReposIO([]string{"set", "owner/repo", "--max-lines", "unlimited"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repos set --max-lines unlimited exit %d: %s", code, stderr.String())
	}
	cfg, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Repos[0].MaxLines != 0 || cfg.Repos[0].HasReviewOverrides() {
		t.Fatalf("unlimited did not clear the override: %#v", cfg.Repos[0])
	}

	for _, bad := range []string{"-1", "abc", "1.5"} {
		stdout.Reset()
		stderr.Reset()
		if code := runReposIO([]string{"set", "owner/repo", "--max-lines", bad}, &stdout, &stderr); code != 2 {
			t.Fatalf("repos set --max-lines %q exit %d, want 2", bad, code)
		}
	}
	cfg, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Repos[0].MaxLines != 0 {
		t.Fatalf("an invalid value mutated the config: %#v", cfg.Repos[0])
	}
}

func TestUsageAndReposSetHelpDescribeMaxLines(t *testing.T) {
	_, stderr := captureOutput(t, func() { usage() })
	if !strings.Contains(stderr, "[--max-lines N|unlimited]") {
		t.Fatalf("top-level usage does not list --max-lines: %q", stderr)
	}
	var stdout, help bytes.Buffer
	runReposIO([]string{"set", "-h"}, &stdout, &help)
	if !strings.Contains(help.String(), "--max-lines") || !strings.Contains(help.String(), "follow the global limit") {
		t.Fatalf("repos set help = %q", help.String())
	}
}
