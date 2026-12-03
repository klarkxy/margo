package ptc

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
)

// fakeTool is a tool that returns a fixed result.
type fakeTool struct {
	name   string
	schema string
	out    string
	err    error
	delay  time.Duration
	panic  bool

	mu   sync.Mutex
	args []string
}

func (f *fakeTool) Name() string        { return f.name }
func (f *fakeTool) Description() string { return f.name + " fake tool" }
func (f *fakeTool) Schema() json.RawMessage {
	return json.RawMessage(f.schema)
}

func (f *fakeTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	f.mu.Lock()
	f.args = append(f.args, string(args))
	f.mu.Unlock()
	if f.panic {
		panic("fake tool panic")
	}
	if f.delay > 0 {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(f.delay):
		}
	}
	return f.out, f.err
}

func (f *fakeTool) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.args)
}

func (f *fakeTool) lastArgs() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.args) == 0 {
		return ""
	}
	return f.args[len(f.args)-1]
}

const grepSchema = `{"type":"object","required":["pattern"],"properties":{"pattern":{"type":"string"},"glob":{"type":"string"}}}`

// call runs a script through the tool and returns the result text.
func call(t *testing.T, ctx context.Context, tool agent.Tool, code string) string {
	t.Helper()
	args, err := json.Marshal(map[string]any{"code": code})
	if err != nil {
		t.Fatalf("marshal arguments: %v", err)
	}
	out, err := tool.Call(ctx, args)
	if err != nil {
		t.Fatalf("call returned an error: %v", err)
	}
	return out
}

func TestScriptCallsTwoToolsAndEmits(t *testing.T) {
	grep := &fakeTool{name: "grep", schema: grepSchema, out: "a.go:1:hit\nb.go:2:hit"}
	read := &fakeTool{name: "read_file", schema: `{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`, out: "1: package main"}
	tool := New([]agent.Tool{grep, read}, Options{})

	code := `
hits = grep({"pattern": "hit"})
first = hits.split("\n")[0]
body = read_file({"path": "a.go"})
emit(first + " | " + body)
`
	got := call(t, context.Background(), tool, code)
	want := "a.go:1:hit | 1: package main"
	if got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
	if grep.calls() != 1 || read.calls() != 1 {
		t.Fatalf("calls = grep %d, read %d, want 1 and 1", grep.calls(), read.calls())
	}
	if got := grep.lastArgs(); got != `{"pattern":"hit"}` {
		t.Fatalf("grep args = %q", got)
	}
	if got := read.lastArgs(); got != `{"path":"a.go"}` {
		t.Fatalf("read args = %q", got)
	}
}

func TestInnerOutputCap(t *testing.T) {
	long := &fakeTool{name: "grep", schema: grepSchema, out: strings.Repeat("x", 100)}
	tool := New([]agent.Tool{long}, Options{InnerOutputCap: 20})

	got := call(t, context.Background(), tool, `emit(grep({"pattern": "x"}))`)
	want := strings.Repeat("x", 20) + "\n[output truncated to 20 chars]"
	if got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
}

func TestResultCap(t *testing.T) {
	tool := New(nil, Options{ResultCap: 10})
	got := call(t, context.Background(), tool, `emit("abcdefghijklmnop")`)
	want := "abcdefghij" + "\n[output truncated to 10 chars]"
	if got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
}

func TestNothingEmitted(t *testing.T) {
	tool := New(nil, Options{})
	got := call(t, context.Background(), tool, `x = 1`)
	want := "(script emitted nothing; call emit(text) to return text)"
	if got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
}

func TestMaxCallsExceeded(t *testing.T) {
	grep := &fakeTool{name: "grep", schema: grepSchema, out: "hit"}
	tool := New([]agent.Tool{grep}, Options{MaxCalls: 2})

	code := `
a = grep({"pattern": "a"})
b = grep({"pattern": "b"})
c = grep({"pattern": "c"})
emit("never")
`
	got := call(t, context.Background(), tool, code)
	if !strings.Contains(got, "script exceeded 2 tool calls") {
		t.Fatalf("result = %q, want it to report the call limit", got)
	}
	if !strings.HasPrefix(got, "script error: ") {
		t.Fatalf("result = %q, want it to start with the script error prefix", got)
	}
	if grep.calls() != 2 {
		t.Fatalf("calls = %d, want 2", grep.calls())
	}
}

func TestMaxStepsExceeded(t *testing.T) {
	tool := New(nil, Options{MaxSteps: 1000})
	got := call(t, context.Background(), tool, `for i in range(1000000):
    pass
emit("never")`)
	if !strings.Contains(got, "script exceeded 1000 steps") {
		t.Fatalf("result = %q, want it to report the step limit", got)
	}
}

func TestTimeout(t *testing.T) {
	tool := New(nil, Options{Timeout: 50 * time.Millisecond, MaxSteps: 1 << 40})
	got := call(t, context.Background(), tool, `for i in range(100000000):
    pass
emit("never")`)
	if !strings.Contains(got, "script timed out after 50ms") {
		t.Fatalf("result = %q, want it to report the timeout", got)
	}
}

func TestUnknownArgument(t *testing.T) {
	grep := &fakeTool{name: "grep", schema: grepSchema, out: "hit"}
	tool := New([]agent.Tool{grep}, Options{})

	code := `
out = grep({"pattern": "x", "bogus": 1})
emit(out)
`
	got := call(t, context.Background(), tool, code)
	if !strings.HasPrefix(got, "error: ") {
		t.Fatalf("result = %q, want it to start with the error prefix", got)
	}
	if !strings.Contains(got, `unknown argument "bogus"`) {
		t.Fatalf("result = %q, want it to name the unknown argument", got)
	}
	if !strings.Contains(got, "valid arguments: glob, pattern") {
		t.Fatalf("result = %q, want it to list the valid arguments", got)
	}
	if grep.calls() != 0 {
		t.Fatalf("calls = %d, want 0", grep.calls())
	}
}

func TestMissingRequiredArgument(t *testing.T) {
	grep := &fakeTool{name: "grep", schema: grepSchema, out: "hit"}
	tool := New([]agent.Tool{grep}, Options{})

	code := `
out = grep({})
emit(out)
`
	got := call(t, context.Background(), tool, code)
	if !strings.HasPrefix(got, "error: ") {
		t.Fatalf("result = %q, want it to start with the error prefix", got)
	}
	if !strings.Contains(got, `missing required argument "pattern"`) {
		t.Fatalf("result = %q, want it to name the missing argument", got)
	}
	if !strings.Contains(got, "valid arguments: glob, pattern") {
		t.Fatalf("result = %q, want it to list the valid arguments", got)
	}
	if grep.calls() != 0 {
		t.Fatalf("calls = %d, want 0", grep.calls())
	}
}

func TestToolErrorDoesNotStopTheScript(t *testing.T) {
	broken := &fakeTool{name: "grep", schema: grepSchema, err: errFake}
	tool := New([]agent.Tool{broken}, Options{})

	code := `
out = grep({"pattern": "x"})
if out.startswith("error: "):
    emit("recovered: " + out)
else:
    emit("no error")
`
	got := call(t, context.Background(), tool, code)
	if !strings.HasPrefix(got, "recovered: error: ") {
		t.Fatalf("result = %q, want the script to continue after the tool error", got)
	}
}

func TestNoFileSystem(t *testing.T) {
	tool := New(nil, Options{})
	got := call(t, context.Background(), tool, `emit(open("/etc/passwd").read())`)
	if !strings.HasPrefix(got, "script error: ") {
		t.Fatalf("result = %q, want a script error", got)
	}
	if !strings.Contains(got, "open") {
		t.Fatalf("result = %q, want it to mention open", got)
	}
}

func TestNoLoad(t *testing.T) {
	tool := New(nil, Options{})
	got := call(t, context.Background(), tool, `load("other.star", "thing")`)
	if !strings.HasPrefix(got, "script error: ") {
		t.Fatalf("result = %q, want a script error", got)
	}
	if !strings.Contains(got, "load") {
		t.Fatalf("result = %q, want it to mention load", got)
	}
}

func TestNoWhileLoop(t *testing.T) {
	tool := New(nil, Options{})
	got := call(t, context.Background(), tool, `i = 0
while i < 3:
    i = i + 1
emit("done")`)
	if !strings.HasPrefix(got, "script error: ") {
		t.Fatalf("result = %q, want a script error", got)
	}
	if !strings.Contains(got, "while") {
		t.Fatalf("result = %q, want it to mention while", got)
	}
}

func TestPrintGoesToTheResult(t *testing.T) {
	tool := New(nil, Options{})
	got := call(t, context.Background(), tool, `print("printed")
emit("emitted")`)
	want := "printed\nemitted"
	if got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
}

func TestJSONModule(t *testing.T) {
	tool := New(nil, Options{})
	got := call(t, context.Background(), tool, `emit(json.encode({"b": 2, "a": 1}))`)
	if got != `{"a":1,"b":2}` {
		t.Fatalf("result = %q", got)
	}
}

func TestDeterministicResult(t *testing.T) {
	grep := &fakeTool{name: "grep", schema: grepSchema, out: "a.go:1:hit\nb.go:2:hit"}
	code := `
hits = grep({"pattern": "hit"})
lines = []
for line in hits.split("\n"):
    if line:
        lines.append(line)
emit("\n".join(lines))
`
	first := call(t, context.Background(), New([]agent.Tool{grep}, Options{}), code)
	second := call(t, context.Background(), New([]agent.Tool{grep}, Options{}), code)
	if first != second {
		t.Fatalf("results differ:\n%q\n%q", first, second)
	}
	if first != "a.go:1:hit\nb.go:2:hit" {
		t.Fatalf("result = %q", first)
	}
}

// recordingLogger keeps every log record it receives.
type recordingLogger struct {
	mu      sync.Mutex
	records []record
}

type record struct {
	kind  string
	value map[string]any
}

func (l *recordingLogger) Log(kind string, value any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry, _ := value.(map[string]any)
	l.records = append(l.records, record{kind: kind, value: entry})
}

func (l *recordingLogger) ofKind(kind string) []record {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []record
	for _, entry := range l.records {
		if entry.kind == kind {
			out = append(out, entry)
		}
	}
	return out
}

func TestLoggerRecords(t *testing.T) {
	logger := &recordingLogger{}
	ctx := agent.WithLogger(context.Background(), logger)
	grep := &fakeTool{name: "grep", schema: grepSchema, out: "hit"}
	tool := New([]agent.Tool{grep}, Options{})

	code := `
a = grep({"pattern": "a"})
b = grep({"pattern": "b"})
emit(a + b)
`
	call(t, ctx, tool, code)

	calls := logger.ofKind("script_call")
	if len(calls) != 2 {
		t.Fatalf("script_call records = %d, want 2", len(calls))
	}
	if got := calls[0].value["tool"]; got != "grep" {
		t.Fatalf("tool = %v, want grep", got)
	}
	if got := calls[0].value["args"]; got != `{"pattern":"a"}` {
		t.Fatalf("args = %v", got)
	}
	if got := calls[0].value["output_bytes"]; got != 3 {
		t.Fatalf("output_bytes = %v, want 3", got)
	}
	if got := calls[0].value["error"]; got != "" {
		t.Fatalf("error = %v, want an empty string", got)
	}
	if got := calls[0].value["truncated"]; got != false {
		t.Fatalf("truncated = %v, want false", got)
	}

	scripts := logger.ofKind("script")
	if len(scripts) != 1 {
		t.Fatalf("script records = %d, want 1", len(scripts))
	}
	if got := scripts[0].value["code"]; got != code {
		t.Fatalf("code = %v", got)
	}
	if got := scripts[0].value["calls"]; got != 2 {
		t.Fatalf("calls = %v, want 2", got)
	}
	if got := scripts[0].value["result_bytes"]; got != 6 {
		t.Fatalf("result_bytes = %v, want 6", got)
	}
	if got := scripts[0].value["error"]; got != "" {
		t.Fatalf("error = %v, want an empty string", got)
	}
}

func TestLoggerRecordIsBounded(t *testing.T) {
	logger := &recordingLogger{}
	ctx := agent.WithLogger(context.Background(), logger)
	tool := New(nil, Options{})

	code := "emit(" + strings.Repeat("x", 20000) + ")"
	call(t, ctx, tool, code)

	scripts := logger.ofKind("script")
	if len(scripts) != 1 {
		t.Fatalf("script records = %d, want 1", len(scripts))
	}
	if got, _ := scripts[0].value["code"].(string); len(got) != logPayloadCap {
		t.Fatalf("logged code length = %d, want %d", len(got), logPayloadCap)
	}
	if got := scripts[0].value["truncated"]; got != true {
		t.Fatalf("truncated = %v, want true", got)
	}
}

func TestToolNameAndSchema(t *testing.T) {
	tool := New(nil, Options{})
	if tool.Name() != "run_script" {
		t.Fatalf("name = %q, want run_script", tool.Name())
	}
	want := `{"type":"object","required":["code"],"properties":{"code":{"type":"string"},"description":{"type":"string"}}}`
	if got := string(tool.Schema()); got != want {
		t.Fatalf("schema = %s, want %s", got, want)
	}
	if got := string(Schema()); got != want {
		t.Fatalf("Schema() = %s, want %s", got, want)
	}
}

func TestOptionsAreClamped(t *testing.T) {
	opts := Options{MaxCalls: 1000, InnerOutputCap: 100000, ResultCap: 100000, Timeout: time.Hour}.normalized()
	if opts.MaxCalls != limitMaxCalls {
		t.Fatalf("MaxCalls = %d, want %d", opts.MaxCalls, limitMaxCalls)
	}
	if opts.InnerOutputCap != limitInnerOutputCap {
		t.Fatalf("InnerOutputCap = %d, want %d", opts.InnerOutputCap, limitInnerOutputCap)
	}
	if opts.ResultCap != limitResultCap {
		t.Fatalf("ResultCap = %d, want %d", opts.ResultCap, limitResultCap)
	}
	if opts.Timeout != limitTimeout {
		t.Fatalf("Timeout = %s, want %s", opts.Timeout, limitTimeout)
	}
	opts = Options{}.normalized()
	if opts.MaxCalls != defaultMaxCalls || opts.InnerOutputCap != defaultInnerOutputCap ||
		opts.ResultCap != defaultResultCap || opts.Timeout != defaultTimeout || opts.MaxSteps != defaultMaxSteps {
		t.Fatalf("defaults = %+v", opts)
	}
}

func TestCallToolGeneric(t *testing.T) {
	grep := &fakeTool{name: "grep", schema: grepSchema, out: "hit"}
	tool := New([]agent.Tool{grep}, Options{})
	got := call(t, context.Background(), tool, `emit(call_tool("grep", {"pattern": "x"}))`)
	if got != "hit" {
		t.Fatalf("result = %q, want hit", got)
	}
	got = call(t, context.Background(), tool, `emit(call_tool("nope", {}))`)
	if !strings.HasPrefix(got, "error: ") || !strings.Contains(got, "unknown tool") {
		t.Fatalf("result = %q, want an unknown tool error", got)
	}
}

func TestScriptSyntaxError(t *testing.T) {
	tool := New(nil, Options{})
	got := call(t, context.Background(), tool, "emit(\"unterminated\n")
	if !strings.HasPrefix(got, "script error: ") {
		t.Fatalf("result = %q, want a script error", got)
	}
	if !strings.Contains(got, "run_script:") {
		t.Fatalf("result = %q, want it to name the position", got)
	}
}

func TestScriptRuntimeError(t *testing.T) {
	tool := New(nil, Options{})
	got := call(t, context.Background(), tool, "emit(\"before\")\nemit(1 + \"a\")\n")
	if !strings.HasPrefix(got, "script error: ") {
		t.Fatalf("result = %q, want a script error", got)
	}
	if !strings.Contains(got, "unknown binary op") {
		t.Fatalf("result = %q, want it to name the error", got)
	}
	if !strings.Contains(got, "before") {
		t.Fatalf("result = %q, want the text emitted before the failure", got)
	}
}

func TestScriptRuntimeErrorHasBacktrace(t *testing.T) {
	tool := New(nil, Options{})
	got := call(t, context.Background(), tool, "emit(1 + [])\n")
	if !strings.Contains(got, "Traceback (most recent call last):") {
		t.Fatalf("result = %q, want a backtrace", got)
	}
	if !strings.Contains(got, "line 1") {
		t.Fatalf("result = %q, want the backtrace to name the line", got)
	}
}

func TestToolPanicDoesNotStopTheScript(t *testing.T) {
	broken := &fakeTool{name: "grep", schema: grepSchema, panic: true}
	tool := New([]agent.Tool{broken}, Options{})
	code := `
out = grep({"pattern": "x"})
if out.startswith("error: "):
    emit("recovered: " + out)
else:
    emit("no error")
`

	got := call(t, context.Background(), tool, code)
	if !strings.HasPrefix(got, "recovered: error: tool panic: ") {
		t.Fatalf("result = %q, want the script to continue after the panic", got)
	}
}

func TestContextCancellation(t *testing.T) {
	slow := &fakeTool{name: "grep", schema: grepSchema, delay: time.Second}
	tool := New([]agent.Tool{slow}, Options{Timeout: time.Minute, MaxSteps: 1 << 40})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	defer cancel()
	code := `
out = grep({"pattern": "x"})
for i in range(1000000):
    pass
emit(out)
`

	got := call(t, ctx, tool, code)
	if !strings.Contains(got, "context canceled") {
		t.Fatalf("result = %q, want it to report the cancellation", got)
	}
}

func TestSelfReferentialListIsReportedAsAnError(t *testing.T) {
	grep := &fakeTool{name: "grep", schema: grepSchema, out: "hit"}
	tool := New([]agent.Tool{grep}, Options{})

	code := `
items = []
items.append(items)
emit(grep({"pattern": "x", "glob": items}))
`
	got := call(t, context.Background(), tool, code)
	if !strings.HasPrefix(got, "error: ") {
		t.Fatalf("result = %q, want an error result", got)
	}
	if !strings.Contains(got, "cycle") {
		t.Fatalf("result = %q, want it to report the cycle", got)
	}
	if grep.calls() != 0 {
		t.Fatalf("calls = %d, want 0", grep.calls())
	}
}

func TestSelfReferentialDictIsReportedAsAnError(t *testing.T) {
	grep := &fakeTool{name: "grep", schema: grepSchema, out: "hit"}
	tool := New([]agent.Tool{grep}, Options{})

	code := `
args = {}
args["self"] = args
emit(grep({"pattern": "x", "glob": args}))
`
	got := call(t, context.Background(), tool, code)
	if !strings.HasPrefix(got, "error: ") {
		t.Fatalf("result = %q, want an error result", got)
	}
	if !strings.Contains(got, "cycle") {
		t.Fatalf("result = %q, want it to report the cycle", got)
	}
	if grep.calls() != 0 {
		t.Fatalf("calls = %d, want 0", grep.calls())
	}
}

func TestDeeplyNestedListIsReportedAsAnError(t *testing.T) {
	grep := &fakeTool{name: "grep", schema: grepSchema, out: "hit"}
	tool := New([]agent.Tool{grep}, Options{})

	code := `
deep = []
for i in range(100):
    deep = [deep]
emit(grep({"pattern": "x", "glob": deep}))
`
	got := call(t, context.Background(), tool, code)
	if !strings.HasPrefix(got, "error: ") {
		t.Fatalf("result = %q, want an error result", got)
	}
	if !strings.Contains(got, "nests deeper than") {
		t.Fatalf("result = %q, want it to report the nesting depth", got)
	}
	if grep.calls() != 0 {
		t.Fatalf("calls = %d, want 0", grep.calls())
	}
}

func TestResultCapBoundsTheAccumulatedOutput(t *testing.T) {
	tool := New(nil, Options{ResultCap: 100})

	code := `
for i in range(500):
    emit("x" * 1000)
`
	got := call(t, context.Background(), tool, code)
	if len(got) > 200 {
		t.Fatalf("result length = %d, want the result bounded by the cap", len(got))
	}
	if !strings.Contains(got, "truncated") {
		t.Fatalf("result = %q, want it to say it was truncated", got)
	}
}

func TestInnerOutputCapCutsOnALineBoundary(t *testing.T) {
	body := "Found 3 matches in 1 files (showing 3, offset 0)\n" +
		"a.go:1:hit\nb.go:2:hit\nc.go:3:hit\n" +
		"Showing matches 1-3 of 9. Use offset=3 to continue.\n"
	long := &fakeTool{name: "grep", schema: grepSchema, out: body}
	tool := New([]agent.Tool{long}, Options{InnerOutputCap: 60})

	got := call(t, context.Background(), tool, `emit(grep({"pattern": "x"}))`)
	kept, _, found := strings.Cut(got, "\n[output truncated")
	if !found {
		t.Fatalf("result = %q, want a truncation note", got)
	}
	if !strings.HasPrefix(body, kept) {
		t.Fatalf("kept text = %q, want a prefix of the tool output", kept)
	}
	if strings.Contains(kept, "b.go:2:hit") {
		t.Fatalf("kept text = %q, want the cut on a line boundary", kept)
	}
	if strings.Contains(got, "Use offset=") {
		t.Fatalf("result = %q, want the continuation footer to be gone", got)
	}
	if !strings.Contains(got, "continuation hint") {
		t.Fatalf("result = %q, want it to mention the continuation hint", got)
	}
}

func TestResultCapCountsCharacters(t *testing.T) {
	tool := New(nil, Options{ResultCap: 10})
	code := `emit("` + strings.Repeat("\u00e9", 11) + `")`
	got := call(t, context.Background(), tool, code)
	want := strings.Repeat("\u00e9", 10) + "\n[output truncated to 10 chars]"
	if got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
}

func TestInnerOutputCapCountsCharacters(t *testing.T) {
	long := &fakeTool{name: "grep", schema: grepSchema, out: strings.Repeat("\u00e9", 100)}
	tool := New([]agent.Tool{long}, Options{InnerOutputCap: 20})
	got := call(t, context.Background(), tool, `emit(grep({"pattern": "x"}))`)
	want := strings.Repeat("\u00e9", 20) + "\n[output truncated to 20 chars]"
	if got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
}

var errFake = errFakeType{}

type errFakeType struct{}

func (errFakeType) Error() string { return "fake tool failure" }
