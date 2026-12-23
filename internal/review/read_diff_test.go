package review

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/plan"
	"github.com/klarkxy/margo/internal/source"
)

func toolCallEvents(id, name, args string) []llm.Event {
	return []llm.Event{
		{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: id, Name: name}},
		{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: args}},
		{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}},
		{Kind: llm.EventDone, StopReason: "tool_use"},
	}
}

func TestReviewReadDiffAcrossGroupsAndL0Prefix(t *testing.T) {
	dir := t.TempDir()
	// Make two large files in separate directories so fullDiffCap is exceeded and
	// groups mode gives each reviewer only its own group's diff.
	makeLargeFile := func(path, marker string) *diff.File {
		lines := make([]diff.Line, 0, 200)
		var content strings.Builder
		for i := 1; i <= 200; i++ {
			text := fmt.Sprintf("// %s line %03d %s", marker, i, strings.Repeat("v", 400))
			lines = append(lines, diff.Line{Kind: diff.LineAdded, HeadLine: i, Text: text})
			content.WriteString(text + "\n")
		}
		fullPath := filepath.Join(dir, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, []byte(content.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		return &diff.File{
			Path:   path,
			Status: diff.StatusAdded,
			Added:  len(lines),
			Hunks:  []*diff.Hunk{{HeadStart: 1, HeadCount: len(lines), Lines: lines}},
		}
	}
	fa := makeLargeFile("alpha/a.go", "ALPHA_MARKER")
	fb := makeLargeFile("beta/b.go", "BETA_MARKER")
	secret := &diff.File{
		Path:           "secret.env",
		Status:         diff.StatusAdded,
		ExcludedReason: "sensitive path",
	}
	in := &source.ReviewInput{
		Mode:    source.ModeWorktree,
		RepoDir: dir,
		MainDir: dir,
		Base:    "base",
		Head:    "head",
		Diff:    &diff.Set{Files: []*diff.File{fa, fb, secret}},
		Rules:   []source.RuleFile{{Path: "AGENTS.md", Content: "Keep it safe."}},
	}
	common := BuildCommon(in, "en")
	if common.FullDiff {
		t.Fatal("fixture should exceed fullDiffCap so groups mode omits full diff from L2")
	}
	groups := plan.Groups(in.Diff.Reviewed(), plan.DefaultGroupDiffBudget)
	if len(groups) < 2 {
		t.Fatalf("expected at least 2 groups, got %d", len(groups))
	}

	var mu sync.Mutex
	var firstReq llm.Request
	var sawCrossGroupDiff, sawDeniedSecret, sawPagedRead bool
	var betaSavedID string
	client := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		mu.Lock()
		defer mu.Unlock()
		if firstReq.System == "" {
			firstReq = req
		} else {
			// Verify L0 (System + Tools), L1 (Repository), and L2 (Change) are byte-identical across groups.
			if req.System != firstReq.System || !reflect.DeepEqual(req.Tools, firstReq.Tools) {
				t.Errorf("L0 mismatch across group reviewers")
			}
			if req.Messages[0].Parts[0].Text != firstReq.Messages[0].Parts[0].Text ||
				req.Messages[0].Parts[1].Text != firstReq.Messages[0].Parts[1].Text {
				t.Errorf("L1/L2 mismatch across group reviewers")
			}
		}
		taskText := req.Messages[0].Parts[2].Text
		if !strings.Contains(taskText, "- alpha/a.go") {
			return terminalEvents("", `{"findings":[]}`)
		}
		switch len(req.Messages) {
		case 1:
			// Group 1 (alpha/a.go) calls read_diff for group 2's beta/b.go (>64KiB -> OutputStore).
			return toolCallEvents("rd1", "read_diff", `{"paths":["beta/b.go"]}`)
		case 3:
			res := req.Messages[len(req.Messages)-1].Parts[0].ToolResult
			if res == nil || res.IsError || !strings.Contains(res.Content, "=== beta/b.go (added, +200 -0) ===") || !strings.Contains(res.Content, "BETA_MARKER") {
				t.Errorf("unexpected cross-group read_diff result: %+v", res)
			} else {
				sawCrossGroupDiff = true
			}
			marker := "[read_result id="
			idx := strings.Index(res.Content, marker)
			if idx < 0 {
				t.Errorf("expected oversized read_diff to be saved to OutputStore, got len=%d", len(res.Content))
				return terminalEvents("", `{"findings":[]}`)
			}
			betaSavedID, _, _ = strings.Cut(res.Content[idx+len(marker):], " ")
			// Page from OutputStore via read_result AND try reading sensitive file via read_diff.
			return toolCallEvents("rd2", "read_result", fmt.Sprintf(`{"id":%q,"offset":0}`, betaSavedID))
		case 5:
			res := req.Messages[len(req.Messages)-1].Parts[0].ToolResult
			if res != nil && !res.IsError && strings.Contains(res.Content, "BETA_MARKER line 001") {
				sawPagedRead = true
			} else {
				t.Errorf("unexpected read_result page: %+v", res)
			}
			return toolCallEvents("rd3", "read_diff", `{"paths":["secret.env"]}`)
		case 7:
			res := req.Messages[len(req.Messages)-1].Parts[0].ToolResult
			if res != nil && res.IsError && strings.Contains(res.Content, "denied") {
				sawDeniedSecret = true
			} else {
				t.Errorf("expected secret.env to be denied, got: %+v", res)
			}
			return terminalEvents("", `{"findings":[]}`)
		default:
			return terminalEvents("", `{"findings":[]}`)
		}
	}}

	res, err := Run(t.Context(), Options{Input: in, Client: client, Model: "fake", Plan: "groups", Language: "en"})
	if err != nil || len(res.Failures) != 0 {
		t.Fatalf("review failed: err=%v failures=%+v", err, res.Failures)
	}
	if !sawCrossGroupDiff || !sawPagedRead || !sawDeniedSecret {
		t.Fatalf("missing assertions: crossGroup=%v paged=%v denied=%v", sawCrossGroupDiff, sawPagedRead, sawDeniedSecret)
	}
}

func TestReviewReadDiffL0CatalogIdenticalAcrossStages(t *testing.T) {
	in := surveyTestInput(t)
	in.Prior = []source.PriorFinding{{Finding: findingForTest("f1")}}
	var mu sync.Mutex
	var reqs []llm.Request
	client := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()
		lastParts := req.Messages[len(req.Messages)-1].Parts
		lastText := lastParts[len(lastParts)-1].Text
		switch {
		case strings.Contains(lastText, "rechecker"):
			return terminalEvents("", `{"rechecks":[{"id":"f1","status":"resolved","note":"fixed"}]}`)
		case strings.Contains(lastText, `"directions"`):
			return terminalEvents("", `{"directions":[{"name":"d1","focus":"check a","questions":["q1"]},{"name":"d2","focus":"check b","questions":["q2"]}],"assessment":{"verdict":"approved","summary":"ok","direction":""}}`)
		case strings.Contains(lastText, `"findings"`):
			return terminalEvents("", `{"findings":[]}`)
		default:
			return terminalEvents("", "survey summary")
		}
	}}
	_, err := Run(t.Context(), Options{Input: in, Client: client, Model: "fake", Plan: "survey"})
	if err != nil {
		t.Fatal(err)
	}
	if len(reqs) < 5 {
		t.Fatalf("expected survey+planner+2 directions+recheck requests, got %d", len(reqs))
	}
	hasReadDiff := false
	for _, tool := range reqs[0].Tools {
		if tool.Name == "read_diff" {
			hasReadDiff = true
		}
	}
	if !hasReadDiff {
		t.Fatal("read_diff missing from L0 tool catalog")
	}
	for i := 1; i < len(reqs); i++ {
		if reqs[i].System != reqs[0].System {
			t.Fatalf("request %d System drifted from request 0", i)
		}
		if !reflect.DeepEqual(reqs[i].Tools, reqs[0].Tools) {
			t.Fatalf("request %d Tools drifted from request 0", i)
		}
		if reqs[i].Messages[0].Parts[0].Text != reqs[0].Messages[0].Parts[0].Text ||
			reqs[i].Messages[0].Parts[1].Text != reqs[0].Messages[0].Parts[1].Text {
			t.Fatalf("request %d L1/L2 drifted from request 0", i)
		}
	}
}
