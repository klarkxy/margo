package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/ptc"
	"github.com/klarkxy/margo/internal/ptcworker"
)

type deliveryRead struct{ stubTool }

func (r deliveryRead) ReadJSON(context.Context, json.RawMessage, int) (json.RawMessage, error) {
	return json.RawMessage(r.out), nil
}

type deliveryWorker struct{ stubTool }

func (w deliveryWorker) ExecutePTC(ctx context.Context, args json.RawMessage, h ptcworker.Host) (ptc.Result, error) {
	var req ptc.Request
	if err := json.Unmarshal(args, &req); err != nil {
		return ptc.Result{}, err
	}
	if req.Code == "panic" {
		panic("private stack")
	}
	if req.Code == "error" {
		return ptc.Result{}, errors.New("private stack")
	}
	result, err := ptc.Run(req, func(name string, a json.RawMessage) (json.RawMessage, error) { return h.Call(ctx, name, a) })
	if err != nil {
		return ptc.Result{}, err
	}
	return result, nil
}

func TestPTCHistory(t *testing.T) {
	cfg := runCfg()
	cfg.Tools = []Tool{deliveryWorker{stubTool{"run_code", "private bypass"}}, deliveryRead{stubTool{"grep", `{"items":["private child"],"truncated":true}`}}}
	for _, script := range []string{`store("x","private store");emit(grep({}).items.length)`, "error", "panic"} {
		args, _ := json.Marshal(ptc.Request{Code: script})
		stream := &fakeStreamer{responses: [][]llm.Event{toolEvents("run_code", string(args)), textEvents("done", "stop")}}
		var cp TurnCheckpoint
		cfg.OnCheckpoint = func(c TurnCheckpoint) { cp = c }
		res, err := Run(t.Context(), stream, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
		if err != nil {
			t.Fatal(err)
		}
		for _, messages := range [][]llm.Message{res.Messages, cp.Messages, stream.requests[1].Messages} {
			data, err := json.Marshal(messages)
			if err != nil || strings.Contains(string(data), "private") || strings.Contains(string(data), `"code"`) {
				t.Fatalf("leaked history %s %v", data, err)
			}
		}
		got := res.Messages[2].Parts[0].ToolResult
		if script == "error" || script == "panic" {
			if !got.IsError {
				t.Fatal(got)
			}
			continue
		}
		if got.IsError || !strings.Contains(got.Content, "reads=1 incomplete=0 truncated=1") || !strings.HasSuffix(got.Content, "\n1\n") {
			t.Fatal(got)
		}
	}
}

func TestPTCOutputLimits(t *testing.T) {
	store := &OutputStore{Dir: t.TempDir(), Head: "head"}
	defer store.Close()
	cfg := RunConfig{Tools: []Tool{store}, ToolOutputCap: 256}
	literal := cfg.NewPTCDelivery().Finish(t.Context(), "literal", ptc.Result{Emits: []json.RawMessage{json.RawMessage(`"\\u0000"`)}}, nil).ToolResult
	if literal.IsError || !strings.Contains(literal.Content, "reads=0 ") || len(store.Sources()) != 0 {
		t.Fatal(literal)
	}
	large, _ := json.Marshal(strings.Repeat("界", 180000))
	for _, emits := range [][]json.RawMessage{nil, {large, large}, {json.RawMessage(`"a\u0000b"`)}, {{'"', 0xff, '"'}}, {json.RawMessage(`{`)}} {
		got := cfg.NewPTCDelivery().Finish(t.Context(), "id", ptc.Result{Emits: emits}, nil).ToolResult
		if !got.IsError || len(store.Sources()) != 0 {
			t.Fatal(got)
		}
	}
	payload := ptc.Result{Emits: []json.RawMessage{large}}
	for _, tools := range [][]Tool{nil, {&OutputStore{}}, {store}} {
		cfg.Tools = tools
		got := cfg.NewPTCDelivery().Finish(t.Context(), "id", payload, nil).ToolResult
		if got.IsError || !utf8.ValidString(got.Content) || len(got.Content) > 256 || !strings.Contains(got.Content, "[compacted]") {
			t.Fatal(got)
		}
		if len(tools) == 0 && strings.Contains(got.Content, "read_result id=") {
			t.Fatal(got)
		}
		if len(tools) > 0 && tools[0] != store && !strings.Contains(got.Content, "save failed") {
			t.Fatal(got)
		}
	}
	if len(store.Sources()) != 1 {
		t.Fatal(store.Sources())
	}
	for id := range store.Sources() {
		store.Close()
		if _, err := store.Call(t.Context(), json.RawMessage(`{"id":"`+id+`"}`)); err == nil {
			t.Fatal("expired page")
		}
	}
}

func TestPTCRoundBudget(t *testing.T) {
	cfg := RunConfig{Tools: []Tool{deliveryWorker{stubTool{name: "run_code"}}, deliveryRead{stubTool{"grep", `{"items":["` + strings.Repeat("a", ptcReadLimit-30) + `"]}`}}}}
	calls := make([]*llm.ToolUse, 9)
	for i := range calls {
		calls[i] = &llm.ToolUse{Name: "run_code", Args: json.RawMessage(`{"code":"grep({});emit(1)"}`)}
	}
	results := executeCalls(t.Context(), cfg, nil, calls)
	if results[0].ToolResult.IsError || !strings.Contains(results[0].ToolResult.Content, "reads=1 ") || strings.Contains(results[8].ToolResult.Content, "reads=1 ") {
		t.Fatalf("first %+v last %+v", results[0].ToolResult, results[8].ToolResult)
	}
}

func TestPTCSourceScope(t *testing.T) {
	const page = `{"items":[{"ok":true,"path":"x","version":"head","kind":"source","start_line":4,"end_line":5,"text":"界\n\\x","truncated":false},{"ok":false}],"truncated":false}`
	for _, s := range []string{page, strings.Replace(page, "head", "base", 1), strings.Replace(page, "source", "outline", 1), strings.Replace(page, `"truncated":false`, `"text_clipped":true`, 1)} {
		var pages []ReadPage
		cfg := RunConfig{Tools: []Tool{deliveryRead{stubTool{"read_files", s}}, &OutputStore{Head: "h"}}, OnReadPage: func(p ReadPage) { pages = append(pages, p) }}
		run := cfg.NewPTCDelivery()
		data, err := run.Host().Call(t.Context(), "read_files", json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		got := run.Finish(t.Context(), "id", ptc.Result{Emits: []json.RawMessage{json.RawMessage(`0`), data}}, nil).ToolResult
		if !strings.Contains(got.Content, "reads=1 incomplete=1") {
			t.Fatal(got)
		}
		if s != page {
			if len(pages) != 0 {
				t.Fatal(pages)
			}
			continue
		}
		if len(pages) != 1 || pages[0].Head != "h" || len(pages[0].Windows) != 1 {
			t.Fatal(pages)
		}
		w := pages[0].Windows[0]
		if w.First != 4 || got.Content[w.Bounds[0]:w.Bounds[1]] != `界\n` || got.Content[w.Bounds[1]:w.Bounds[2]] != `\\x",` {
			t.Fatal(w)
		}
	}
}

func TestPTCSerializedLimit(t *testing.T) {
	cfg := RunConfig{}
	finish := func(raw ...json.RawMessage) *llm.ToolResult {
		return cfg.NewPTCDelivery().Finish(t.Context(), "id", ptc.Result{Emits: raw}, nil).ToolResult
	}
	zero := json.RawMessage(`0`)
	overhead := len(finish(zero).Content) - 1
	for _, delta := range []int{0, 1} {
		payload, _ := json.Marshal(strings.Repeat("x", ptcEmitLimit-overhead-2+delta))
		if got := finish(payload); got.IsError != (delta > 0) {
			t.Errorf("serialized size %d error=%v", ptcEmitLimit+delta, got.IsError)
		}
	}
	many := make([]json.RawMessage, 600000)
	for i := range many {
		many[i] = zero
	}
	if !finish(many...).IsError {
		t.Error("emit separators bypassed limit")
	}
}

type budgetPager struct {
	stubTool
	limits   []int
	oversize bool
}

func (p *budgetPager) ReadJSON(_ context.Context, _ json.RawMessage, limit int) (json.RawMessage, error) {
	p.limits = append(p.limits, limit)
	const prefix = `{"truncated":true,"next_offset":1,"items":["`
	const suffix = `"]}`
	if limit <= len(prefix)+len(suffix) {
		return nil, ErrReadBudget
	}
	n := limit - len(prefix) - len(suffix)
	if len(p.limits) == 8 {
		n = 128 - len(prefix) - len(suffix)
	}
	if len(p.limits) == 9 {
		n -= 8
	}
	if p.oversize {
		n++
	}
	return json.RawMessage(prefix + strings.Repeat("x", n) + suffix), nil
}
func TestPTCRemainingReadBudget(t *testing.T) {
	pager := &budgetPager{stubTool: stubTool{name: "grep"}}
	run := RunConfig{Tools: []Tool{pager}}.NewPTCDelivery()
	call := run.Host().Call
	for i := 0; i < 9; i++ {
		data, err := call(t.Context(), "grep", json.RawMessage(`{}`))
		if err != nil {
			t.Fatalf("read %d cap %d: %v", i+1, pager.limits[i], err)
		}
		if i == 8 && (pager.limits[i] != ptcReadLimit-128 || len(data) != ptcReadLimit-136 || !strings.Contains(string(data), `"next_offset":1`)) {
			t.Fatalf("limits %v, page %d", pager.limits, len(data))
		}
	}
	for range 3 {
		if _, err := call(t.Context(), "grep", json.RawMessage(`{}`)); !errors.Is(err, ErrReadBudget) {
			t.Fatalf("expected exhausted budget, got %v", err)
		}
	}
	if len(pager.limits) != 10 || pager.limits[9] != 8 {
		t.Fatalf("unexpected renders %v", pager.limits)
	}
	bad := &budgetPager{stubTool: stubTool{name: "grep"}, oversize: true}
	failed := RunConfig{Tools: []Tool{bad}}.NewPTCDelivery()
	host := failed.Host()
	for range 2 {
		if data, err := host.Call(t.Context(), "grep", json.RawMessage(`{}`)); !errors.Is(err, errReadOverrun) || data != nil {
			t.Fatal("accepted oversized response")
		}
	}
	out := failed.Finish(t.Context(), "id", ptc.Result{Emits: []json.RawMessage{json.RawMessage("0")}}, nil).ToolResult
	if out.IsError || !strings.Contains(out.Content, "read backend exceeded its output limit") {
		t.Fatal(out)
	}
	if len(bad.limits) != 1 {
		t.Fatal("repeated oversized render")
	}
}

type manifestReader struct {
	stubTool
	limits []int
}

func (r *manifestReader) ReadJSON(_ context.Context, args json.RawMessage, limit int) (json.RawMessage, error) {
	r.limits = append(r.limits, limit)
	var req struct{ Files []struct{ Path string } }
	if err := json.Unmarshal(args, &req); err != nil {
		return nil, err
	}
	if len(req.Files)*128 > limit {
		return nil, ErrReadBudget
	}
	return json.RawMessage(`{"items":[{"ok":true,"path":"x.go","text":"guard"}],"truncated":false}`), nil
}
func TestPTCNarrowAfterWideRead(t *testing.T) {
	reader := &manifestReader{stubTool: stubTool{name: "read_files"}}
	run := RunConfig{Tools: []Tool{reader}}.NewPTCDelivery()
	run.budget.remaining = 224
	call := run.Host().Call
	wide := json.RawMessage(`{"files":[{"path":"x.go"},{"path":"y.go"}]}`)
	narrow := json.RawMessage(`{"files":[{"path":"x.go"}]}`)
	for range 2 {
		if data, err := call(t.Context(), "read_files", wide); !errors.Is(err, ErrReadBudget) || data != nil {
			t.Fatal(err)
		}
	}
	if len(reader.limits) != 1 || run.budget.remaining != 224 {
		t.Fatal(reader.limits, run.budget.remaining)
	}
	data, err := call(t.Context(), "read_files", narrow)
	if err != nil || !strings.Contains(string(data), "guard") || len(reader.limits) != 2 || reader.limits[1] != 224 || run.budget.remaining != 224-len(data) {
		t.Fatalf("narrow page %s err %v limits %v remaining %d", data, err, reader.limits, run.budget.remaining)
	}
	run.budget.remaining = 0
	if data, err := call(t.Context(), "read_files", narrow); !errors.Is(err, errRoundExhausted) || data != nil || len(reader.limits) != 2 {
		t.Fatal("read after exhaustion")
	}
}

type concurrentPTCRead struct {
	stubTool
	started chan struct{}
	release chan struct{}
}

func (p concurrentPTCRead) ReadJSON(ctx context.Context, _ json.RawMessage, _ int) (json.RawMessage, error) {
	p.started <- struct{}{}
	select {
	case <-p.release:
		return []byte(`{"items":[]}`), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func TestPTCConcurrentDeliveryBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := concurrentPTCRead{stubTool{name: "grep"}, make(chan struct{}, 2), make(chan struct{})}
		d := RunConfig{Tools: []Tool{p}}.NewPTCDelivery()
		d.budget.remaining = len(`{"items":[]}`)
		h := d.Host()
		done := make(chan error, 2)
		for range 2 {
			go func() { _, err := h.Call(t.Context(), "grep", []byte(`{}`)); done <- err }()
		}
		synctest.Wait()
		close(p.release)
		if len(p.started) != 2 {
			t.Errorf("only %d concurrent reads", len(p.started))
		}
		a, b := <-done, <-done
		if a != nil {
			a, b = b, a
		}
		if a != nil || !errors.Is(b, ptcworker.ErrBudget) || d.budget.remaining != 0 || d.reads != 1 {
			t.Fatalf("%v %v balance=%d reads=%d", a, b, d.budget.remaining, d.reads)
		}
	})
}

func TestPTCConcurrentReadAccounting(t *testing.T) {
	cfg := RunConfig{Tools: []Tool{deliveryRead{stubTool{"grep", `{"items":[]}`}}}}
	d := cfg.NewPTCDelivery()
	h := d.Host()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := h.Call(t.Context(), "grep", json.RawMessage(`{}`)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	p := d.Finish(t.Context(), "id", ptc.Result{Emits: []json.RawMessage{json.RawMessage(`true`)}}, nil)
	if !strings.Contains(p.ToolResult.Content, "reads=8 ") {
		t.Fatal(p.ToolResult)
	}
}
