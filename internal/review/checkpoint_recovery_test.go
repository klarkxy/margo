package review

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func TestCheckpointFingerprintIgnoresRenderingAndProseDrift(t *testing.T) {
	in := &source.ReviewInput{
		Mode: source.ModePR, Base: "base", MergeBase: "base", Head: "head", BaseRef: "main", BaseTip: "old", MergeStatus: source.MergeStatusClean,
		PR: &source.PRRef{Owner: "o", Repo: "r", Number: 3, Body: "a\r\nb\rc", Issues: []source.LinkedIssue{{
			Number: 4, Body: "d\r\ne\rf", Comments: []source.IssueComment{{Author: "me", Body: "g\r\nh\ri"}},
		}}},
		Diff:  checkpointInputDiff(strings.Repeat("x", 120000)),
		Prior: []source.PriorFinding{{Finding: finding.Finding{ID: "p"}, Replies: []source.ThreadReply{{Body: "j\r\nk\rl"}}}},
		Rules: []source.RuleFile{{Path: "AGENTS.md", Content: strings.Repeat("rule", 3000)}},
	}
	opts := Options{Input: in, Language: "en", Plan: "survey"}
	small := BuildCommonWithBudget(in, "en", 128000)
	key := ComputeInputFingerprint(small, opts)
	if small.FullDiff || strings.Contains(small.Change, "\r") || strings.Contains(RecheckTask(in.Prior, "en"), "\r") {
		t.Fatal("expected folded diff and normalized GitHub prose")
	}
	for _, part := range []string{"a\nb\nc", "d\ne\nf", "g\nh\ni"} {
		if !strings.Contains(small.Change, part) {
			t.Fatalf("missing normalized %q", part)
		}
	}
	in.PR.Body = "updated validation notes"
	in.BaseRef = "target"
	in.BaseTip = "new"
	in.BehindBase = 8
	in.BehindBaseKnown = true
	in.MergeStatus = source.MergeStatusConflict
	in.ConflictFiles = []string{"a.go"}
	in.Known = []finding.Finding{{ID: "old", Title: "already reported"}}
	in.PR.Issues = []source.LinkedIssue{{Number: 4, ReadError: "unavailable", DiscussionError: "timeout"}}
	in.Prior[0].Replies[0].Body = "j\nk\nl"
	for _, window := range []int{32000, 128000, 256000, 512000} {
		common := BuildCommonWithBudget(in, "en", window)
		if window >= 256000 && !common.FullDiff {
			t.Fatal("expected unfolded diff")
		}
		if got := ComputeInputFingerprint(common, opts); got != key {
			t.Fatalf("metadata drift invalidated checkpoint at %d", window)
		}
	}
	for _, field := range []*string{&in.MergeBase, &in.Head, &in.Rules[0].Content, &in.Prior[0].Replies[0].Body, &in.Diff.Files[0].Hunks[0].Lines[1].Text} {
		before := *field
		*field += "\r"
		if got := ComputeInputFingerprint(BuildCommon(in, "en"), opts); got == key {
			t.Fatal("lost structured input identity")
		}
		*field = before
	}
}

func TestCheckpointRetryOnlyReplaysFailedRequest(t *testing.T) {
	for _, failure := range []string{"deadline", "format"} {
		t.Run(failure, func(t *testing.T) {
			in := surveyTestInput(t)
			in.Mode = source.ModePR
			in.Head = "revision"
			in.PR = &source.PRRef{Owner: "Owner", Repo: "Repo", Number: 9, Body: "initial description", Issues: []source.LinkedIssue{{Number: 4, Body: "requirement"}}}
			in.MergeStatus = source.MergeStatusClean
			s := NewCheckpointStore(t.TempDir())
			opts := Options{Input: in, Model: "fake", Plan: "survey", Language: "en", Checkpoints: s, RetryIncomplete: true, ContextWindow: 256000}
			opts.Client = &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
				var prompt strings.Builder
				read := false
				for _, msg := range req.Messages {
					for _, p := range msg.Parts {
						prompt.WriteString(p.Text)
						read = read || p.ToolResult != nil
					}
				}
				switch {
				case strings.Contains(prompt.String(), "plan the review"):
					return terminalEvents("", `{"directions":[{"name":"d1","focus":"x","questions":["x?"]},{"name":"d2","focus":"y","questions":["y?"]}]}`), nil
				case strings.Contains(prompt.String(), "review direction 1"):
					return terminalEvents("", `{"findings":[]}`), nil
				case strings.Contains(prompt.String(), "review direction 2"):
					if !read {
						return toolCallEvents("id", "list_dir", `{"path":"."}`), nil
					}
					if failure == "deadline" {
						return nil, context.DeadlineExceeded
					}
					return terminalEvents("", "invalid final reply"), nil
				default:
					return terminalEvents("", "survey summary"), nil
				}
			}}
			_, err := Run(t.Context(), opts)
			var inc *IncompleteRetryableError
			if !errors.As(err, &inc) {
				t.Fatalf("expected retryable failure, got %v", err)
			}
			key := ComputeInputFingerprint(BuildCommonWithBudget(in, "en", opts.ContextWindow), opts)
			saved, err := s.Load(key)
			if err != nil || saved == nil || len(saved.CompletedReviewers) != 1 || len(saved.InProgressAgents) != 1 || saved.PR != "owner/repo#9" || saved.Head != "revision" {
				t.Fatalf("lost partial work: %+v %v", saved, err)
			}
			for _, turn := range saved.InProgressAgents {
				if turn.CompletedTurns != 1 || turn.StopReason != "" || turn.FormatRetries != 0 {
					t.Fatalf("unclean checkpoint: %+v", turn)
				}
			}
			in.BaseTip = "changed"
			in.MergeStatus = source.MergeStatusConflict
			in.PR.Body = "current description"
			in.PR.Issues = []source.LinkedIssue{{Number: 4, ReadError: "unavailable"}}
			opts.ContextWindow = 128000
			retry := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"findings":[]}`)}}
			opts.Client = retry
			res, err := Run(t.Context(), opts)
			if err != nil || len(retry.requests) != 1 || len(res.IncompleteDirections) != 0 {
				t.Fatalf("retry: %v requests=%d incomplete=%v", err, len(retry.requests), res.IncompleteDirections)
			}
			req := retry.requests[0]
			want := BuildCommonWithBudget(in, "en", opts.ContextWindow)
			if req.ToolChoice == llm.ToolChoiceNone || req.Messages[0].Parts[1].Text != want.Change ||
				!req.Messages[0].Parts[1].Cache || req.Messages[len(req.Messages)-1].Parts[0].ToolResult == nil {
				t.Fatal("retry lost the tool turn or used stale L2")
			}
			if cp, err := s.Load(key); err != nil || cp != nil {
				t.Fatal("terminal review retained checkpoint")
			}
		})
	}
}

func TestCheckpointFourStagesRejectUnrecoverableStateBeforeEvidence(t *testing.T) {
	for name, maxTurns := range map[string]int{"survey": 50, "planner": 3, "reviewer-d1": 30, "recheck": 60} {
		t.Run(name, func(t *testing.T) {
			for _, turn := range []agent.TurnCheckpoint{
				{CompletedTurns: maxTurns}, {CompletedTurns: 1, ContextFuseActive: true},
				{CompletedTurns: 1, StopReason: agent.StopReasonContextWindow},
			} {
				s := NewCheckpointStore(t.TempDir())
				key := strings.Repeat("b", 64)
				c := newCheckpointCoordinator(s, key, "m", false)
				turn.Messages = []llm.Message{llm.TextMessage("user", "stale")}
				c.saveTurn(name, turn)
				client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
					if req.Messages[0].Parts[0].Text != "fresh" {
						t.Error("replayed terminal state")
					}
					return nil, context.DeadlineExceeded
				}}
				seeded := false
				_, err := c.runAgent(t.Context(), name, client, agent.RunConfig{Model: "m", CheckpointModel: "m", MaxTurns: maxTurns},
					[]llm.Part{{Text: "fresh"}}, func(cp *agent.TurnCheckpoint) { seeded = cp != nil })
				if !errors.Is(err, context.DeadlineExceeded) || seeded {
					t.Fatalf("seeded=%v err=%v", seeded, err)
				}
				cp, err := s.Load(key)
				if err != nil || cp == nil || len(cp.InProgressAgents) != 0 {
					t.Fatalf("poison survived: %+v err=%v", cp, err)
				}
			}
		})
	}
}

func TestCheckpointFourStagesKeepCleanTurnAcrossTimeout(t *testing.T) {
	for name, maxTurns := range map[string]int{"survey": 50, "planner": 3, "reviewer-d1": 30, "recheck": 60} {
		t.Run(name, func(t *testing.T) {
			s := NewCheckpointStore(t.TempDir())
			key := strings.Repeat("e", 64)
			c := newCheckpointCoordinator(s, key, "home", false)
			cfg := agent.RunConfig{Model: "m", CheckpointModel: "home", MaxTurns: maxTurns, Tools: []agent.Tool{staticReadTool{out: "file evidence"}}}
			initial := []llm.Part{{Text: "task"}}
			client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
				if len(req.Messages) == 1 {
					return toolCallEvents("read", "read_file", `{"path":"a.go"}`), nil
				}
				return nil, context.DeadlineExceeded
			}}
			if _, err := c.runAgent(t.Context(), name, client, cfg, initial, nil); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected deadline, got %v", err)
			}
			c = newCheckpointCoordinator(s, key, "home", false)
			retry := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", "done")}}
			seeded := false
			res, err := c.runAgent(t.Context(), name, retry, cfg, initial, func(cp *agent.TurnCheckpoint) { seeded = cp != nil && cp.CompletedTurns == 1 })
			if err != nil || !seeded || res.Stats.Turns != 2 || isTruncatedStop(res.Stats) || len(retry.requests) != 1 ||
				len(retry.requests[0].Messages) != 3 || retry.requests[0].ToolChoice == llm.ToolChoiceNone {
				t.Fatalf("failed to resume: stats=%+v seeded=%v err=%v", res.Stats, seeded, err)
			}
		})
	}
}

func TestCheckpointModelOwnershipBeforeRetryLimits(t *testing.T) {
	s := NewCheckpointStore(t.TempDir())
	key := strings.Repeat("e", 64)
	c := newCheckpointCoordinator(s, key, "home", false)
	c.saveTurn("recheck", agent.TurnCheckpoint{Model: "home", CompletedTurns: 4, PriorUsage: llm.Usage{Output: 40},
		Messages: []llm.Message{llm.TextMessage("user", "original")}})
	for _, cfg := range []agent.RunConfig{
		{Model: "home", CheckpointModel: "backup", MaxTurns: 3},
		{Model: "backup", MaxTokens: 20},
	} {
		if turn, _ := c.agentHooks("recheck", cfg); turn != nil {
			t.Fatal("foreign endpoint resumed the record")
		}
	}
	reopened := newCheckpointCoordinator(s, key, "home", false)
	turn, _ := reopened.agentHooks("recheck", agent.RunConfig{Model: "other", CheckpointModel: "home", MaxTurns: 10, MaxTokens: 100})
	if turn == nil || turn.CompletedTurns != 4 || turn.PriorUsage.Output != 40 {
		t.Fatalf("foreign retry limits cleared owner progress: %+v", turn)
	}
}

func TestCheckpointRejectedFallbackCannotClaimPinnedProgress(t *testing.T) {
	for _, end := range []error{errors.New("interrupted"), context.DeadlineExceeded, &llm.HTTPError{StatusCode: 400, Body: "context_length_exceeded"}} {
		s := NewCheckpointStore(t.TempDir())
		key := strings.Repeat("e", 64)
		c := newCheckpointCoordinator(s, key, "backup", false)
		c.saveTurn("recheck", agent.TurnCheckpoint{Model: "home", CompletedTurns: 5, Messages: []llm.Message{llm.TextMessage("user", "pinned")}})
		cfg := agent.RunConfig{Model: "backup", MaxTurns: 5, Finish: func(string) (json.RawMessage, error) { return nil, errors.New("schema") }}
		var requests int
		client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
			requests++
			switch requests {
			case 1:
				return terminalEvents("", "bad"), nil
			case 2:
				if req.ToolChoice != llm.ToolChoiceNone {
					t.Fatal("expected format correction")
				}
				return toolCallEvents("denied", "read_file", "{}"), nil
			default:
				return nil, end
			}
		}}
		_, err := c.runAgent(t.Context(), "recheck", client, cfg, []llm.Part{{Text: "backup task"}}, nil)
		if !errors.Is(err, end) || requests != 3 {
			t.Fatalf("requests=%d err=%v", requests, err)
		}
		home := newCheckpointCoordinator(s, key, "home", false)
		resume, _ := home.agentHooks("recheck", agent.RunConfig{Model: "home", MaxTurns: 10})
		if resume == nil || resume.CompletedTurns != 5 || resume.Messages[0].Parts[0].Text != "pinned" || resume.DisabledToolTurns != 0 {
			t.Fatalf("backup replaced original after %v: %+v", end, resume)
		}
	}
}

func TestCheckpointForeignFuseKeepsPinnedProgress(t *testing.T) {
	s := NewCheckpointStore(t.TempDir())
	key := strings.Repeat("f", 64)
	c := newCheckpointCoordinator(s, key, "other", false)
	c.saveTurn("recheck", agent.TurnCheckpoint{Model: "first", CompletedTurns: 2, Messages: []llm.Message{llm.TextMessage("user", "first endpoint")}})
	cfg := agent.RunConfig{Model: "other", MaxTurns: 10, ContextWindow: 64, Tools: []agent.Tool{staticReadTool{out: strings.Repeat("x", 512)}}}
	client := &sequenceStreamer{responses: [][]llm.Event{toolCallEvents("read", "read_file", `{"path":"a.go"}`), terminalEvents("", "done")}}
	seeded := false
	res, err := c.runAgent(t.Context(), "recheck", client, cfg, []llm.Part{{Text: "fresh"}}, func(cp *agent.TurnCheckpoint) { seeded = cp != nil })
	if err != nil || seeded || res.Stats.StopReason != agent.StopReasonContextWindow {
		t.Fatalf("expected clean start and early fallback fuse, seeded=%v stats=%+v err=%v", seeded, res.Stats, err)
	}
	saved, err := s.Load(key)
	if err != nil || saved == nil || saved.InProgressAgents["recheck"].Model != "first" {
		t.Fatalf("lost original endpoint progress: %+v err=%v", saved, err)
	}
}

func TestCheckpointMarshalRepairsRawMessagesWithoutMutatingHistory(t *testing.T) {
	cp := checkpointWithWorkers(2, 10)
	broken := llm.Part{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{Args: json.RawMessage("{")}}
	raw := llm.Part{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Raw: json.RawMessage("bad")}}
	cp.SurveyMessages[1].Parts = append(cp.SurveyMessages[1].Parts, broken)
	for _, turn := range cp.InProgressAgents {
		turn.Messages[1].Parts = append(turn.Messages[1].Parts, broken)
		turn.Messages[3].Parts = append(turn.Messages[3].Parts, raw)
	}
	s := NewCheckpointStore(t.TempDir())
	if err := s.Save(&cp); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load(cp.Key)
	if err != nil || got == nil || len(got.InProgressAgents) != 2 {
		t.Fatalf("missing record: %v", err)
	}
	for _, turn := range got.InProgressAgents {
		if string(turn.Messages[1].Parts[1].ToolUse.Args) != "{}" || turn.Messages[3].Parts[1].Reasoning.Raw != nil {
			t.Fatal("invalid raw message survived")
		}
	}
	if string(broken.ToolUse.Args) != "{" || string(raw.Reasoning.Raw) != "bad" {
		t.Fatal("live state was modified")
	}
	cp.InProgressAgents = nil
	if _, err := marshalCheckpoint(&cp); err != nil {
		t.Fatalf("survey-only repair: %v", err)
	}
}

func TestCheckpointDeleteCoversMissingAndBrokenRecordsAndBusyKeys(t *testing.T) {
	dir := t.TempDir()
	key := strings.Repeat("c", 64)
	s := NewCheckpointStore(dir)
	write := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	other := write(strings.Repeat("d", 64) + ".test.tmp")
	wrong := write(key + ".keep.txt")
	for _, broken := range []bool{true, false} {
		if broken {
			write(key + ".json")
		}
		orphan := write(key + ".not.in.manifest.tmp")
		release, err := store.AcquireCheckpoint(dir, key)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Delete(key); !errors.Is(err, store.ErrCheckpointBusy) {
			t.Errorf("busy delete: %v", err)
		}
		if _, err := os.Stat(orphan); err != nil {
			t.Error(err)
		}
		release()
		if err := s.Delete(key); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(orphan); !os.IsNotExist(err) {
			t.Fatal("missed orphan")
		}
	}
	for _, p := range []string{other, wrong} {
		if _, err := os.Stat(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Delete("../" + key); err == nil {
		t.Fatal("invalid key accepted")
	}
	old := time.Now().Add(-store.CheckpointTTL - time.Hour)
	if err := s.Save(&Checkpoint{Key: key, Version: checkpointFormatVersion}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(dir, key+".json"), old, old); err != nil {
		t.Fatal(err)
	}
	if cp, err := s.Load(key); err != nil || cp != nil {
		t.Fatal("loaded expired record before sweep")
	}
}
