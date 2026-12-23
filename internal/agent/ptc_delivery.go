package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/ptc"
	"github.com/klarkxy/margo/internal/ptcworker"
	"github.com/klarkxy/margo/internal/structured"
)

const (
	ptcReadLimit  = 1 << 20
	ptcEmitLimit  = 1 << 20
	ptcRoundLimit = 8 << 20
)

// A registered worker must return snapshots, never pre-rendered tool text.
type ptcExecutor interface {
	Tool
	ExecutePTC(context.Context, json.RawMessage, ptcworker.Host) (ptc.Result, error)
}

// Reads share a round budget. A failed render must not consume bytes reserved for emits.
type ptcBudget struct {
	mu        sync.Mutex
	remaining int
	overrun   bool
	// Keep one failed request so repeated retries cannot grow the cache.
	rejected *rejectedRead
}

type rejectedRead struct {
	name, args string
	limit      int
}

var errRoundExhausted = fmt.Errorf("%w: PTC round budget exhausted", ptcworker.ErrBudget)

func (cfg RunConfig) executePTC(ctx context.Context, call *llm.ToolUse, index int, budget *ptcBudget) (part llm.Part) {
	defer func() {
		if recover() != nil {
			part = toolResultPart(*call, "PTC execution failed", true)
		}
	}()
	executor, ok := findTool(cfg.Tools, call.Name).(ptcExecutor)
	if !ok {
		return toolResultPart(*call, "PTC unavailable or invalid arguments", true)
	}
	args, err := structured.NormalizeToolArgs(call.Args, executor.Schema())
	if err != nil {
		return toolResultPart(*call, "PTC unavailable or invalid arguments", true)
	}
	budget.mu.Lock()
	exhausted := budget.remaining <= 0
	budget.mu.Unlock()
	if exhausted {
		return toolResultPart(*call, "PTC round budget exceeded", true)
	}
	d := cfg.NewPTCDelivery()
	d.budget = budget
	d.index = index
	// Only a delivered result may publish this call's writes to later calls.
	if tx, ok := executor.(interface{ FinishPTCCall(bool) }); ok {
		defer func() { tx.FinishPTCCall(part.ToolResult != nil && !part.ToolResult.IsError) }()
	}
	result, err := executor.ExecutePTC(ctx, args, d.Host())
	return d.Finish(ctx, call.ID, result, err)
}

// PTCDelivery belongs to one synchronous worker invocation. Only snapshots
// returned by its own host can supply provenance for an explicit emit.
type PTCDelivery struct {
	cfg                          RunConfig
	sources                      map[string][]ReadWindow
	budget                       *ptcBudget
	index                        int
	reads, incomplete, truncated int
	finished                     bool
}

func (cfg RunConfig) NewPTCDelivery() *PTCDelivery {
	return &PTCDelivery{cfg: cfg, budget: &ptcBudget{remaining: ptcRoundLimit}, sources: make(map[string][]ReadWindow)}
}

func (d *PTCDelivery) Host() ptcworker.Host {
	host := d.cfg.PTCHost()
	host.Call = func(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
		d.budget.mu.Lock()
		if d.finished || d.budget.remaining <= 0 {
			d.incomplete++
			d.budget.mu.Unlock()
			return nil, errRoundExhausted
		}
		if d.budget.overrun {
			d.incomplete++
			d.budget.mu.Unlock()
			return nil, errReadOverrun
		}
		limit := min(ptcReadLimit, d.budget.remaining)
		if prev := d.budget.rejected; prev != nil && prev.limit == limit && prev.name == name && prev.args == string(args) {
			d.incomplete++
			d.budget.mu.Unlock()
			return nil, ErrReadBudget
		}
		d.budget.mu.Unlock()
		// Read concurrently, then charge against the balance left by completed siblings.
		data, err := d.cfg.ptcHost(func() int { return limit }).Call(ctx, name, args)
		d.budget.mu.Lock()
		defer d.budget.mu.Unlock()
		if d.finished {
			return nil, errRoundExhausted
		}
		if d.budget.overrun {
			d.incomplete++
			return nil, errReadOverrun
		}
		if errors.Is(err, errReadOverrun) || len(data) > limit {
			d.budget.overrun = true
			d.incomplete++
			return nil, errReadOverrun
		}
		if errors.Is(err, ErrReadBudget) {
			d.budget.rejected = &rejectedRead{name: name, args: string(args), limit: limit}
		}
		if err != nil {
			d.incomplete++
			return nil, err
		}
		if !ptcText(data) {
			d.incomplete++
			return nil, errors.New("PTC read unavailable")
		}
		if len(data) > d.budget.remaining {
			d.incomplete++
			return nil, errRoundExhausted
		}
		d.budget.remaining -= len(data)
		d.observe(name, data)
		return data, nil
	}
	return host
}

// Skip escaped backslashes so source containing a literal \u0000 remains readable.
func ptcText(raw []byte) bool {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' {
			if bytes.HasPrefix(raw[i:], []byte(`\u0000`)) {
				return false
			}
			i++
		}
	}
	return true
}

type ptcBlock struct {
	OK                        bool
	Version, Path, Kind, Text string
	First                     int  `json:"start_line"`
	Last                      int  `json:"end_line"`
	Clipped                   bool `json:"text_clipped"`
}

func (d *PTCDelivery) observe(name string, data json.RawMessage) {
	var page struct {
		Items     []json.RawMessage
		Truncated bool
	}
	if json.Unmarshal(data, &page) != nil {
		d.incomplete++
		return
	}
	if page.Truncated {
		d.truncated++
	}
	if name != "read_file" && name != "read_files" && name != "read_base_file" {
		d.reads++
		return
	}
	var windows []ReadWindow
	pos := 0
	for _, raw := range page.Items {
		var b ptcBlock
		if json.Unmarshal(raw, &b) != nil || !b.OK {
			d.incomplete++
			continue
		}
		d.reads++
		start := bytes.Index(data[pos:], raw) + pos
		pos = start + len(raw)
		if name == "read_base_file" || b.Version != "head" || b.Kind != "source" || b.Clipped || b.Path == "" || b.First < 1 || b.Last-b.First != strings.Count(b.Text, "\n") {
			continue
		}
		// Use encoded byte offsets, including escapes. A page seam inside a
		// multibyte line or JSON escape must not complete that line early.
		const key = `"text":"`
		at := bytes.Index(raw, []byte(key))
		if at < 0 {
			continue
		}
		offset := start + at + len(key)
		bounds := []int{offset}
		for line := range strings.SplitSeq(b.Text, "\n") {
			encoded, _ := json.Marshal(line)
			offset += len(encoded) // Two quotes cost the same as the escaped LF or final quote and comma.
			bounds = append(bounds, offset)
		}
		windows = append(windows, ReadWindow{Path: b.Path, First: b.First, Bounds: bounds})
	}
	if len(windows) > 0 {
		d.sources[string(data)] = windows
	}
}

// Finish accepts only a worker result, never the script, store or debug log.
func (d *PTCDelivery) Finish(ctx context.Context, id string, result ptc.Result, runErr error) llm.Part {
	d.budget.mu.Lock()
	call := llm.ToolUse{Name: "run_code", ID: id}
	coverage := fmt.Sprintf("[host reads=%d incomplete=%d truncated=%d partial=%t]", d.reads, d.incomplete, d.truncated, result.Partial || d.incomplete > 0 || d.truncated > 0 || runErr != nil)
	if d.budget.overrun {
		coverage += " [read backend exceeded its output limit]"
	}
	fail := func(reason string) llm.Part {
		d.budget.mu.Unlock()
		return toolResultPart(call, coverage+" "+reason, true)
	}
	if d.finished {
		return fail("PTC result already delivered")
	}
	d.finished = true
	if runErr != nil || ctx.Err() != nil {
		if errors.Is(runErr, ErrPTCQuota) {
			return fail("PTC storage quota exceeded. No writes from this call were accepted. Continue with native tools or emit without storing.")
		}
		if errors.Is(runErr, ptcworker.ErrNoEmit) {
			return fail("PTC requires an explicit emit(value). Retry with emit or use native tools.")
		}
		if errors.Is(runErr, ptcworker.ErrBusy) || errors.Is(runErr, ptcworker.ErrBudget) {
			return fail("run_code capacity or budget exhausted. Continue with native tools.")
		}
		if runErr != nil {
			if worker, ok := findTool(d.cfg.Tools, "run_code").(interface{ Reason() string }); ok && worker.Reason() != "" {
				return fail("run_code unavailable: " + worker.Reason() + ". Continue with native tools.")
			}
			if result.Missing {
				return fail(PTCRequery)
			}
		}
		return fail("PTC execution failed. Continue with native tools or narrow the query.")
	}
	if len(result.Emits) == 0 {
		return fail("PTC requires an explicit emit")
	}
	var out strings.Builder
	out.WriteString(coverage + " Use native read_file for unverified evidence.\n")
	if result.Missing {
		out.WriteString(PTCRequery + "\n")
	}
	var windows []ReadWindow
	limit := min(ptcEmitLimit, d.budget.remaining)
	for _, raw := range result.Emits {
		if len(raw) >= limit-out.Len() {
			return fail("PTC output budget exceeded")
		}
		if !ptcText(raw) {
			return fail("invalid or binary PTC output omitted")
		}
		for _, w := range d.sources[string(raw)] {
			bounds := make([]int, len(w.Bounds))
			for i, n := range w.Bounds {
				bounds[i] = out.Len() + n
			}
			w.Bounds = bounds
			windows = append(windows, w)
		}
		out.Write(raw)
		out.WriteByte('\n')
	}
	d.budget.remaining -= out.Len()
	d.budget.mu.Unlock()
	text := out.String()
	part := modelOutputWithWindows(ctx, d.cfg, &call, text, windows)
	if len(windows) > 0 && d.cfg.OnReadPage != nil && !part.ToolResult.IsError && part.ToolResult.Content == text {
		if store, ok := findTool(d.cfg.Tools, "read_result").(*OutputStore); ok && store.Head != "" {
			page := ReadPage{ID: rand.Text(), Head: store.Head, End: len(text), Windows: windows}
			d.cfg.OnReadPage(page)
			if d.cfg.onInlineRead != nil {
				d.cfg.onInlineRead(d.index, id, text, page)
			}
		}
	}
	return part
}
