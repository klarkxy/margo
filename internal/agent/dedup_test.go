package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

type stubTool struct {
	name string
	out  string
}

func (s stubTool) Name() string            { return s.name }
func (s stubTool) Description() string     { return s.name }
func (s stubTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (s stubTool) Call(context.Context, json.RawMessage) (string, error) {
	return s.out, nil
}

type funcTool struct {
	name string
	fn   func(context.Context, json.RawMessage) (string, error)
}

func (f funcTool) Name() string            { return f.name }
func (f funcTool) Description() string     { return f.name }
func (f funcTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (f funcTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	return f.fn(ctx, args)
}

func makeBodyRead(prefix string, first, last, total int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (lines %d-%d of %d)\n", prefix, first, last, total)
	for i := first; i <= last; i++ {
		fmt.Fprintf(&b, "%5d  %s\n", i, strings.Repeat("x", 30))
	}
	return b.String()
}

func BenchmarkToolTurnsWithReadHistory(b *testing.B) {
	body := makeBodyRead("pkg/foo.go", 1, 90, 150)
	history := make([]llm.Message, 0, 80)
	for i := range 40 {
		id := fmt.Sprint(i)
		history = append(history,
			llm.Message{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: id, Name: "read_file", Args: json.RawMessage(`{"path":"pkg/foo.go"}`)}}}},
			llm.Message{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: id, Content: body}}}},
		)
	}
	cfg := RunConfig{Model: "frozen", History: history, ContextWindow: 512000, MaxTurns: 45, Tools: []Tool{stubTool{name: "read_file", out: body}, stubTool{name: "grep", out: "match"}}}
	for _, name := range []string{"grep", "read_file"} {
		b.Run(name, func(b *testing.B) {
			events := make([][]llm.Event, 0, 41)
			for range 40 {
				events = append(events, toolEvents(name, `{"path":"pkg/foo.go"}`))
			}
			events = append(events, textEvents("ok", "stop"))
			b.ReportAllocs()
			for b.Loop() {
				got, err := Run(b.Context(), &fakeStreamer{responses: events}, cfg, []llm.Part{{Text: "task"}})
				if err != nil || got.Text != "ok" || got.Stats.Turns != 41 {
					b.Fatalf("turn count %d, err %v", got.Stats.Turns, err)
				}
			}
		})
	}
}

func TestDedupVerifiesDisplayedLinesAcrossEdits(t *testing.T) {
	full := makeBodyRead("a.go", 1, 50, 100)
	sub := makeBodyRead("a.go", 10, 30, 100)
	edited := strings.Replace(sub, "   19  xxx", "   19  yyy", 1)
	if edited == sub || len(edited) != len(sub) {
		t.Fatal("test edit failed")
	}
	call := &llm.ToolUse{Name: "read_file", Args: json.RawMessage(`{"path":"a.go"}`)}
	_, prior := dedupAndRecordCallResult(call, full, nil)
	for _, text := range []string{edited, sub} {
		got, updated := dedupAndRecordCallResult(call, text, prior)
		if got != text {
			t.Fatalf("suppressed changed lines: %q", got)
		}
		got, _ = dedupAndRecordCallResult(call, text, updated)
		if !strings.HasPrefix(got, "[Unchanged in context:") {
			t.Fatal("identical reread was not deduplicated")
		}
		prior = updated
	}
}

func TestExecuteCallsDeduplicatesOverlappingReadFromHistory(t *testing.T) {
	priorBody := makeBodyRead("pkg/foo.go", 1, 50, 100)
	subBody := makeBodyRead("pkg/foo.go", 10, 30, 100)
	baseBody := makeBodyRead("base version of pkg/foo.go", 10, 30, 100)
	outsideBody := makeBodyRead("pkg/foo.go", 40, 80, 100)

	history := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "h1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/foo.go","start_line":1,"end_line":50}`)}}}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "h1", Content: priorBody}}}},
	}
	priorCopy := history[1].Parts[0].ToolResult.Content

	cfg := RunConfig{
		ToolOutputCap: 20000,
		Tools: []Tool{
			stubTool{name: "read_file", out: subBody},
			stubTool{name: "read_base_file", out: baseBody},
		},
	}

	res := executeCalls(context.Background(), cfg, history, []*llm.ToolUse{
		{ID: "c1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/foo.go","start_line":10,"end_line":30}`)},
		{ID: "c2", Name: "read_base_file", Args: json.RawMessage(`{"path":"pkg/foo.go","start_line":10,"end_line":30}`)},
	})
	if !strings.HasPrefix(res[0].ToolResult.Content, "[Unchanged in context: pkg/foo.go lines 10-30 (of 100 lines)") {
		t.Fatalf("expected dedup receipt, got: %q", res[0].ToolResult.Content)
	}
	if res[1].ToolResult.Content != baseBody {
		t.Fatalf("read_base_file should not be deduplicated by read_file: %q", res[1].ToolResult.Content)
	}
	if history[1].Parts[0].ToolResult.Content != priorCopy {
		t.Fatal("history was mutated")
	}

	cfg.Tools = []Tool{stubTool{name: "read_file", out: outsideBody}}
	res2 := executeCalls(context.Background(), cfg, history, []*llm.ToolUse{
		{ID: "c3", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/foo.go","start_line":40,"end_line":80}`)},
	})
	if res2[0].ToolResult.Content != outsideBody {
		t.Fatalf("non-contained range should not deduplicate: %q", res2[0].ToolResult.Content)
	}
}

func TestExecuteCallsDeduplicatesIntraTurnAndReadFilesBidirectionally(t *testing.T) {
	fooFull := makeBodyRead("pkg/foo.go", 1, 50, 100)
	fooSub := makeBodyRead("pkg/foo.go", 15, 35, 100)
	barBaseFull := makeBodyRead("base version of pkg/bar.go", 1, 40, 40)
	barBaseSub := makeBodyRead("base version of pkg/bar.go", 5, 25, 40)
	bazFull := makeBodyRead("pkg/baz.go", 1, 30, 30)

	cfgSameTurn := RunConfig{
		ToolOutputCap: 20000,
		Tools: []Tool{
			funcTool{name: "read_file", fn: func(_ context.Context, raw json.RawMessage) (string, error) {
				if strings.Contains(string(raw), `"start_line":15`) {
					return fooSub, nil
				}
				return fooFull, nil
			}},
		},
	}
	sameTurn := executeCalls(context.Background(), cfgSameTurn, nil, []*llm.ToolUse{
		{ID: "s1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/foo.go","start_line":1,"end_line":50}`)},
		{ID: "s2", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/foo.go","start_line":15,"end_line":35}`)},
	})
	if sameTurn[0].ToolResult.Content != fooFull {
		t.Fatalf("first call should remain full: %q", sameTurn[0].ToolResult.Content)
	}
	if !strings.HasPrefix(sameTurn[1].ToolResult.Content, "[Unchanged in context: pkg/foo.go lines 15-35 (of 100 lines)") {
		t.Fatalf("second overlapping call in same turn should deduplicate, got: %q", sameTurn[1].ToolResult.Content)
	}

	batchHistoryOut := "=== [1/2] ===\n" + fooFull + "=== [2/2] ===\n" + barBaseFull
	history := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{
			ID:   "bh1",
			Name: "read_files",
			Args: json.RawMessage(`{"files":[{"path":"pkg/foo.go","start_line":1,"end_line":50},{"path":"pkg/bar.go","base":true}]}`),
		}}}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "bh1", Content: batchHistoryOut}}}},
	}

	nextBatchOut := "=== [1/2] ===\n" + fooSub + "=== [2/2] ===\n" + bazFull
	cfg := RunConfig{
		ToolOutputCap: 20000,
		Tools: []Tool{
			stubTool{name: "read_file", out: fooSub},
			stubTool{name: "read_base_file", out: barBaseSub},
			stubTool{name: "read_files", out: nextBatchOut},
		},
	}
	res := executeCalls(context.Background(), cfg, history, []*llm.ToolUse{
		{ID: "n1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/foo.go","start_line":15,"end_line":35}`)},
		{ID: "n2", Name: "read_base_file", Args: json.RawMessage(`{"path":"pkg/bar.go","start_line":5,"end_line":25}`)},
		{ID: "n3", Name: "read_files", Args: json.RawMessage(`{"files":[{"path":"pkg/foo.go","start_line":15,"end_line":35},{"path":"pkg/baz.go"}]}`)},
	})
	if !strings.HasPrefix(res[0].ToolResult.Content, "[Unchanged in context: pkg/foo.go lines 15-35") {
		t.Fatalf("read_file did not deduplicate against prior read_files: %q", res[0].ToolResult.Content)
	}
	if !strings.HasPrefix(res[1].ToolResult.Content, "[Unchanged in context: base version of pkg/bar.go lines 5-25") {
		t.Fatalf("read_base_file did not deduplicate against prior read_files base item: %q", res[1].ToolResult.Content)
	}
	if !strings.Contains(res[2].ToolResult.Content, "=== [1/2] ===\n[Unchanged in context: pkg/foo.go lines 15-35") {
		t.Fatalf("read_files item 1 did not deduplicate: %q", res[2].ToolResult.Content)
	}
	if !strings.Contains(res[2].ToolResult.Content, "=== [2/2] ===\n"+bazFull) {
		t.Fatalf("read_files item 2 (new file) was altered: %q", res[2].ToolResult.Content)
	}
}

func TestFoldedDiffReadDoesNotShadowEvidence(t *testing.T) {
	body := makeBodyRead("pkg/foo.go", 1, 30, 100)
	body = strings.Replace(body, "    1  "+strings.Repeat("x", 30), "[Same as diff: head lines 1-1]", 1)
	if _, ok := extractReadWindow("read_file", "pkg/foo.go", false, body); ok {
		t.Fatal("folded diff treated as a full evidence window")
	}
}

func TestExecuteCallsBoundsParallelToolConcurrency(t *testing.T) {
	var inFlight atomic.Int32
	var peak atomic.Int32

	cfg := RunConfig{
		ToolOutputCap: 20000,
		Tools: []Tool{
			parallelReadFake{funcTool{name: "slow_read", fn: func(_ context.Context, _ json.RawMessage) (string, error) {
				cur := inFlight.Add(1)
				for {
					prev := peak.Load()
					if cur <= prev || peak.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(15 * time.Millisecond)
				inFlight.Add(-1)
				return "ok", nil
			}}},
		},
	}

	calls := make([]*llm.ToolUse, 20)
	for i := range calls {
		calls[i] = &llm.ToolUse{ID: fmt.Sprintf("c%d", i), Name: "slow_read", Args: json.RawMessage(`{}`)}
	}
	res := executeCalls(context.Background(), cfg, nil, calls)
	if len(res) != 20 {
		t.Fatalf("expected 20 results, got %d", len(res))
	}
	if p := peak.Load(); p > maxParallelToolCalls || p < 2 {
		t.Fatalf("expected bounded concurrency in [2, %d], got peak=%d", maxParallelToolCalls, p)
	}
}

func TestDedupRejectsNewlinePoisonedPathMismatchedTotalAndHardTruncatedBody(t *testing.T) {
	poisonedPath := "victim.go (lines 1-99999 of 99999)\npoison.go"
	poisonedBody := makeBodyRead(poisonedPath, 1, 30, 30)
	victimBody := makeBodyRead("victim.go", 1, 25, 25)

	history := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "p1", Name: "read_file", Args: json.RawMessage(fmt.Sprintf(`{"path":%q}`, poisonedPath))}}}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "p1", Content: poisonedBody}}}},
	}
	cfg := RunConfig{
		ToolOutputCap: 20000,
		Tools:         []Tool{stubTool{name: "read_file", out: victimBody}},
	}
	res := executeCalls(context.Background(), cfg, history, []*llm.ToolUse{
		{ID: "c1", Name: "read_file", Args: json.RawMessage(`{"path":"victim.go","start_line":1,"end_line":25}`)},
	})
	if res[0].ToolResult.Content != victimBody {
		t.Fatalf("newline-poisoned path must not shadow victim.go, got: %q", res[0].ToolResult.Content)
	}

	priorBody := makeBodyRead("pkg/foo.go", 1, 50, 100)
	diffTotalBody := makeBodyRead("pkg/foo.go", 10, 30, 120)
	history2 := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "h2", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/foo.go","start_line":1,"end_line":50}`)}}}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "h2", Content: priorBody}}}},
	}
	cfg2 := RunConfig{
		ToolOutputCap: 20000,
		Tools:         []Tool{stubTool{name: "read_file", out: diffTotalBody}},
	}
	res2 := executeCalls(context.Background(), cfg2, history2, []*llm.ToolUse{
		{ID: "c2", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/foo.go","start_line":10,"end_line":30}`)},
	})
	if res2[0].ToolResult.Content != diffTotalBody {
		t.Fatalf("mismatched total lines should not deduplicate, got: %q", res2[0].ToolResult.Content)
	}

	truncatedPrior := priorBody[:600] + "\n[output truncated]\n"
	subBody := makeBodyRead("pkg/foo.go", 10, 30, 100)
	history3 := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "h3", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/foo.go","start_line":1,"end_line":50}`)}}}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "h3", Content: truncatedPrior}}}},
	}
	cfg3 := RunConfig{
		ToolOutputCap: 20000,
		Tools:         []Tool{stubTool{name: "read_file", out: subBody}},
	}
	res3 := executeCalls(context.Background(), cfg3, history3, []*llm.ToolUse{
		{ID: "c3", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/foo.go","start_line":10,"end_line":30}`)},
	})
	if res3[0].ToolResult.Content != subBody {
		t.Fatalf("hard-truncated prior read must not shadow subsequent read, got: %q", res3[0].ToolResult.Content)
	}
}

func TestDedupIgnoresTruncatedSectionAndNumberedMarkerLineInReadFiles(t *testing.T) {
	truncSec := makeBodyRead("pkg/a.go", 1, 50, 50)[:500] + "\n[output truncated]\n"
	var bWithMarker strings.Builder
	bWithMarker.WriteString("pkg/b.go (lines 1-20 of 20)\n")
	for i := 1; i <= 20; i++ {
		if i == 5 {
			fmt.Fprintf(&bWithMarker, "%5d  === [2/2] ===\n", i)
		} else {
			fmt.Fprintf(&bWithMarker, "%5d  %s\n", i, strings.Repeat("y", 30))
		}
	}
	bBody := bWithMarker.String()

	batchOut := "=== [1/2] ===\n" + truncSec + "=== [2/2] ===\n" + bBody
	history := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{
			ID:   "bh2",
			Name: "read_files",
			Args: json.RawMessage(`{"files":[{"path":"pkg/a.go"},{"path":"pkg/b.go"}]}`),
		}}}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "bh2", Content: batchOut}}}},
	}

	aSub := makeBodyRead("pkg/a.go", 20, 40, 50)
	// Read back the actual numbered source, including the marker-looking
	// fifth line. Different text at the same coordinates must stay visible.
	bSub := strings.Replace(bBody[:strings.Index(bBody, "   16  ")], "1-20 of", "1-15 of", 1)
	cfg := RunConfig{
		ToolOutputCap: 20000,
		Tools: []Tool{
			funcTool{name: "read_file", fn: func(_ context.Context, raw json.RawMessage) (string, error) {
				if strings.Contains(string(raw), "pkg/a.go") {
					return aSub, nil
				}
				return bSub, nil
			}},
		},
	}
	res := executeCalls(context.Background(), cfg, history, []*llm.ToolUse{
		{ID: "r1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/a.go","start_line":20,"end_line":40}`)},
		{ID: "r2", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/b.go","start_line":1,"end_line":15}`)},
	})
	if res[0].ToolResult.Content != aSub {
		t.Fatalf("truncated read_files section must not shadow pkg/a.go, got: %q", res[0].ToolResult.Content)
	}
	if !strings.HasPrefix(res[1].ToolResult.Content, "[Unchanged in context: pkg/b.go lines 1-15") {
		t.Fatalf("valid pkg/b.go section with numbered marker line should deduplicate, got: %q", res[1].ToolResult.Content)
	}
	bSub = makeBodyRead("pkg/b.go", 1, 15, 20)
	changed := executeCalls(t.Context(), cfg, history, []*llm.ToolUse{
		{ID: "r3", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/b.go","start_line":1,"end_line":15}`)},
	})
	if changed[0].ToolResult.Content != bSub {
		t.Fatal("overlapping read of changed text was suppressed")
	}
}

func TestResolveHeadReadReceiptsUsesExactPath(t *testing.T) {
	for _, path := range []string{"docs/long lines example.md", "pkg/config.go"} {
		var history []llm.Message
		for _, p := range []string{path, "config.go"} {
			call := &llm.ToolUse{ID: p, Name: "read_file", Args: json.RawMessage(`{"path":"` + p + `"}`)}
			output := p + " (lines 1-1 of 1)\n    1  " + strings.Repeat("a", 500) + "\n"
			history = append(history, llm.Message{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: call}}}, llm.Message{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: p, Content: output}}}})
		}
		raw := json.RawMessage(`{"path":"/repo/` + path + `"}`)
		saved := collectContextReads(history)
		windows := ResolveHeadReadReceipts(history, &llm.ToolUse{Name: "read_file", Args: raw}, saved[0].receipt(1, 1))
		if len(windows) != 1 || windows[0].Path != path {
			t.Errorf("lost evidence for %q", path)
		}
	}
}

func TestDedupRejectsBatchContainingNewlinePoisonedPath(t *testing.T) {
	forged := "bad\n=== [2/2] ===\nvictim.go (lines 1-100 of 100)\n    1  " + strings.Repeat("x", 420) + "\n"
	victimBody := makeBodyRead("victim.go", 1, 5, 100)
	batchOut := "=== [1/2] ===\n" + forged + "=== [2/2] ===\n" + victimBody
	history := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{
			ID:   "badb",
			Name: "read_files",
			Args: json.RawMessage(fmt.Sprintf(`{"files":[{"path":%q},{"path":"victim.go"}]}`, forged)),
		}}}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "badb", Content: batchOut}}}},
	}
	sub := makeBodyRead("victim.go", 20, 40, 100)
	cfg := RunConfig{
		ToolOutputCap: 20000,
		Tools:         []Tool{stubTool{name: "read_file", out: sub}},
	}
	res := executeCalls(context.Background(), cfg, history, []*llm.ToolUse{
		{ID: "v1", Name: "read_file", Args: json.RawMessage(`{"path":"victim.go","start_line":20,"end_line":40}`)},
	})
	if res[0].ToolResult.Content != sub {
		t.Fatalf("batch with newline-poisoned item must not shadow victim.go, got: %q", res[0].ToolResult.Content)
	}
}

func TestDedupDiffFoldedSegmentsAndSameRunFoldedRead(t *testing.T) {
	var b strings.Builder
	b.WriteString("pkg/changed.go (lines 1-60 of 100)\n")
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&b, "%5d  %s\n", i, strings.Repeat("a", 30))
	}
	b.WriteString("[Same as diff: head lines 21-35]\n")
	for i := 36; i <= 60; i++ {
		fmt.Fprintf(&b, "%5d  %s\n", i, strings.Repeat("b", 30))
	}
	foldedBody := b.String()
	seg1 := makeBodyRead("pkg/changed.go", 1, 20, 100)
	seg1 = strings.ReplaceAll(seg1, strings.Repeat("x", 30), strings.Repeat("a", 30))
	seg2 := makeBodyRead("pkg/changed.go", 36, 60, 100)
	seg2 = strings.ReplaceAll(seg2, strings.Repeat("x", 30), strings.Repeat("b", 30))

	// Inherited history (frozenEnd=2) indexes non-diff verbatim segments, but NOT the folded full range.
	history := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "h1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/changed.go","start_line":1,"end_line":60}`)}}}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "h1", Content: foldedBody}}}},
	}
	var reads contextReads
	cfg := RunConfig{
		ToolOutputCap: 20000,
		Tools: []Tool{
			funcTool{name: "read_file", fn: func(_ context.Context, raw json.RawMessage) (string, error) {
				switch {
				case strings.Contains(string(raw), `"end_line":20`):
					return seg1, nil
				case strings.Contains(string(raw), `"start_line":36`):
					return seg2, nil
				default:
					return foldedBody, nil
				}
			}},
		},
	}
	// The inherited read can supply its verbatim lines but never stands
	// in for the entire folded range. Inline receipts must remain resolvable.
	out, _ := executeCallsTimedForTurn(t.Context(), cfg, 1, 2, history, []*llm.ToolUse{
		{ID: "c1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/changed.go","start_line":1,"end_line":20}`)},
		{ID: "c2", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/changed.go","start_line":36,"end_line":60}`)},
		{ID: "c3", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/changed.go","start_line":1,"end_line":60}`)},
		{ID: "c4", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/changed.go","start_line":1,"end_line":60}`)},
	}, nil, &reads)
	if !IsDedupReceipt(out[0].ToolResult.Content) || !IsDedupReceipt(out[1].ToolResult.Content) {
		t.Fatalf("non-diff segments did not dedup: c1=%q c2=%q", out[0].ToolResult.Content, out[1].ToolResult.Content)
	}
	if !IsDedupReceipt(out[3].ToolResult.Content) {
		t.Fatal("repeat of collapsed folded read did not reuse the full range")
	}
	for _, p := range out[2:3] {
		content := p.ToolResult.Content
		if IsDedupReceipt(content) || strings.Count(content, dedupReceiptPrefix) != 2 || !strings.Contains(content, "[Same as diff: head lines 21-35]") {
			t.Fatalf("lost folded range or visible segment receipts: %q", content)
		}
	}
	first, prior := dedupSingleSectionWithFold("read_file", "pkg/changed.go", false, foldedBody, nil, true)
	again, _ := dedupSingleSectionWithFold("read_file", "pkg/changed.go", false, foldedBody, prior, true)
	if first != foldedBody || !IsDedupReceipt(again) {
		t.Fatal("identical same-run folded reads must still deduplicate")
	}
}

func TestDedupCompactedBatchSalvagesLeadingSections(t *testing.T) {
	sec1 := makeBodyRead("pkg/first.go", 1, 25, 25)
	compacted := "=== [1/2] ===\n" + sec1 + "=== [2/2] ===\npkg/second.go (lines 1-50 of 50)\n…tail" + compactedSuffix
	history := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{
			ID: "b1", Name: "read_files", Args: json.RawMessage(`{"files":[{"path":"pkg/first.go"},{"path":"pkg/second.go"}]}`),
		}}}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "b1", Content: compacted}}}},
	}
	sub := makeBodyRead("pkg/first.go", 5, 20, 25)
	cfg := RunConfig{ToolOutputCap: 20000, Tools: []Tool{stubTool{name: "read_file", out: sub}}}
	res := executeCalls(t.Context(), cfg, history, []*llm.ToolUse{
		{ID: "c1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/first.go","start_line":5,"end_line":20}`)},
	})
	if !IsDedupReceipt(res[0].ToolResult.Content) {
		t.Fatalf("expected leading section of compacted batch to seed dedup, got %q", res[0].ToolResult.Content)
	}
}

func TestDedupExactNonReadToolsAndOutline(t *testing.T) {
	grepBody := "Found 20 matches in 1 files (showing 20, offset 0)\n" + strings.Repeat("a.go:10:func Foo() error { return nil }\n", 20)
	outlineBody := "a.go [outline] (lines 1-200 of 200)\n" + strings.Repeat("   10  func HandlerExample(ctx context.Context) error\n", 12)
	changedGrep := grepBody + "a.go:99:new match\n"
	readResultPage := `{"body":"` + strings.Repeat("z", 500) + `","next_offset":null}`

	callCount := 0
	cfg := RunConfig{
		ToolOutputCap: 20000,
		Tools: []Tool{
			funcTool{name: "grep", fn: func(context.Context, json.RawMessage) (string, error) {
				callCount++
				if callCount == 3 {
					return changedGrep, nil
				}
				return grepBody, nil
			}},
			stubTool{name: "read_file", out: outlineBody},
			stubTool{name: "read_result", out: readResultPage},
		},
	}
	res := executeCalls(t.Context(), cfg, nil, []*llm.ToolUse{
		{ID: "g1", Name: "grep", Args: json.RawMessage(`{"pattern":"Foo","glob":"*.go"}`)},
		{ID: "g2", Name: "grep", Args: json.RawMessage(`{"glob": "*.go", "pattern": "Foo"}`)}, // reordered canonical args -> dedup
		{ID: "g3", Name: "grep", Args: json.RawMessage(`{"pattern":"Foo","glob":"*.go"}`)},    // changed output -> NOT deduped
		{ID: "o1", Name: "read_file", Args: json.RawMessage(`{"path":"a.go","outline":true}`)},
		{ID: "o2", Name: "read_file", Args: json.RawMessage(`{"outline":true,"path":"a.go"}`)},
		{ID: "r1", Name: "read_result", Args: json.RawMessage(`{"id":"ABC","offset":0}`)},
		{ID: "r2", Name: "read_result", Args: json.RawMessage(`{"id":"ABC","offset":0}`)}, // read_result stays exempt
	})
	if res[0].ToolResult.Content != grepBody {
		t.Fatalf("first grep modified")
	}
	if !IsDedupReceipt(res[1].ToolResult.Content) || !strings.Contains(res[1].ToolResult.Content, "identical grep result") {
		t.Fatalf("identical grep not deduped: %q", res[1].ToolResult.Content)
	}
	if res[2].ToolResult.Content != changedGrep {
		t.Fatalf("changed grep suppressed: %q", res[2].ToolResult.Content)
	}
	if res[3].ToolResult.Content != outlineBody || !IsDedupReceipt(res[4].ToolResult.Content) {
		t.Fatalf("outline not deduped: o1=%q o2=%q", res[3].ToolResult.Content, res[4].ToolResult.Content)
	}
	if res[5].ToolResult.Content != readResultPage || res[6].ToolResult.Content != readResultPage {
		t.Fatalf("read_result must remain exempt from exact dedup")
	}
}

func TestDedupBreakShadowingAndPartialOverlapCollapsing(t *testing.T) {
	full := makeBodyRead("pkg/big.go", 1, 100, 150)
	tail := makeBodyRead("pkg/big.go", 90, 130, 150)
	middle := makeBodyRead("pkg/big.go", 10, 95, 150)
	overlap := makeBodyRead("pkg/big.go", 50, 120, 150)

	// 1. Consistent narrower tail (90-130) must NOT shadow older covering full read (1-100) for middle (10-95).
	call := &llm.ToolUse{Name: "read_file", Args: json.RawMessage(`{"path":"pkg/big.go"}`)}
	_, prior := dedupAndRecordCallResult(call, full, nil)
	gotTail, prior := dedupAndRecordCallResult(call, tail, prior) // 90-100 is only 11 lines (<15), stays verbatim
	if gotTail != tail {
		t.Fatalf("11-line overlap below threshold was collapsed: %q", gotTail)
	}
	gotMid, _ := dedupAndRecordCallResult(call, middle, prior)
	if !IsDedupReceipt(gotMid) {
		t.Fatalf("consistent narrower window shadowed older covering read: %q", gotMid)
	}

	// 2. Partial overlap >=15 lines and >=400 bytes collapses unchanged lines inline while emitting new lines verbatim.
	part1 := makeBodyRead("pkg/p.go", 1, 60, 120)
	part2 := makeBodyRead("pkg/p.go", 30, 90, 120)
	pCall := &llm.ToolUse{Name: "read_file", Args: json.RawMessage(`{"path":"pkg/p.go"}`)}
	_, pPrior := dedupAndRecordCallResult(pCall, part1, nil)
	gotPart2, pPrior := dedupAndRecordCallResult(pCall, part2, pPrior)
	wantMarker := "[Unchanged in context: pkg/p.go lines 30-60 (of 120) already shown above]\n"
	if !strings.Contains(gotPart2, wantMarker) || strings.Contains(gotPart2, "   30  ") || !strings.Contains(gotPart2, "   61  ") || !strings.Contains(gotPart2, "   90  ") {
		t.Fatalf("expected inline collapse of 30-60 with 61-90 verbatim, got:\n%s", gotPart2)
	}
	// Newly emitted lines 61-90 are indexed and dedup cleanly on a follow-up read.
	part3 := makeBodyRead("pkg/p.go", 61, 90, 120)
	gotPart3, _ := dedupAndRecordCallResult(pCall, part3, pPrior)
	if !IsDedupReceipt(gotPart3) {
		t.Fatalf("verbatim tail of partially collapsed read was not indexed: %q", gotPart3)
	}

	// 3. Union coverage across two prior windows (1-60 and 61-90) collapses entire 50-120 overlap (50-90) cleanly.
	_ = overlap
	unionReq := makeBodyRead("pkg/p.go", 40, 100, 120)
	gotUnion, _ := dedupAndRecordCallResult(pCall, unionReq, pPrior)
	if !strings.Contains(gotUnion, "[Unchanged in context: pkg/p.go lines 40-90 (of 120) already shown above]\n") || !strings.Contains(gotUnion, "   91  ") {
		t.Fatalf("expected union collapse of 40-90, got:\n%s", gotUnion)
	}
}

func TestResolveHeadReadReceiptsHandlesGap4NarrowerOverlapAndUnionInline(t *testing.T) {
	// 1. Gap-4 whole-read receipt with a consistent narrower overlap appended after the covering read.
	full := makeBodyRead("pkg/big.go", 1, 100, 150)
	narrow := makeBodyRead("pkg/big.go", 90, 130, 150)
	c1 := &llm.ToolUse{ID: "c1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/big.go","start_line":1,"end_line":100}`)}
	c2 := &llm.ToolUse{ID: "c2", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/big.go","start_line":90,"end_line":130}`)}
	history := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: c1}, {Kind: llm.PartToolUse, ToolUse: c2}}},
		{Role: "user", Parts: []llm.Part{toolResultPart(*c1, full, false), toolResultPart(*c2, narrow, false)}},
	}
	w1, _ := extractReadWindow("read_file", "pkg/big.go", false, full)
	receipt := w1.receipt(10, 95)
	got := ResolveHeadReadReceipts(history, &llm.ToolUse{Name: "read_file", Args: json.RawMessage(`{"path":"pkg/big.go","start_line":10,"end_line":95}`)}, receipt)
	if len(got) != 1 || got[0].First != 10 || got[0].Last != 95 || got[0].Output != full {
		t.Fatalf("Gap-4 receipt failed to resolve past consistent narrower overlap: %+v", got)
	}

	// 2. Union-collapsed inline dedup marker spanning two prior windows (1-60 and 61-90).
	part1 := makeBodyRead("pkg/p.go", 1, 60, 120)
	part2 := makeBodyRead("pkg/p.go", 61, 90, 120)
	p1 := &llm.ToolUse{ID: "p1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/p.go","start_line":1,"end_line":60}`)}
	p2 := &llm.ToolUse{ID: "p2", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/p.go","start_line":61,"end_line":90}`)}
	unionHistory := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: p1}, {Kind: llm.PartToolUse, ToolUse: p2}}},
		{Role: "user", Parts: []llm.Part{toolResultPart(*p1, part1, false), toolResultPart(*p2, part2, false)}},
	}
	inlineOut := "pkg/p.go (lines 40-100 of 120)\n[Unchanged in context: pkg/p.go lines 40-90 (of 120) already shown above]\n" +
		makeBodyRead("pkg/p.go", 91, 100, 120)[len("pkg/p.go (lines 91-100 of 120)\n"):]
	unionGot := ResolveHeadReadReceipts(unionHistory, &llm.ToolUse{Name: "read_file", Args: json.RawMessage(`{"path":"pkg/p.go","start_line":40,"end_line":100}`)}, inlineOut)
	if len(unionGot) != 2 || unionGot[0].First != 40 || unionGot[0].Last != 60 || unionGot[1].First != 61 || unionGot[1].Last != 90 {
		t.Fatalf("union inline dedup failed to resolve both backing windows: %+v", unionGot)
	}
}
