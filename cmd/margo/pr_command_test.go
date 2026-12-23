package main

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/store"
)

func runGitCommand(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
}

func TestRemoteEntriesAndMatchingRemote(t *testing.T) {
	dir := t.TempDir()
	runGitCommand(t, dir, "init")
	runGitCommand(t, dir, "remote", "add", "upstream", "https://github.com/other/project.git")
	runGitCommand(t, dir, "remote", "add", "origin", "git@github.com:Owner/Repo.git")
	entries, err := runner.GitRemoteEntries(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("remote entries: %#v", entries)
	}
	remote, err := runner.MatchingRemote(context.Background(), dir, "owner", "repo")
	if err != nil {
		t.Fatal(err)
	}
	if remote != "origin" {
		t.Fatalf("matched remote %q", remote)
	}
	if _, err := runner.MatchingRemote(context.Background(), dir, "owner", "missing"); err == nil {
		t.Fatal("expected no matching remote")
	}
}

func TestInterspersedFlagArgs(t *testing.T) {
	got := interspersedFlagArgs([]string{"owner/repo#1", "--model", "x", "-v", "--effort=high", "--plan", "survey", "--timeout", "30m"}, map[string]bool{"model": true, "effort": true, "plan": true, "timeout": true})
	want := []string{"--model", "x", "-v", "--effort=high", "--plan", "survey", "--timeout", "30m", "owner/repo#1"}
	if len(got) != len(want) {
		t.Fatalf("got %q", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %q want %q", got, want)
		}
	}
}

func TestPRQueueWithoutService(t *testing.T) {
	cleanup := store.SetCacheDirForTest(t.TempDir())
	defer cleanup()
	restoreConfig := store.SetConfigDirForTest(t.TempDir())
	defer restoreConfig()
	if code := run([]string{"pr", "owner/repo#1", "--queue", "--model", "m"}); code != 1 {
		t.Fatalf("exit = %d", code)
	}
}

type fakePRDraftClient struct {
	draft   store.Draft
	preview string
}

func (f fakePRDraftClient) Draft(context.Context, string) (store.Draft, string, error) {
	return f.draft, f.preview, nil
}

func TestPrintPRResultDoesNotRepeatUnreviewedFilesFromPreview(t *testing.T) {
	d := store.Draft{
		ID:       "d1",
		Owner:    "o",
		Repo:     "r",
		Number:   7,
		HeadSHA:  "abcdef1234567",
		Model:    "gpt-5",
		Language: "en",
		Coverage: &store.CoverageSummary{
			Status:          store.CoveragePartial,
			Mode:            "groups",
			SelectedFiles:   2,
			CompletedFiles:  1,
			FailedFiles:     1,
			UnreviewedFiles: []string{"slow.go"},
			Failures:        []store.CoverageFailure{{Path: "slow.go", Classification: store.FailureTimeout}},
		},
	}
	preview := sink.DraftPreview(d, nil, nil)
	out := captureStdout(t, func() {
		if code := printPRResult(context.Background(), fakePRDraftClient{draft: d, preview: preview}, engine.AttemptView{ID: "a1", DraftID: "d1", Model: "gpt-5"}, false, false); code != 0 {
			t.Fatalf("exit = %d", code)
		}
	})
	if strings.Count(out, "slow.go") != 1 {
		t.Fatalf("expected slow.go once in margo pr output (not duplicated by CoverageTerminal):\n%s", out)
	}
}
