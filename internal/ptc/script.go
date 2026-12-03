package ptc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.starlark.net/starlark"
	"go.starlark.net/syntax"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/structured"
)

// maxEncodeDepth is the deepest nesting the argument encoder accepts. A
// deeper value is an error, so the encoder cannot run out of stack.
const maxEncodeDepth = 64

// run holds the state of one script execution.
type run struct {
	tool   *scriptTool
	ctx    context.Context
	thread *starlark.Thread
	logger agent.Logger
	buf    strings.Builder
	kept   int
	chunks int
	cut    bool
	calls  int
	errMsg string
}

// exec runs the script and returns the result text. Script problems are
// reported as text, so the caller always gets a usable result.
func (r *run) exec(code string) (result string) {
	defer func() {
		if rec := recover(); rec != nil {
			r.errMsg = fmt.Sprintf("panic: %v", rec)
			parts := []string{"script error: " + r.errMsg}
			if r.chunks > 0 {
				parts = append(parts, r.resultText())
			}
			result = truncate(strings.Join(parts, "\n"), r.tool.opts.ResultCap)
		}
	}()
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	r.ctx = ctx
	r.logger = agent.LoggerFromContext(ctx)

	thread := &starlark.Thread{
		Name: ToolName,
		Print: func(_ *starlark.Thread, msg string) {
			r.addChunk(msg)
		},
	}
	thread.SetMaxExecutionSteps(r.tool.opts.MaxSteps)
	thread.OnMaxSteps = func(th *starlark.Thread) {
		th.Cancel(fmt.Sprintf("script exceeded %d steps", r.tool.opts.MaxSteps))
	}
	r.thread = thread

	timer := time.AfterFunc(r.tool.opts.Timeout, func() {
		thread.Cancel(fmt.Sprintf("script timed out after %s", r.tool.opts.Timeout))
		cancel()
	})
	defer timer.Stop()

	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			thread.Cancel("script canceled: " + ctx.Err().Error())
		case <-stop:
		}
	}()

	if hint := pythonismHint(code); hint != "" {
		return r.failure(errors.New(hint))
	}

	_, err := starlark.ExecFileOptions(fileOptions(), thread, ToolName, code, r.predeclared())
	if err != nil {
		return r.failure(err)
	}
	return r.success()
}

// fileOptions returns the Starlark dialect the scripts run in. While loops are
// off, so every loop is a for loop.
func fileOptions() *syntax.FileOptions {
	return &syntax.FileOptions{
		Set:             false,
		While:           false,
		TopLevelControl: true,
		GlobalReassign:  true,
		Recursion:       false,
	}
}

// predeclared returns the globals the script sees: one function per tool, the
// generic call_tool, emit and the json module.
func (r *run) predeclared() starlark.StringDict {
	pred := starlark.StringDict{}
	for _, tool := range r.tool.tools {
		pred[tool.Name()] = r.toolBuiltin(tool)
	}
	pred["call_tool"] = r.callToolBuiltin()
	pred["emit"] = r.emitBuiltin()
	pred["print"] = guardedBuiltin("print")
	pred["str"] = guardedBuiltin("str")
	pred["repr"] = guardedBuiltin("repr")
	pred["fail"] = guardedBuiltin("fail")
	pred["json"] = guardedJSON()
	return pred
}

// toolBuiltin returns the function that calls one named tool.
func (r *run) toolBuiltin(tool agent.Tool) *starlark.Builtin {
	return starlark.NewBuiltin(tool.Name(), func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		if len(kwargs) > 0 {
			return nil, fmt.Errorf("%s takes one dict argument and no keyword arguments", tool.Name())
		}
		if len(args) != 1 {
			return nil, fmt.Errorf("%s takes one dict argument, got %d arguments", tool.Name(), len(args))
		}
		dict, ok := args[0].(*starlark.Dict)
		if !ok {
			return nil, fmt.Errorf("%s takes one dict argument, got %s", tool.Name(), args[0].Type())
		}
		text, err := r.invoke(tool, dict)
		if err != nil {
			return nil, err
		}
		return starlark.String(text), nil
	})
}

// callToolBuiltin returns the generic call_tool function.
func (r *run) callToolBuiltin() *starlark.Builtin {
	return starlark.NewBuiltin("call_tool", func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var name string
		var dict *starlark.Dict
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "name", &name, "args", &dict); err != nil {
			return nil, err
		}
		tool, ok := r.tool.byName[name]
		if !ok {
			return starlark.String(fmt.Sprintf("error: unknown tool %q; available tools: %s", name, strings.Join(r.tool.toolNames(), ", "))), nil
		}
		text, err := r.invoke(tool, dict)
		if err != nil {
			return nil, err
		}
		return starlark.String(text), nil
	})
}

// emitBuiltin returns the function that appends text to the result.
func (r *run) emitBuiltin() *starlark.Builtin {
	return starlark.NewBuiltin("emit", func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var text string
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "text", &text); err != nil {
			return nil, err
		}
		r.addChunk(text)
		return starlark.None, nil
	})
}

// invoke calls one tool with the arguments of the script. A failing call
// returns text that starts with "error: " so the script can continue. Only a
// limit that ends the whole script returns an error.
func (r *run) invoke(tool agent.Tool, dict *starlark.Dict) (string, error) {
	if r.calls >= r.tool.opts.MaxCalls {
		reason := fmt.Sprintf("script exceeded %d tool calls", r.tool.opts.MaxCalls)
		r.thread.Cancel(reason)
		return "", errors.New(reason)
	}
	r.calls++
	args, err := r.encodeArgs(tool, dict)
	if err != nil {
		text := "error: " + err.Error()
		r.logCall(tool.Name(), safeString(dict), text, err.Error())
		return text, nil
	}
	out, callErr := r.callTool(tool, args)
	text := out
	errMsg := ""
	if callErr != nil {
		errMsg = callErr.Error()
		text = "error: " + errMsg
		if out != "" {
			text += "\n" + out
		}
	}
	text = cutInner(text, r.tool.opts.InnerOutputCap)
	r.logCall(tool.Name(), string(args), text, errMsg)
	return text, nil
}

// callTool calls the tool and turns a panic into an error.
func (r *run) callTool(tool agent.Tool, args json.RawMessage) (out string, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			out = ""
			err = fmt.Errorf("tool panic: %v", rec)
		}
	}()
	return tool.Call(r.ctx, args)
}

// logCall writes the record of one inner tool call.
func (r *run) logCall(tool, args, out, errMsg string) {
	if r.logger == nil {
		return
	}
	payload, truncated := boundPayload(args)
	r.logger.Log("script_call", map[string]any{
		"tool":         tool,
		"args":         payload,
		"output_bytes": len(out),
		"error":        errMsg,
		"truncated":    truncated,
	})
}

// encodeArgs checks the argument names against the schema of the tool and
// returns them as JSON. The order of the dict is kept, so the same script
// always produces the same arguments.
func (r *run) encodeArgs(tool agent.Tool, dict *starlark.Dict) (json.RawMessage, error) {
	schema := r.tool.schemas[tool.Name()]
	for _, item := range dict.Items() {
		key, ok := item[0].(starlark.String)
		if !ok {
			return nil, fmt.Errorf("tool %s: argument names must be strings", tool.Name())
		}
		if _, ok := schema.properties[string(key)]; !ok {
			return nil, fmt.Errorf("tool %s: unknown argument %q; valid arguments: %s", tool.Name(), string(key), schema.keyList())
		}
	}
	for _, name := range schema.required {
		if _, found, err := dict.Get(starlark.String(name)); err != nil || !found {
			return nil, fmt.Errorf("tool %s: missing required argument %q; valid arguments: %s", tool.Name(), name, schema.keyList())
		}
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, item := range dict.Items() {
		key, ok := item[0].(starlark.String)
		if !ok {
			return nil, fmt.Errorf("tool %s: argument names must be strings", tool.Name())
		}
		value, err := encodeValue(item[1])
		if err != nil {
			return nil, fmt.Errorf("tool %s: argument %q: %w", tool.Name(), string(key), err)
		}
		if i > 0 {
			b.WriteByte(',')
		}
		name, err := json.Marshal(string(key))
		if err != nil {
			return nil, err
		}
		b.Write(name)
		b.WriteByte(':')
		b.Write(value)
	}
	b.WriteByte('}')
	args := json.RawMessage(b.String())
	if err := structured.Validate(args, tool.Schema()); err != nil {
		return nil, fmt.Errorf("tool %s: %v", tool.Name(), err)
	}
	return args, nil
}

// encodeValue converts a Starlark value to JSON.
func encodeValue(value starlark.Value) ([]byte, error) {
	return encodeValueAt(value, 0, map[starlark.Value]bool{})
}

// encodeValueAt encodes one value. The path holds the containers that are
// being encoded, so a value that contains itself is caught, and the depth
// keeps the recursion bounded. Both are reported as errors, so a
// self-referential value never overflows the stack.
func encodeValueAt(value starlark.Value, depth int, path map[starlark.Value]bool) ([]byte, error) {
	if depth > maxEncodeDepth {
		return nil, fmt.Errorf("value nests deeper than %d levels", maxEncodeDepth)
	}
	switch v := value.(type) {
	case starlark.NoneType:
		return []byte("null"), nil
	case starlark.Bool:
		if bool(v) {
			return []byte("true"), nil
		}
		return []byte("false"), nil
	case starlark.String:
		return json.Marshal(string(v))
	case starlark.Int:
		return []byte(v.String()), nil
	case starlark.Float:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("value %v has no JSON form", f)
		}
		return json.Marshal(f)
	case *starlark.List:
		if path[v] {
			return nil, errors.New("value contains a cycle")
		}
		path[v] = true
		defer delete(path, v)
		return encodeList(v.Elements(), depth, path)
	case starlark.Tuple:
		return encodeList(slices.Values(v), depth, path)
	case *starlark.Dict:
		if path[v] {
			return nil, errors.New("value contains a cycle")
		}
		path[v] = true
		defer delete(path, v)
		var b strings.Builder
		b.WriteByte('{')
		for i, item := range v.Items() {
			key, ok := item[0].(starlark.String)
			if !ok {
				return nil, errors.New("object names must be strings")
			}
			encoded, err := encodeValueAt(item[1], depth+1, path)
			if err != nil {
				return nil, err
			}
			if i > 0 {
				b.WriteByte(',')
			}
			name, err := json.Marshal(string(key))
			if err != nil {
				return nil, err
			}
			b.Write(name)
			b.WriteByte(':')
			b.Write(encoded)
		}
		b.WriteByte('}')
		return []byte(b.String()), nil
	default:
		return nil, fmt.Errorf("value of type %s has no JSON form", value.Type())
	}
}

// encodeList converts a list of Starlark values to a JSON array.
func encodeList(items iter.Seq[starlark.Value], depth int, path map[starlark.Value]bool) ([]byte, error) {
	var b strings.Builder
	b.WriteByte('[')
	first := true
	for item := range items {
		if !first {
			b.WriteByte(',')
		}
		first = false
		encoded, err := encodeValueAt(item, depth+1, path)
		if err != nil {
			return nil, err
		}
		b.Write(encoded)
	}
	b.WriteByte(']')
	return []byte(b.String()), nil
}

// success returns the result of a script that ran to the end.
func (r *run) success() string {
	if r.chunks == 0 {
		return "(script emitted nothing; call emit(text) to return text)"
	}
	return r.resultText()
}

// failure returns the result of a script that failed.
func (r *run) failure(err error) string {
	r.errMsg = err.Error()
	parts := []string{"script error: " + r.errMsg}
	if trace := backtrace(err); trace != "" {
		parts = append(parts, trace)
	}
	head := strings.Join(parts, "\n")
	if r.chunks == 0 {
		return truncate(head, r.tool.opts.ResultCap)
	}
	return truncate(head+"\n"+r.resultText(), r.tool.opts.ResultCap)
}

// addChunk appends one chunk of script output to the result. The buffer
// never grows past the result cap, so a script that emits a lot of text
// stays inside the memory budget; the cut is remembered and reported with
// the result.
func (r *run) addChunk(text string) {
	limit := r.tool.opts.ResultCap
	if limit <= 0 {
		limit = defaultResultCap
	}
	r.chunks++
	if r.cut {
		return
	}
	room := limit - r.kept
	if r.chunks > 1 {
		room-- // the separator between two chunks
	}
	if room < 0 {
		room = 0
	}
	kept := cutRunes(text, room)
	if r.chunks > 1 && r.kept < limit {
		r.buf.WriteByte('\n')
		r.kept++
	}
	r.buf.WriteString(kept)
	r.kept += utf8.RuneCountInString(kept)
	if len(kept) < len(text) {
		r.cut = true
	}
}

// resultText returns the accumulated output, with the note that says the
// result was cut when content was dropped.
func (r *run) resultText() string {
	text := r.buf.String()
	if r.cut {
		text += fmt.Sprintf("\n[output truncated to %d chars]", r.kept)
	}
	return text
}

// backtrace renders the Starlark call stack of a failed script.
func backtrace(err error) string {
	var evalErr *starlark.EvalError
	if !errors.As(err, &evalErr) || len(evalErr.CallStack) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Traceback (most recent call last):")
	for _, frame := range evalErr.CallStack {
		fmt.Fprintf(&b, "\n  File %s, line %d, column %d", frame.Pos.Filename(), frame.Pos.Line, frame.Pos.Col)
		if frame.Name != "" {
			fmt.Fprintf(&b, ": %s", frame.Name)
		}
	}
	return b.String()
}

// truncate cuts text to the limit and marks the cut. The limit counts
// characters, so multi-byte text keeps the number of characters that was
// asked for.
func truncate(text string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(text) <= limit {
		return text
	}
	return cutRunes(text, limit) + fmt.Sprintf("\n[output truncated to %d chars]", limit)
}

// cutInner cuts a tool result to the cap. The cut lands on a line boundary,
// so no line is half shown, and the note says the visible text is a prefix,
// because the tool's own continuation hint may be gone and the header may
// count more content than is shown.
func cutInner(text string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(text) <= limit {
		return text
	}
	cut := cutRunes(text, limit)
	if idx := strings.LastIndexByte(cut, '\n'); idx >= 0 {
		cut = cut[:idx]
	}
	note := fmt.Sprintf("[output truncated to %d chars]", utf8.RuneCountInString(cut))
	if describesMore(text) {
		note += "\n[the visible text is a prefix of the tool output: the tool's own continuation hint may have been removed, and any count in the header above describes more content than is shown here]"
	}
	return cut + "\n" + note
}

// describesMore reports whether a tool output counts its content or offers a
// continuation, which means the visible text is only a part of it.
func describesMore(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "showing ") ||
		strings.Contains(lower, "to continue") ||
		strings.Contains(lower, "use offset=") ||
		strings.Contains(lower, "use start_line=")
}

// cutRunes returns the first n characters of text.
func cutRunes(text string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for i := range text {
		if count == n {
			return text[:i]
		}
		count++
	}
	return text
}

// boundPayload cuts a logged payload to the log cap.
func boundPayload(text string) (string, bool) {
	if len(text) <= logPayloadCap {
		return text, false
	}
	end := logPayloadCap
	for end > 0 && !utf8.ValidString(text[:end]) {
		end--
	}
	return text[:end], true
}
