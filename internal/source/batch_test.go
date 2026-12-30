package source

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
)

func TestParseBatchBlobs(t *testing.T) {
	t.Run("spaces and missing", func(t *testing.T) {
		paths := []string{"AGENTS.md", "dir with spaces/REVIEW.md", "sub dir/CLAUDE.md"}
		var buf bytes.Buffer
		buf.WriteString("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa blob 5\nhello\n")
		buf.WriteString("HEAD:dir with spaces/REVIEW.md missing\n")
		buf.WriteString("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb blob 5\nworld\n")

		rules, consumed, err := parseBatchBlobs(&buf, paths)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if consumed != 3 {
			t.Fatalf("consumed = %d, want 3", consumed)
		}
		if len(rules) != 2 {
			t.Fatalf("len(rules) = %d, want 2", len(rules))
		}
		if rules[0].Path != "AGENTS.md" || rules[0].Content != "hello" {
			t.Fatalf("rules[0] = %+v", rules[0])
		}
		if rules[1].Path != "sub dir/CLAUDE.md" || rules[1].Content != "world" {
			t.Fatalf("rules[1] = %+v", rules[1])
		}
	})

	t.Run("partial output on error preserves completed records", func(t *testing.T) {
		paths := []string{"AGENTS.md", "docs/REVIEW.md", "CLAUDE.md"}
		var buf bytes.Buffer
		buf.WriteString("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa blob 5\nhello\n")

		rules, consumed, err := parseBatchBlobs(&buf, paths)
		if err == nil {
			t.Fatalf("expected error on truncated stream")
		}
		if consumed != 1 {
			t.Fatalf("consumed = %d, want 1", consumed)
		}
		if len(rules) != 1 || rules[0].Path != "AGENTS.md" || rules[0].Content != "hello" {
			t.Fatalf("rules = %+v", rules)
		}
	})

	t.Run("bad header stops and returns error", func(t *testing.T) {
		paths := []string{"AGENTS.md", "docs/REVIEW.md"}
		rd := strings.NewReader("not-a-valid-header\n")
		rules, consumed, err := parseBatchBlobs(rd, paths)
		if err == nil {
			t.Fatalf("expected error on malformed header")
		}
		if consumed != 0 || len(rules) != 0 {
			t.Fatalf("got rules=%+v consumed=%d, want empty/0", rules, consumed)
		}
	})
}

func TestBatchReadBlobsEarlyExitPreservesDiagnostics(t *testing.T) {
	rules, consumed, err := batchReadBlobs(context.Background(), t.TempDir(), "HEAD", []string{"AGENTS.md"})
	if err == nil {
		t.Fatalf("expected error when running cat-file outside a git repository")
	}
	if consumed != 0 || len(rules) != 0 {
		t.Fatalf("got rules=%+v consumed=%d, want empty/0", rules, consumed)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected wrapped *exec.ExitError, got %T: %v", err, err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "not a git repository") {
		t.Fatalf("expected git stderr in error, got: %v", err)
	}
}
