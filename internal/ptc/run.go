// Package ptc defines the synchronous run_code contract for a future isolated
// worker. Run is not a sandbox. Never run model code in the service process.
package ptc

import (
	"encoding/json"

	"fmt"
	"reflect"
	"slices"

	"github.com/dop251/goja"
	"github.com/dop251/goja/parser"
)

const (
	maxCode       = 64 << 10
	maxBytes      = 1 << 20
	maxDepth      = 32
	maxStack      = 256
	maxStoreKey   = 128
	maxStoreValue = 64 << 10
	maxStores     = 64
)

type Request struct {
	Code   string          `json:"code"`
	Inputs json.RawMessage `json:"inputs,omitempty"`
}

var readNames = []string{"grep", "find_files", "read_file", "read_base_file", "read_files", "read_diff", "file_stats", "git_log", "blame"}

func IsReadTool(name string) bool { return slices.Contains(readNames, name) }

// Host must return failures as errors. A panic is a host programming error and
// propagates to the caller. Run never converts panic payloads into JS values.
// Host serves read-only calls. Both sides exchange JSON snapshots only.
type Host func(name string, args json.RawMessage) (json.RawMessage, error)

// Result is committed only on successful completion with at least one emit.
// Emits are snapshots in call order. Failed lists failed calls in order,
// including duplicates. Stores contains the last write per key for this run.
type Result struct {
	Emits   []json.RawMessage
	Stores  map[string]json.RawMessage
	Partial bool
	Failed  []string
	Missing bool `json:"Missing,omitempty"`
}

type Error struct {
	Kind, Tool   string
	Line, Column int
	Missing      bool `json:"Missing,omitempty"`
}

func (e *Error) Error() string {
	label := e.Kind
	if e.Tool != "" {
		label += " " + e.Tool
	}
	return fmt.Sprintf("run_code %s at %d:%d", label, e.Line, e.Column)
}

func failure(kind string, frames []goja.StackFrame) *Error {
	e := &Error{Kind: kind, Line: 1, Column: 1}
	for _, f := range frames {
		if p := f.Position(); p.Filename == "script.js" && p.Line > 0 {
			e.Line, e.Column = p.Line, p.Column
			break
		}
	}
	return e
}

// Inputs defaults to {}. Read functions return host JSON or
// {ok:false, items:[]} on a child failure. batch([{tool,args}]) runs in order.
// Only the exact field names tool and args are accepted on batch entries.
// store(key,value) snapshots a value and load(key) returns a fresh copy or
// undefined. A pending final Promise or unhandled rejection rolls back all writes.
//
// Discarded pending promises are not awaited. Only the final value is checked
// for pending work. Reads and staged payloads each allow up to 1 MiB inclusive.
// Staged bytes count encoded values, store keys and failed tool records.
// Run evaluates a script, not a function body. Only emit produces output.
// Each runtime belongs to the calling goroutine. Interrupt alone cannot stop
// native functions. Hard time and memory limits require worker supervision.
func Run(req Request, host Host) (Result, *Error) {
	return RunWithBatch(req, host, nil)
}

// RunWithBatch sends validated arrays to batch as a single call named "batch".
// A nil batch uses host sequentially. Results must follow request order.
func RunWithBatch(req Request, host Host, batch Host) (Result, *Error) {
	return RunBatchState(req, host, batch, nil)
}

// RunWithState reads a host snapshot after checking this run's writes.
// The caller keeps state immutable during execution. Only writes are returned in Stores.
func RunWithState(req Request, host Host, state map[string]json.RawMessage) (Result, *Error) {
	return RunBatchState(req, host, nil, state)
}

// RunBatchState gives one isolated script a batch host and an immutable state snapshot.
func RunBatchState(req Request, host, batch Host, state map[string]json.RawMessage) (result Result, runErr *Error) {
	if len(req.Code) > maxCode || len(req.Inputs) > maxBytes {
		return Result{}, failure("limit", nil)
	}
	ast, err := parser.ParseFile(nil, "script.js", req.Code, 0, parser.WithDisableSourceMaps)
	if err != nil {
		e := failure("syntax", nil)
		if list, ok := err.(parser.ErrorList); ok && len(list) > 0 {
			p := list[0].File.Position(list[0].Offset)
			e.Line, e.Column = p.Line, p.Column
		}
		return Result{}, e
	}
	program, err := goja.CompileAST(ast, false)
	if err != nil {
		e := failure("syntax", nil)
		if c, ok := err.(*goja.CompilerSyntaxError); ok && c.File != nil {
			p := c.File.Position(c.Offset)
			e.Line, e.Column = p.Line, p.Column
		}
		return Result{}, e
	}
	vm := goja.New()
	vm.SetParserOptions(parser.WithDisableSourceMaps)
	vm.SetMaxCallStackSize(maxStack)
	s := &execution{vm: vm, host: host, batch: batch, state: state, remaining: maxBytes, readBytes: maxBytes, result: Result{Stores: make(map[string]json.RawMessage)}}
	s.parse, _ = goja.AssertFunction(vm.Get("JSON").ToObject(vm).Get("parse"))
	s.keys, _ = goja.AssertFunction(vm.Get("Object").ToObject(vm).Get("keys"))
	s.objectProto = vm.NewObject().Prototype()
	s.arrayProto = vm.NewArray().Prototype()
	if req.Inputs == nil {
		req.Inputs = json.RawMessage(`{}`)
	}
	input, kind := s.decode(req.Inputs)
	if kind != "" {
		return Result{}, failure(kind, nil)
	}
	vm.Set("inputs", input)
	for _, name := range append([]string{"batch", "emit", "store", "load"}, readNames...) {
		fn := vm.ToValue(func(call goja.FunctionCall) goja.Value { return s.call(name, call) }).ToObject(vm)
		if err := fn.DefineDataProperty("name", vm.ToValue(name), goja.FLAG_FALSE, goja.FLAG_TRUE, goja.FLAG_FALSE); err != nil {
			return Result{}, failure("runtime", nil)
		}
		vm.Set(name, fn)
	}
	firstRejection := trackRejections(vm)
	defer func() {
		if runErr != nil {
			runErr.Missing = s.result.Missing
		}
	}()
	value, err := vm.RunProgram(program)
	if s.err != nil {
		return Result{}, s.err
	}
	switch ex := err.(type) {
	case *goja.StackOverflowError:
		return Result{}, failure("limit", ex.Stack())
	case *goja.Exception:
		return Result{}, failure("runtime", ex.Stack())
	case nil:
	default:
		return Result{}, failure("runtime", nil)
	}
	if e := firstRejection(); e != nil {
		return Result{}, e
	}
	if value != nil && value.ExportType() == reflect.TypeFor[*goja.Promise]() {
		p := value.Export().(*goja.Promise)
		if p.State() == goja.PromiseStatePending {
			return Result{}, failure("async", nil)
		}
		if p.State() == goja.PromiseStateRejected {
			return Result{}, failure("runtime", nil)
		}
	}
	if len(s.result.Emits) == 0 {
		return Result{}, failure("no_output", nil)
	}
	return s.result, nil
}

type execution struct {
	vm                      *goja.Runtime
	host, batch             Host
	inBatch                 bool
	parse, keys             goja.Callable
	state                   map[string]json.RawMessage
	objectProto, arrayProto *goja.Object
	remaining, readBytes    int
	result                  Result
	err                     *Error
}

func (s *execution) abort(kind, tool string) goja.Value {
	s.err = failure(kind, s.vm.CaptureCallStack(0, nil))
	s.err.Tool = tool
	s.vm.Interrupt(nil)
	return goja.Undefined()
}

func (s *execution) call(name string, c goja.FunctionCall) goja.Value {
	if s.inBatch && (name == "batch" || IsReadTool(name)) {
		return s.abort("value", "batch")
	}
	if name == "batch" {
		s.inBatch = true
		defer func() { s.inBatch = false }()
	}
	v := c.Argument(0)
	limit := maxBytes
	var key string
	if name == "store" || name == "load" {
		k, ok := v.(goja.String)
		if !ok || k.Length() == 0 {
			return s.abort("value", name)
		}
		if k.Length() > maxStoreKey {
			return s.abort("limit", name)
		}
		if !validString(k) {
			return s.abort("value", name)
		}
		key = k.String()
		if len(key) > maxStoreKey {
			return s.abort("limit", name)
		}
		if name == "load" {
			raw, ok := s.result.Stores[key]
			if !ok {
				raw, ok = s.state[key]
			}
			if !ok {
				s.result.Missing = true
				return goja.Undefined()
			}
			if len(raw) > maxStoreValue {
				return s.abort("limit", name)
			}
			return s.fromJSON(raw, name)
		}
		limit = maxStoreValue
		v = c.Argument(1)
	}
	// Getters may emit recursively or throw a catchable JS exception.
	slot := len(s.result.Emits)
	if name == "emit" {
		s.result.Emits = append(s.result.Emits, nil)
		defer func() {
			if s.result.Emits[slot] == nil {
				s.result.Emits = append(s.result.Emits[:slot], s.result.Emits[slot+1:]...)
			}
		}()
	}
	raw, kind := s.encode(v, limit)
	if kind != "" {
		return s.abort(kind, name)
	}
	switch name {
	case "emit", "store":
		s.remaining -= len(raw) + len(key)
		if s.remaining < 0 {
			return s.abort("limit", name)
		}
		if name == "emit" {
			s.result.Emits[slot] = raw
		} else {
			if _, exists := s.result.Stores[key]; !exists && len(s.result.Stores) >= maxStores {
				return s.abort("limit", name)
			}
			s.result.Stores[key] = raw
		}
		return goja.Undefined()
	case "batch":
		calls, err := ParseBatch(raw)
		if err != nil {
			return s.abort(batchKind(err), name)
		}
		var results []BatchResult
		if s.batch != nil {
			reply, err := s.batch(name, raw)
			if err != nil {
				return s.abort(batchKind(err), name)
			}
			results, err = parseResults(reply, len(calls))
			if err != nil {
				return s.abort(batchKind(err), name)
			}
		}
		out := s.vm.NewArray()
		for i, item := range calls {
			var value goja.Value
			if s.batch == nil {
				value = s.read(item.Tool, item.Args)
			} else {
				value = s.readResult(item.Tool, results[i].Data)
			}
			if s.err != nil {
				return goja.Undefined()
			}
			if err := out.DefineDataProperty(fmt.Sprint(i), value, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
				return s.abort("runtime", name)
			}
		}
		return out
	default:
		return s.read(name, raw)
	}
}

func (s *execution) read(name string, args json.RawMessage) goja.Value {
	if len(args) == 0 || args[0] != '{' {
		return s.abort("value", name)
	}
	if s.host != nil {
		if data, err := s.host(name, args); err == nil {
			if len(data) == 0 {
				return s.abort("value", name)
			}
			return s.readResult(name, data)
		}
	}
	return s.readResult(name, nil)
}

func (s *execution) readResult(name string, data json.RawMessage) goja.Value {
	if data != nil {
		s.readBytes -= len(data)
		if s.readBytes < 0 {
			return s.abort("limit", name)
		}
		return s.fromJSON(data, name)
	}
	s.remaining -= len(name) + 3
	if s.remaining < 0 {
		return s.abort("limit", name)
	}
	s.result.Partial = true
	s.result.Failed = append(s.result.Failed, name)
	return s.fromJSON(json.RawMessage(`{"ok":false,"items":[]}`), name)
}

func (s *execution) fromJSON(raw json.RawMessage, tool string) goja.Value {
	v, kind := s.decode(raw)
	if kind != "" {
		return s.abort(kind, tool)
	}
	return v
}
