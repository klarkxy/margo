package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/llm"
)

func TestRebaseReadReceiptsPreservesDependencySource(t *testing.T) {
	const path = "vendor/example.com/lib/a.go"
	for _, note := range []string{"[system cache: example.com/lib@v1.4.0]", "[dependency replace: example.com/lib -> local/lib]", "[dependency fallback: local installation]", "[unknown source]"} {
		text := path + " (lines 1-2 of 2)\n" + note + "\n    1  hidden\n    2  " + strings.Repeat("x", 450) + "\n"
		w, ok := extractReadWindow("read_file", path, false, text)
		if !ok {
			t.Fatal("invalid fixture")
		}
		got, ok := w.numberedExcerpt(2, 2)
		if strings.HasPrefix(note, "[dependency fallback:") || note == "[unknown source]" {
			if ok {
				t.Fatal("reconstructed unverified source")
			}
			continue
		}
		if !ok || !strings.Contains(got, note+"\n    2  ") || strings.Contains(got, "hidden") {
			t.Fatalf("lost origin: %q", got)
		}
		call := &llm.ToolUse{Name: "read_file", Args: json.RawMessage(`{"path":"vendor/example.com/lib/a.go"}`)}
		if len(sourceWindows(call, got)) != 0 {
			t.Fatal("dependency credited as head evidence")
		}
	}
}

func TestRebaseReadReceiptsUsesEarlierResultsInDeliveryOrder(t *testing.T) {
	const path = "file.go"
	raw := json.RawMessage(`{"path":"file.go"}`)
	body := "file.go (lines 1-2 of 2)\n    1  " + strings.Repeat("x", 450) + "\n    2  other\n"
	w, ok := extractReadWindow("read_file", path, false, body)
	if !ok {
		t.Fatal("fixture is not a read window")
	}
	for _, batch := range []bool{false, true} {
		a := llm.ToolUse{ID: "a", Name: "read_file", Args: raw}
		b := llm.ToolUse{ID: "b", Name: "read_file", Args: raw}
		uses := []llm.Part{{Kind: llm.PartToolUse, ToolUse: &a}, {Kind: llm.PartToolUse, ToolUse: &b}}
		results := []llm.Part{toolResultPart(a, body, false), toolResultPart(b, w.receipt(1, 1), false)}
		if batch {
			a.Name = "read_files"
			a.Args = json.RawMessage(`{"files":[{"path":"file.go"},{"path":"file.go"}]}`)
			uses = uses[:1]
			results = []llm.Part{toolResultPart(a, "=== [1/2] ===\n"+body+"=== [2/2] ===\n"+w.receipt(1, 1), false)}
		}
		tail := []llm.Message{llm.TextMessage("user", "task"), {Role: "assistant", Parts: uses}, {Role: "user", Parts: results}}
		old := TurnCheckpoint{BaseHistoryLen: 2, Messages: append([]llm.Message{llm.TextMessage("user", "prefix"), llm.TextMessage("assistant", "summary")}, tail...)}
		next := TurnCheckpoint{Messages: CloneMessagesWithCacheMarks(tail, nil)}
		if !RebaseReadReceipts(&old, &next) || !strings.Contains(next.Messages[2].Parts[len(results)-1].ToolResult.Content, w.receipt(1, 1)) {
			t.Fatalf("batch=%t lost valid same-turn receipt", batch)
		}
		// A receipt cannot refer forward or to a different path.
		results[0].ToolResult.Content = strings.Replace(results[0].ToolResult.Content, "file.go", "wrong.go", 1)
		next.Messages = CloneMessagesWithCacheMarks(tail, nil)
		if RebaseReadReceipts(&old, &next) {
			t.Fatalf("batch=%t accepted unrelated source", batch)
		}
	}
}

func TestRebaseReadReceiptsRestoresExactToolAndInlinePartialReceipts(t *testing.T) {
	grepBody := "Found 15 matches in 1 files (showing 15, offset 0)\n" + strings.Repeat("a.go:10:func Target() error { return nil }\n", 15)
	grepCall := &llm.ToolUse{ID: "g1", Name: "grep", Args: json.RawMessage(`{"pattern":"Target"}`)}
	readBody := makeBodyRead("pkg/p.go", 1, 60, 120)
	readCall := &llm.ToolUse{ID: "r1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/p.go","start_line":1,"end_line":60}`)}

	oldSurvey := []llm.Message{
		llm.TextMessage("user", "prefix"),
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartToolUse, ToolUse: grepCall},
			{Kind: llm.PartToolUse, ToolUse: readCall},
		}},
		{Role: "user", Parts: []llm.Part{
			toolResultPart(*grepCall, grepBody, false),
			toolResultPart(*readCall, readBody, false),
		}},
	}
	inlineRead := "pkg/p.go (lines 30-75 of 120)\n[Unchanged in context: pkg/p.go lines 30-60 (of 120) already shown above]\n" +
		makeBodyRead("pkg/p.go", 61, 75, 120)[len("pkg/p.go (lines 61-75 of 120)\n"):]
	tailGrepCall := &llm.ToolUse{ID: "tg1", Name: "grep", Args: json.RawMessage(`{"pattern":"Target"}`)}
	tailReadCall := &llm.ToolUse{ID: "tr1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/p.go","start_line":30,"end_line":75}`)}
	tail := []llm.Message{
		llm.TextMessage("user", "task"),
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartToolUse, ToolUse: tailGrepCall},
			{Kind: llm.PartToolUse, ToolUse: tailReadCall},
		}},
		{Role: "user", Parts: []llm.Part{
			toolResultPart(*tailGrepCall, exactDedupReceipt("grep", len(grepBody)), false),
			toolResultPart(*tailReadCall, inlineRead, false),
		}},
	}

	oldCP := TurnCheckpoint{BaseHistoryLen: len(oldSurvey), Messages: append(CloneMessagesWithCacheMarks(oldSurvey, nil), CloneMessagesWithCacheMarks(tail, nil)...)}
	// New survey omits both the grep and the read -> RebaseReadReceipts must restore both verbatim!
	newSurvey := []llm.Message{llm.TextMessage("user", "slim-prefix")}
	nextCP := TurnCheckpoint{BaseHistoryLen: len(newSurvey), Messages: append(CloneMessagesWithCacheMarks(newSurvey, nil), CloneMessagesWithCacheMarks(tail, nil)...)}
	if !RebaseReadReceipts(&oldCP, &nextCP) {
		t.Fatal("RebaseReadReceipts failed to restore exact and inline partial receipts")
	}
	rebasedResults := nextCP.Messages[nextCP.BaseHistoryLen+2].Parts
	if rebasedResults[0].ToolResult.Content != grepBody {
		t.Fatalf("grep receipt not restored verbatim: %q", rebasedResults[0].ToolResult.Content)
	}
	if strings.Contains(rebasedResults[1].ToolResult.Content, dedupReceiptPrefix) || !strings.Contains(rebasedResults[1].ToolResult.Content, "   30  ") || !strings.Contains(rebasedResults[1].ToolResult.Content, "   75  ") {
		t.Fatalf("inline partial receipt not expanded verbatim:\n%s", rebasedResults[1].ToolResult.Content)
	}
}

func TestRebaseReadReceiptsHandlesGap4OverlapAndTailCompactedBatch(t *testing.T) {
	// 1. Gap-4 consistent narrower overlap in old survey must allow rebasing receipt from earlier covering window.
	full := makeBodyRead("pkg/big.go", 1, 100, 150)
	narrow := makeBodyRead("pkg/big.go", 90, 130, 150)
	c1 := &llm.ToolUse{ID: "c1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/big.go","start_line":1,"end_line":100}`)}
	c2 := &llm.ToolUse{ID: "c2", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/big.go","start_line":90,"end_line":130}`)}
	oldSurvey := []llm.Message{
		llm.TextMessage("user", "prefix"),
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: c1}, {Kind: llm.PartToolUse, ToolUse: c2}}},
		{Role: "user", Parts: []llm.Part{toolResultPart(*c1, full, false), toolResultPart(*c2, narrow, false)}},
	}
	w1, _ := extractReadWindow("read_file", "pkg/big.go", false, full)
	tc := &llm.ToolUse{ID: "t1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/big.go","start_line":10,"end_line":95}`)}
	tail := []llm.Message{
		llm.TextMessage("user", "task"),
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: tc}}},
		{Role: "user", Parts: []llm.Part{toolResultPart(*tc, w1.receipt(10, 95), false)}},
	}
	oldCP := TurnCheckpoint{BaseHistoryLen: len(oldSurvey), Messages: append(CloneMessagesWithCacheMarks(oldSurvey, nil), CloneMessagesWithCacheMarks(tail, nil)...)}
	newSurvey := []llm.Message{llm.TextMessage("user", "slim")}
	nextCP := TurnCheckpoint{BaseHistoryLen: len(newSurvey), Messages: append(CloneMessagesWithCacheMarks(newSurvey, nil), CloneMessagesWithCacheMarks(tail, nil)...)}
	if !RebaseReadReceipts(&oldCP, &nextCP) {
		t.Fatal("RebaseReadReceipts failed on Gap-4 receipt past consistent narrower overlap")
	}
	restored := nextCP.Messages[nextCP.BaseHistoryLen+2].Parts[0].ToolResult.Content
	if !strings.HasPrefix(restored, "pkg/big.go (lines 10-95 of 150)\n") || !strings.Contains(restored, "   95  ") {
		t.Fatalf("unexpected restored Gap-4 excerpt:\n%s", restored)
	}

	// Conflicting edit in newer narrow overlap MUST still reject receipt against stale earlier window.
	editedNarrow := strings.Replace(narrow, "   92  xxx", "   92  yyy", 1)
	oldSurveyEdited := CloneMessagesWithCacheMarks(oldSurvey, nil)
	oldSurveyEdited[2].Parts[1].ToolResult.Content = editedNarrow
	oldEditedCP := TurnCheckpoint{BaseHistoryLen: len(oldSurveyEdited), Messages: append(oldSurveyEdited, CloneMessagesWithCacheMarks(tail, nil)...)}
	nextEditedCP := TurnCheckpoint{BaseHistoryLen: len(newSurvey), Messages: append(CloneMessagesWithCacheMarks(newSurvey, nil), CloneMessagesWithCacheMarks(tail, nil)...)}
	if RebaseReadReceipts(&oldEditedCP, &nextEditedCP) {
		t.Fatal("RebaseReadReceipts accepted receipt past conflicting edited narrow overlap")
	}

	// 2. Tail turn with compacted read_files whose clean leading section seeded a later tail receipt.
	sec1 := makeBodyRead("pkg/first.go", 1, 25, 25)
	compactedBatch := "=== [1/2] ===\n" + sec1 + "=== [2/2] ===\npkg/second.go (lines 1-50 of 50)\n…tail" + compactedSuffix
	tb1 := &llm.ToolUse{ID: "tb1", Name: "read_files", Args: json.RawMessage(`{"files":[{"path":"pkg/first.go"},{"path":"pkg/second.go"}]}`)}
	tb2 := &llm.ToolUse{ID: "tb2", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/first.go","start_line":5,"end_line":20}`)}
	ws1, _ := extractReadWindow("read_file", "pkg/first.go", false, sec1)
	batchTail := []llm.Message{
		llm.TextMessage("user", "task"),
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: tb1}}},
		{Role: "user", Parts: []llm.Part{toolResultPart(*tb1, compactedBatch, false)}},
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: tb2}}},
		{Role: "user", Parts: []llm.Part{toolResultPart(*tb2, ws1.receipt(5, 20), false)}},
	}
	baseOld := []llm.Message{llm.TextMessage("user", "old")}
	baseNew := []llm.Message{llm.TextMessage("user", "new")}
	cpOld := TurnCheckpoint{BaseHistoryLen: 1, Messages: append(baseOld, CloneMessagesWithCacheMarks(batchTail, nil)...)}
	cpNext := TurnCheckpoint{BaseHistoryLen: 1, Messages: append(baseNew, CloneMessagesWithCacheMarks(batchTail, nil)...)}
	if !RebaseReadReceipts(&cpOld, &cpNext) {
		t.Fatal("RebaseReadReceipts failed when tail receipt referenced salvaged section of earlier compacted read_files")
	}
}
