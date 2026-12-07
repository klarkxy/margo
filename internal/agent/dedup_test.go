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

	// 1. Same-turn parallel read_file calls: call 0 (1..50) keeps full body, call 1 (15..35) deduplicates.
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

	// 2. History has read_files([foo.go (head), bar.go (base)]).
	// Subsequent turn calls read_file(foo.go sub), read_base_file(bar.go sub), and read_files([foo.go sub, baz.go]).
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

func TestExecuteCallsBoundsParallelToolConcurrency(t *testing.T) {
	var inFlight atomic.Int32
	var peak atomic.Int32

	cfg := RunConfig{
		ToolOutputCap: 20000,
		Tools: []Tool{
			funcTool{name: "slow_read", fn: func(_ context.Context, _ json.RawMessage) (string, error) {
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
			}},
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

	// Mismatched total line count must also not deduplicate.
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

	// Hard-truncated output must never shadow subsequent reads.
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
	// A section truncated by fitBudget ends with "\n[output truncated]\n" while
	// later sections stay intact. It must not shadow subsequent reads.
	truncSec := makeBodyRead("pkg/a.go", 1, 50, 50)[:500] + "\n[output truncated]\n"
	// A numbered source line whose content is literally "=== [2/2] ===" starts
	// with line numbers + two spaces and must not break section splitting.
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
	bSub := makeBodyRead("pkg/b.go", 1, 15, 20)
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
