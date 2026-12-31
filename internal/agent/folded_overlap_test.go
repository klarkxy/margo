package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/llm"
)

func TestFoldedOverlapPreservesChangesAndRebases(t *testing.T) {
	const path = "pkg/example.go"
	const marker = "[Same as diff: head lines 31-40]\n"
	var b strings.Builder
	fmt.Fprintf(&b, "%s (lines 1-80 of 100)\n", path)
	for line := 1; line <= 80; line++ {
		if line == 31 {
			b.WriteString(marker)
			line = 40
			continue
		}
		fmt.Fprintf(&b, "%5d  %s\n", line, strings.Repeat("x", 35))
	}
	body := b.String()
	call := &llm.ToolUse{ID: "source", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/example.go","start_line":1,"end_line":80}`)}
	msgs := func(c *llm.ToolUse, s string) []llm.Message {
		return []llm.Message{
			{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: c}}},
			{Role: "user", Parts: []llm.Part{toolResultPart(*c, s, false)}},
		}
	}
	survey := msgs(call, body)
	windows := collectContextReads(survey)
	fresh := strings.Replace(body, "   60  xxx", "   60  NEW", 1)
	result, prior := dedupSingleSectionWithFold("read_file", path, false, fresh, windows, true)
	if !strings.Contains(result, "   60  NEW") || !strings.Contains(result, marker) || strings.Count(result, dedupReceiptPrefix) != 3 || len(result) >= len(fresh) {
		t.Fatalf("unsafe result: %s", result)
	}
	nextCall := *call
	nextCall.ID = "next"
	sections := ResolveHeadReadReceipts(survey, &nextCall, result)
	if len(sections) != 3 || sections[0].Last != 30 || sections[1].First != 41 || sections[1].Last != 59 || sections[2].First != 61 {
		t.Fatalf("bad receipt spans: %+v", sections)
	}
	again, _ := dedupSingleSectionWithFold("read_file", path, false, fresh, prior, true)
	if !IsDedupReceipt(again) {
		t.Fatal("identical folded read not deduplicated")
	}
	repeat := nextCall
	repeat.ID = "repeat"
	tail := append(msgs(&nextCall, result), msgs(&repeat, again)...)
	rec := ExtractToolCallRecords([]*llm.ToolUse{&nextCall}, tail[1].Parts, nil)
	if len(rec) != 1 || !rec[0].DedupHit || rec[0].WholeReceipt {
		t.Fatal("inline dedup missing from metrics")
	}
	old := TurnCheckpoint{BaseHistoryLen: len(survey), Messages: append(survey, tail...)}
	replacement := TurnCheckpoint{BaseHistoryLen: 1, Messages: append([]llm.Message{llm.TextMessage("user", "summary")}, CloneMessagesWithCacheMarks(tail, nil)...)}
	if !RebaseReadReceipts(&old, &replacement) || replacement.Messages[2].Parts[0].ToolResult.Content != fresh {
		t.Fatal("compacted checkpoint did not recover verbatim visible lines")
	}
	for _, invalid := range []string{strings.Replace(body, "of 100", "of 200", 1), body + hardTruncatedSuffix, strings.Replace(body, path, "pkg/other.go", 1)} {
		if got, _ := dedupSingleSectionWithFold("read_file", path, false, invalid, windows, true); got != invalid {
			t.Fatal("deduped unverified read")
		}
	}
}

func TestReadReceiptRequiresSpan(t *testing.T) {
	if containsReadReceipt("code\n" + dedupReceiptPrefix + " arbitrary text") {
		t.Fatal("literal receipt prefix counted as a hit")
	}
}
