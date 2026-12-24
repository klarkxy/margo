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

func TestReviewReadDiffFoldedFileAndL0Prefix(t *testing.T) {
	dir := t.TempDir()
	// Make two large files so fullDiffCap is exceeded and L2 folds one of them
	// with `[large diff omitted ...; use read_diff]` while Survey/directions run.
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
	fb := makeLargeFile("beta/b_test.go", "BETA_MARKER")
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
	if common.FullDiff || !common.FoldedFiles["beta/b_test.go"] || common.FoldedFiles["alpha/a.go"] {
		t.Fatalf("expected beta/b_test.go folded and alpha/a.go kept in L2, FullDiff=%v folded=%v", common.FullDiff, common.FoldedFiles)
	}

	var mu sync.Mutex
	var firstReq llm.Request
	var sawFoldedDiff, sawDeniedSecret, sawPagedRead bool
	var betaSavedID string
	client := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		mu.Lock()
		defer mu.Unlock()
		if firstReq.System == "" {
			firstReq = req
		} else {
			if req.System != firstReq.System || !reflect.DeepEqual(req.Tools, firstReq.Tools) {
				t.Errorf("L0 mismatch across stages")
			}
			if req.Messages[0].Parts[0].Text != firstReq.Messages[0].Parts[0].Text ||
				req.Messages[0].Parts[1].Text != firstReq.Messages[0].Parts[1].Text {
				t.Errorf("L1/L2 mismatch across stages")
			}
		}
		lastParts := req.Messages[len(req.Messages)-1].Parts
		lastText := lastParts[len(lastParts)-1].Text
		if strings.Contains(lastText, "plan the review") {
			return terminalEvents("", `{"directions":[{"name":"core","focus":"check alpha","questions":["ok?"]}],"assessment":{"verdict":"approved","summary":"ok","direction":""}}`)
		}
		if strings.Contains(lastText, "review direction") {
			return terminalEvents("", `{"findings":[]}`)
		}
		// Survey exercises read_diff on the folded file, pages OutputStore via read_result, and tries secret.env.
		switch len(req.Messages) {
		case 1:
			return toolCallEvents("rd1", "read_diff", `{"paths":["beta/b_test.go"]}`)
		case 3:
			res := req.Messages[len(req.Messages)-1].Parts[0].ToolResult
			if res == nil || res.IsError || !strings.Contains(res.Content, "=== beta/b_test.go (added, +200 -0) ===") || !strings.Contains(res.Content, "BETA_MARKER") {
				t.Errorf("unexpected folded read_diff result: %+v", res)
			} else {
				sawFoldedDiff = true
			}
			marker := "[read_result id="
			idx := strings.Index(res.Content, marker)
			if idx < 0 {
				t.Errorf("expected oversized read_diff to be saved to OutputStore, got len=%d", len(res.Content))
				return terminalEvents("", "survey summary")
			}
			betaSavedID, _, _ = strings.Cut(res.Content[idx+len(marker):], " ")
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
			return terminalEvents("", "survey summary")
		default:
			return terminalEvents("", "survey summary")
		}
	}}

	res, err := Run(t.Context(), Options{Input: in, Client: client, Model: "fake", Plan: "survey", Language: "en"})
	if err != nil || len(res.Failures) != 0 {
		t.Fatalf("review failed: err=%v failures=%+v", err, res.Failures)
	}
	if !sawFoldedDiff || !sawPagedRead || !sawDeniedSecret {
		t.Fatalf("missing assertions: folded=%v paged=%v denied=%v", sawFoldedDiff, sawPagedRead, sawDeniedSecret)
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
