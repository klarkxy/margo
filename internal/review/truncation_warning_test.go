package review

import (
	"context"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
)

type contextLimitStreamer struct {
	calls int
}

func (s *contextLimitStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	s.calls++
	turn := s.calls
	return func(yield func(llm.Event, error) bool) {
		if turn == 1 {
			yield(llm.Event{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "c1", Name: "read_file"}}, nil)
			yield(llm.Event{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"a.go"}`}}, nil)
			yield(llm.Event{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}}, nil)
			// 950 prompt tokens >= 0.9 * ContextWindow(1000) triggers grace round.
			yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 950, Output: 20}}, nil)
			yield(llm.Event{Kind: llm.EventDone, StopReason: "tool_use"}, nil)
			return
		}
		// Grace round returns completely valid findings JSON.
		yield(llm.Event{Kind: llm.EventTextDelta, Text: `{"assessment":{"verdict":"approved","summary":"Looks ok","direction":"ok"},"findings":[]}`}, nil)
		yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 100, Output: 20}}, nil)
		yield(llm.Event{Kind: llm.EventDone, StopReason: "end_turn"}, nil)
	}
}

func truncationTestInput(t *testing.T) *source.ReviewInput {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file := &diff.File{
		Path:   "a.go",
		Status: diff.StatusModified,
		Added:  1,
		Hunks: []*diff.Hunk{{
			HeadStart: 1,
			HeadCount: 1,
			Lines:     []diff.Line{{Kind: diff.LineAdded, Text: "package a", HeadLine: 1}},
		}},
	}
	return &source.ReviewInput{
		Mode:    source.ModeWorktree,
		RepoDir: dir,
		MainDir: dir,
		Base:    "base",
		Diff:    &diff.Set{Files: []*diff.File{file}},
	}
}

func TestBudgetLimitGraceRoundEmitsTruncationWarning(t *testing.T) {
	res, err := Run(context.Background(), Options{
		Input:         truncationTestInput(t),
		Client:        &contextLimitStreamer{},
		Model:         "fake",
		Plan:          "groups",
		Language:      "en",
		ContextWindow: 1000,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(res.Agents) != 1 {
		t.Fatalf("agents = %+v, want 1", res.Agents)
	}
	a := res.Agents[0]
	if a.Failed || !a.Stats.LimitReminderFired || a.Stats.StopReason != agent.StopReasonContextWindow {
		t.Fatalf("agent report = %+v, want Failed=false LimitReminderFired=true StopReason=context_window", a)
	}
	if len(res.Warnings) != 1 {
		t.Fatalf("warnings = %#v, want 1 truncation warning", res.Warnings)
	}
	if !strings.Contains(res.Warnings[0], a.Name) || !strings.Contains(res.Warnings[0], "context window limit") {
		t.Fatalf("warning = %q, want agent name and context window limit", res.Warnings[0])
	}
}

func TestCleanReviewEmitsNoTruncationWarnings(t *testing.T) {
	streamer := &sequenceStreamer{responses: [][]llm.Event{{
		{Kind: llm.EventTextDelta, Text: `{"assessment":{"verdict":"approved","summary":"Clean","direction":"ok"},"findings":[]}`},
		{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
		{Kind: llm.EventDone, StopReason: "end_turn"},
	}}}
	res, err := Run(context.Background(), Options{
		Input:         truncationTestInput(t),
		Client:        streamer,
		Model:         "fake",
		Plan:          "groups",
		Language:      "en",
		ContextWindow: 10000,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("expected no warnings on clean review, got %#v", res.Warnings)
	}
}
