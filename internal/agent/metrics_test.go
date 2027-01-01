package agent

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

func TestExtractToolCallRecordsSingleReadsAndRangeSwap(t *testing.T) {
	calls := []*llm.ToolUse{
		{
			ID:   "c1",
			Name: "read_file",
			Args: json.RawMessage(`{"path":"./internal\\review\\run.go","start_line":10,"end_line":35}`),
		},
		{
			ID:   "c2",
			Name: "read_file",
			Args: json.RawMessage(`{"path":"internal/review/run.go","start_line":120,"end_line":40}`),
		},
		{
			ID:   "c3",
			Name: "read_base_file",
			Args: json.RawMessage(`{"path":"pkg/small.go"}`),
		},
		{
			ID:   "c4",
			Name: "read_file",
			Args: json.RawMessage(`{"path":"internal/review/run.go","start_line":10,"end_line":35}`),
		},
		{
			ID:   "c5",
			Name: "blame",
			Args: json.RawMessage(`{"path":"pkg/a.go","start_line":50,"end_line":10}`),
		},
	}
	results := []llm.Part{
		{
			Kind: llm.PartToolResult,
			ToolResult: &llm.ToolResult{
				ToolUseID: "c1",
				Content:   "internal/review/run.go (lines 10-35 of 500)\n   10  package review\n",
			},
		},
		{
			Kind: llm.PartToolResult,
			ToolResult: &llm.ToolResult{
				ToolUseID: "c2",
				Content:   "end_line (40) < start_line (120): end_line is a 1-based inclusive line number",
				IsError:   true,
			},
		},
		{
			Kind: llm.PartToolResult,
			ToolResult: &llm.ToolResult{
				ToolUseID: "c3",
				Content:   "base version of pkg/small.go (lines 1-15 of 15)\n    1  package pkg\n",
			},
		},
		{
			Kind: llm.PartToolResult,
			ToolResult: &llm.ToolResult{
				ToolUseID: "c4",
				Content:   "[Unchanged in context: internal/review/run.go lines 10-35 (of 500 lines) are identical to the earlier read of lines 10-35 above.]\n",
			},
		},
		{
			Kind: llm.PartToolResult,
			ToolResult: &llm.ToolResult{
				ToolUseID: "c5",
				Content:   "end_line (10) < start_line (50)",
				IsError:   true,
			},
		},
	}
	durations := []time.Duration{
		12 * time.Millisecond,
		3 * time.Millisecond,
		8 * time.Millisecond,
		1 * time.Millisecond,
		2 * time.Millisecond,
	}

	got := ExtractToolCallRecords(calls, results, durations)
	if len(got) != 5 {
		t.Fatalf("len(got) = %d, want 5", len(got))
	}

	if got[0].ReadPath != "internal/review/run.go" || got[0].ReadStart != 10 || got[0].ReadEnd != 35 || got[0].RangeSwapped || got[0].DedupHit || got[0].ReadFullFile {
		t.Fatalf("unexpected c1 record: %+v", got[0])
	}
	if got[0].Duration != 12*time.Millisecond || got[0].ResultBytes != len(results[0].ToolResult.Content) {
		t.Fatalf("unexpected c1 duration/bytes: %+v", got[0])
	}

	if !got[1].RangeSwapped || !got[1].IsError || got[1].ReadPath != "internal/review/run.go" {
		t.Fatalf("expected c2 range swap + error, got %+v", got[1])
	}

	if got[2].ReadPath != "pkg/small.go" || got[2].ReadStart != 1 || got[2].ReadEnd != 15 || !got[2].ReadFullFile {
		t.Fatalf("expected c3 whole-file read without explicit range, got %+v", got[2])
	}

	if !got[3].DedupHit || got[3].IsError || got[3].ReadStart != 10 || got[3].ReadEnd != 35 {
		t.Fatalf("expected c4 dedup hit, got %+v", got[3])
	}

	if !got[4].RangeSwapped || !got[4].IsError {
		t.Fatalf("expected c5 blame range swap, got %+v", got[4])
	}
}

func TestExtractToolCallRecordsBatchReadFiles(t *testing.T) {
	calls := []*llm.ToolUse{
		{
			ID:   "b1",
			Name: "read_files",
			Args: json.RawMessage(`{"files":[{"path":"a.go","start_line":1,"end_line":25},{"path":"b.go","start_line":80,"end_line":20,"base":true},{"path":"c.go","outline":true}]}`),
		},
	}
	content := "=== [1/3] ===\n[Unchanged in context: a.go lines 1-25 (of 100 lines) are identical to the earlier read of lines 1-100 above.]\n" +
		"\n=== [2/3] ===\n[adjusted: start_line 80 -> 20]\n[adjusted: end_line 20 -> 80]\nbase version of b.go (lines 20-80 of 200)\n   20  line\n" +
		"\n=== [3/3] ===\nc.go [outline] (lines 1-50 of 50)\n    1  func main()\n"
	results := []llm.Part{
		{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "b1", Content: content}},
	}

	got := ExtractToolCallRecords(calls, results, nil)
	if len(got) != 1 {
		t.Fatalf("len(got) = %d, want 1", len(got))
	}
	rec := got[0]
	if !rec.DedupHit || !rec.RangeSwapped {
		t.Fatalf("expected batch summary DedupHit=true and RangeSwapped=true, got %+v", rec)
	}
	if len(rec.BatchReads) != 3 {
		t.Fatalf("len(BatchReads) = %d, want 3", len(rec.BatchReads))
	}
	if !rec.BatchReads[0].DedupHit || rec.BatchReads[0].Path != "a.go" || rec.BatchReads[0].Start != 1 || rec.BatchReads[0].End != 25 {
		t.Fatalf("unexpected batch item 0: %+v", rec.BatchReads[0])
	}
	if !rec.BatchReads[1].RangeSwapped || !rec.BatchReads[1].Base || rec.BatchReads[1].Path != "b.go" || rec.BatchReads[1].Start != 20 || rec.BatchReads[1].End != 80 {
		t.Fatalf("unexpected batch item 1: %+v", rec.BatchReads[1])
	}
	if !rec.BatchReads[2].Outline || rec.BatchReads[2].Path != "c.go" {
		t.Fatalf("unexpected batch item 2: %+v", rec.BatchReads[2])
	}
}

func TestExtractToolCallRecordsBatchReadPartialFailure(t *testing.T) {
	calls := []*llm.ToolUse{
		{
			ID:   "bf1",
			Name: "read_files",
			Args: json.RawMessage(`{"files":[{"path":"ok.go","start_line":1,"end_line":60},{"path":"./bad.go","start_line":50,"end_line":20},{"path":"missing.go","start_line":1,"end_line":10}]}`),
		},
	}
	content := "=== [1/3] ===\nok.go (lines 1-60 of 200)\n    1  package ok\n" +
		"\n=== [2/3] ===\n[adjusted: path ./bad.go -> bad.go]\nbad.go [error: end_line (20) < start_line (50): end_line is a 1-based inclusive line number]\n" +
		"\n=== [3/3] ===\nmissing.go [error: file does not exist]\n"
	results := []llm.Part{
		{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "bf1", Content: content, IsError: false}},
	}

	got := ExtractToolCallRecords(calls, results, nil)
	if len(got) != 1 {
		t.Fatalf("len(got) = %d, want 1", len(got))
	}
	rec := got[0]
	if rec.IsError {
		t.Fatalf("expected outer IsError=false on partial-failure batch")
	}
	if !rec.RangeSwapped {
		t.Fatalf("expected RangeSwapped=true from item 1")
	}
	if len(rec.BatchReads) != 3 {
		t.Fatalf("len(BatchReads) = %d, want 3", len(rec.BatchReads))
	}
	if rec.BatchReads[0].IsError || rec.BatchReads[0].Path != "ok.go" || rec.BatchReads[0].Start != 1 || rec.BatchReads[0].End != 60 {
		t.Fatalf("expected item 0 valid, got %+v", rec.BatchReads[0])
	}
	if !rec.BatchReads[1].IsError || !rec.BatchReads[1].RangeSwapped || rec.BatchReads[1].Path != "bad.go" {
		t.Fatalf("expected item 1 IsError=true and RangeSwapped=true, got %+v", rec.BatchReads[1])
	}
	if !rec.BatchReads[2].IsError || rec.BatchReads[2].RangeSwapped || rec.BatchReads[2].Path != "missing.go" {
		t.Fatalf("expected item 2 IsError=true and RangeSwapped=false, got %+v", rec.BatchReads[2])
	}
}

func TestExtractToolCallRecordsGrepZeroMatchModes(t *testing.T) {
	calls := []*llm.ToolUse{
		{ID: "g1", Name: "grep", Args: json.RawMessage(`{"pattern":"nope"}`)},
		{ID: "g2", Name: "grep", Args: json.RawMessage(`{"pattern":"nope","mode":"files"}`)},
		{ID: "g3", Name: "grep", Args: json.RawMessage(`{"pattern":"nope","mode":"count"}`)},
		{ID: "g4", Name: "grep", Args: json.RawMessage(`{"pattern":"hit"}`)},
		{ID: "g5", Name: "grep", Args: json.RawMessage(`{"pattern":"["}`)},
	}
	results := []llm.Part{
		{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "g1", Content: "[adjusted: context 20 -> 10]\nFound 0 matches in 0 files (showing 0, offset 0)\n"}},
		{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "g2", Content: "Found 0 files (showing 0, offset 0)\n"}},
		{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "g3", Content: "Found 0 matches in 0 files (showing 0 files, offset 0)\n"}},
		{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "g4", Content: "Found 2 matches in 1 files (showing 2, offset 0)\na.go:1:hit\n"}},
		{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "g5", Content: "invalid regex", IsError: true}},
	}

	got := ExtractToolCallRecords(calls, results, nil)
	if len(got) != 5 {
		t.Fatalf("len(got) = %d, want 5", len(got))
	}
	for _, idx := range []int{0, 1, 2} {
		if !got[idx].ZeroMatch {
			t.Fatalf("grep idx %d expected ZeroMatch=true, got %+v", idx, got[idx])
		}
	}
	if got[3].ZeroMatch {
		t.Fatalf("grep idx 3 with matches should have ZeroMatch=false")
	}
	if got[4].ZeroMatch || !got[4].IsError {
		t.Fatalf("errored grep idx 4 should have IsError=true, ZeroMatch=false, got %+v", got[4])
	}
}

func TestExtractToolCallRecordsBatchReadCompacted(t *testing.T) {
	sec1 := "pkg/first.go (lines 1-25 of 25)\n    1  package pkg\n"
	sec2 := "[Unchanged in context: pkg/second.go lines 10-30 (of 80 lines) are identical to the earlier read of lines 1-80 above.]\n"
	compacted := "=== [1/3] ===\n" + sec1 +
		"=== [2/3] ===\n" + sec2 +
		"=== [3/3] ===\npkg/third.go (lines 1-50 of 50)\n    1  package pkg\n…\npkg/third.go [error: corrupted tail]\n" + compactedSuffix

	calls := []*llm.ToolUse{
		{
			ID:   "bc1",
			Name: "read_files",
			Args: json.RawMessage(`{"files":[{"path":"pkg/first.go"},{"path":"pkg/second.go"},{"path":"pkg/third.go","start_line":5,"end_line":20}]}`),
		},
		{
			ID:   "bc2",
			Name: "read_files",
			Args: json.RawMessage(`{"files":[{"path":"pkg/only.go"}]}`),
		},
	}
	results := []llm.Part{
		{
			Kind: llm.PartToolResult,
			ToolResult: &llm.ToolResult{
				ToolUseID: "bc1",
				Content:   compacted,
			},
		},
		{
			Kind: llm.PartToolResult,
			ToolResult: &llm.ToolResult{
				ToolUseID: "bc2",
				Content:   "=== [1/1] ===\npkg/only.go (lines 1-100 of 100)\n…tail" + compactedSuffix,
			},
		},
	}

	got := ExtractToolCallRecords(calls, results, nil)
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}

	rec := got[0]
	if !rec.DedupHit || rec.IsError {
		t.Fatalf("expected outer DedupHit=true and IsError=false, got %+v", rec)
	}
	if len(rec.BatchReads) != 3 {
		t.Fatalf("len(BatchReads) = %d, want 3", len(rec.BatchReads))
	}
	if rec.BatchReads[0].Path != "pkg/first.go" || rec.BatchReads[0].Start != 1 || rec.BatchReads[0].End != 25 || !rec.BatchReads[0].FullFile || rec.BatchReads[0].ResultBytes != len(sec1) {
		t.Fatalf("expected leading section 0 salvaged, got %+v", rec.BatchReads[0])
	}
	if rec.BatchReads[1].Path != "pkg/second.go" || !rec.BatchReads[1].DedupHit || !rec.BatchReads[1].WholeReceipt || rec.BatchReads[1].Start != 10 || rec.BatchReads[1].End != 30 || rec.BatchReads[1].ResultBytes != len(sec2) {
		t.Fatalf("expected leading section 1 salvaged, got %+v", rec.BatchReads[1])
	}
	// Corrupted tail section must be skipped rather than misparsed (explicit args still apply).
	if rec.BatchReads[2].Path != "pkg/third.go" || rec.BatchReads[2].ResultBytes != 0 || rec.BatchReads[2].IsError || rec.BatchReads[2].DedupHit || rec.BatchReads[2].Start != 5 || rec.BatchReads[2].End != 20 || rec.BatchReads[2].FullFile {
		t.Fatalf("expected corrupted tail section 2 skipped, got %+v", rec.BatchReads[2])
	}

	// Single-file compacted batch cannot be salvaged and must not parse corrupted content.
	single := got[1]
	if len(single.BatchReads) != 1 {
		t.Fatalf("len(single.BatchReads) = %d, want 1", len(single.BatchReads))
	}
	if single.BatchReads[0].Path != "pkg/only.go" || single.BatchReads[0].ResultBytes != 0 || single.BatchReads[0].Start != 0 || single.BatchReads[0].End != 0 || single.BatchReads[0].FullFile {
		t.Fatalf("expected single-file compacted batch to skip corrupted content, got %+v", single.BatchReads[0])
	}
}

func TestExtractToolCallRecordsPathNormalizationParity(t *testing.T) {
	const spacedRaw = " pkg/spaced.go "
	// cleanDedupPath intentionally preserves leading/trailing whitespace (unlike
	// the removed normalizeMetricsPath); assert the exact literal so both the
	// concrete normalization contract and parity with cleanDedupPath are locked in.
	const wantSpaced = " pkg/spaced.go "
	if gotDedup, ok := cleanDedupPath(spacedRaw); !ok || gotDedup != wantSpaced {
		t.Fatalf("cleanDedupPath(%q) = (%q, %v), want (%q, true)", spacedRaw, gotDedup, ok, wantSpaced)
	}

	calls := []*llm.ToolUse{
		{
			ID:   "p1",
			Name: "read_file",
			Args: json.RawMessage(`{"path":" pkg/spaced.go "}`),
		},
		{
			ID:   "p2",
			Name: "read_file",
			Args: json.RawMessage(`{"path":"."}`),
		},
		{
			ID:   "p3",
			Name: "read_file",
			Args: json.RawMessage(`{"path":"bad\npath.go"}`),
		},
		{
			ID:   "p4",
			Name: "read_files",
			Args: json.RawMessage(`{"files":[{"path":"./dir\\sub\\file.go"},{"path":" pkg/spaced.go "}]}`),
		},
	}
	results := []llm.Part{
		{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "p1", Content: " pkg/spaced.go  (lines 1-5 of 5)\n    1  package pkg\n"}},
		{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "p2", Content: "not found", IsError: true}},
		{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "p3", Content: "base version of pkg/fallback.go (lines 1-3 of 3)\n    1  package pkg\n"}},
		{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "p4", Content: "=== [1/2] ===\ndir/sub/file.go (lines 1-2 of 2)\n    1  a\n\n=== [2/2] ===\n pkg/spaced.go  (lines 1-2 of 2)\n    1  b\n"}},
	}

	got := ExtractToolCallRecords(calls, results, nil)
	if len(got) != 4 {
		t.Fatalf("len(got) = %d, want 4", len(got))
	}
	if got[0].ReadPath != wantSpaced {
		t.Fatalf("p1 ReadPath = %q, want %q (parity with cleanDedupPath)", got[0].ReadPath, wantSpaced)
	}
	if got[1].ReadPath != "" {
		t.Fatalf("p2 ReadPath = %q, want empty for dot path", got[1].ReadPath)
	}
	if got[2].ReadPath != "pkg/fallback.go" {
		t.Fatalf("p3 ReadPath = %q, want fallback header path pkg/fallback.go", got[2].ReadPath)
	}
	if len(got[3].BatchReads) != 2 || got[3].BatchReads[0].Path != "dir/sub/file.go" || got[3].BatchReads[1].Path != wantSpaced {
		t.Fatalf("unexpected p4 batch paths: %+v", got[3].BatchReads)
	}
}

func TestObserverFuncNilSafe(t *testing.T) {
	var fn ObserverFunc
	fn.OnTurn(TurnEvent{Turn: 1})

	var got int
	ObserverFunc(func(ev TurnEvent) { got = ev.Turn }).OnTurn(TurnEvent{Turn: 3})
	if got != 3 {
		t.Fatalf("got turn %d, want 3", got)
	}
}
