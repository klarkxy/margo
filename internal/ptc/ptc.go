// Package ptc implements programmatic tool calling.
//
// A programmatic tool call runs a small Starlark script that calls the other
// review tools in a loop and returns one distilled result, so a whole
// investigation costs one model turn instead of one turn per tool call.
//
// The script runs in a restricted Starlark environment: no file system, no
// network, no process, no clock and no randomness. Identical inputs therefore
// produce byte identical output, which keeps the prompt prefix cache stable.
package ptc

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/agent"
)

// ToolName is the name of the programmatic tool calling tool.
const ToolName = "run_script"

// Description explains the tool to the model. It is part of the L0 prompt
// prefix, so it stays factual and compact.
const Description = `Run a Starlark script that calls the other review tools in a loop and returns one distilled result, instead of one model turn per tool call. Every tool is predeclared as a function that takes a single dict argument whose keys are that tool's parameter names, for example grep({"pattern": "TODO", "glob": "**/*.go"}). The answer is the text the script passes to emit(text); emit once with the final answer. The dialect is Python-like but smaller: there is no import statement (the json module is already predeclared as a global), no while loop (loops are for loops), no try/except, no class and no f-string. There is no file system, no network, no process, no clock and no randomness. Prefer this over repeated single tool calls whenever you need to loop, filter, count or cross-check. Return the distilled answer, with the path and line number for anything you will cite, not a dump of raw output. Set description to a one-line summary of the script.

Example:
hits = grep({"pattern": "TODO"})
keep = [line for line in hits.split("\n") if line]
emit("\n".join(keep[:20]))`

const (
	defaultMaxCalls       = 100
	limitMaxCalls         = 300
	defaultInnerOutputCap = 4000
	limitInnerOutputCap   = 20000
	defaultResultCap      = 8000
	limitResultCap        = 20000
	defaultTimeout        = 30 * time.Second
	limitTimeout          = 120 * time.Second
	defaultMaxSteps       = 5000000
	logPayloadCap         = 8000
)

var schemaJSON = json.RawMessage(`{"type":"object","required":["code"],"properties":{"code":{"type":"string"},"description":{"type":"string"}}}`)

// Schema returns the JSON schema of the run_script arguments.
func Schema() json.RawMessage {
	return append(json.RawMessage(nil), schemaJSON...)
}

// Options bounds one script execution. Zero values select the defaults and
// values above the caps are clamped down to them.
type Options struct {
	// MaxCalls is the number of inner tool calls one script may make.
	MaxCalls int
	// InnerOutputCap is the number of characters kept per inner tool result.
	InnerOutputCap int
	// ResultCap is the number of characters kept in the final result.
	ResultCap int
	// Timeout is the wall clock budget of one script.
	Timeout time.Duration
	// MaxSteps is the number of Starlark execution steps one script may take.
	MaxSteps uint64
}

func (o Options) normalized() Options {
	switch {
	case o.MaxCalls <= 0:
		o.MaxCalls = defaultMaxCalls
	case o.MaxCalls > limitMaxCalls:
		o.MaxCalls = limitMaxCalls
	}
	switch {
	case o.InnerOutputCap <= 0:
		o.InnerOutputCap = defaultInnerOutputCap
	case o.InnerOutputCap > limitInnerOutputCap:
		o.InnerOutputCap = limitInnerOutputCap
	}
	switch {
	case o.ResultCap <= 0:
		o.ResultCap = defaultResultCap
	case o.ResultCap > limitResultCap:
		o.ResultCap = limitResultCap
	}
	switch {
	case o.Timeout <= 0:
		o.Timeout = defaultTimeout
	case o.Timeout > limitTimeout:
		o.Timeout = limitTimeout
	}
	if o.MaxSteps == 0 {
		o.MaxSteps = defaultMaxSteps
	}
	return o
}

// scriptTool is the run_script tool.
type scriptTool struct {
	tools   []agent.Tool
	byName  map[string]agent.Tool
	schemas map[string]*toolSchema
	opts    Options
}

// New returns the run_script tool. The tools argument holds the tools the
// script may call; each one is predeclared under its own name and is called
// with a dict whose keys are that tool's parameter names.
func New(tools []agent.Tool, opts Options) agent.Tool {
	t := &scriptTool{
		opts:    opts.normalized(),
		byName:  make(map[string]agent.Tool, len(tools)),
		schemas: make(map[string]*toolSchema, len(tools)),
	}
	for _, tool := range tools {
		if tool == nil || tool.Name() == ToolName {
			continue
		}
		t.tools = append(t.tools, tool)
		t.byName[tool.Name()] = tool
		t.schemas[tool.Name()] = parseSchema(tool.Schema())
	}
	return t
}

func (t *scriptTool) Name() string            { return ToolName }
func (t *scriptTool) Description() string     { return Description }
func (t *scriptTool) Schema() json.RawMessage { return Schema() }

// Call runs the script and returns its result. Script problems are reported
// as result text, never as an error.
func (t *scriptTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	var in struct {
		Code        string `json:"code"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}
	run := &run{tool: t, ctx: ctx}
	result := run.exec(in.Code)
	t.logScript(run, in.Code, result)
	return result, nil
}

// toolNames returns the names of the callable tools in a stable order.
func (t *scriptTool) toolNames() []string {
	names := make([]string, 0, len(t.byName))
	for name := range t.byName {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// logScript writes the summary record of one script run.
func (t *scriptTool) logScript(r *run, code, result string) {
	logger := r.logger
	if logger == nil {
		return
	}
	payload, truncated := boundPayload(code)
	logger.Log("script", map[string]any{
		"code":         payload,
		"calls":        r.calls,
		"result_bytes": len(result),
		"error":        r.errMsg,
		"truncated":    truncated,
	})
}

// toolSchema holds the parts of a tool JSON schema the script runner needs.
type toolSchema struct {
	properties map[string]json.RawMessage
	required   []string
}

// parseSchema reads the properties and the required list of a tool schema.
// A schema that cannot be read yields an empty schema, which rejects every
// argument.
func parseSchema(raw json.RawMessage) *toolSchema {
	s := &toolSchema{properties: map[string]json.RawMessage{}}
	if len(raw) == 0 {
		return s
	}
	var doc struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return s
	}
	if doc.Properties != nil {
		s.properties = doc.Properties
	}
	s.required = doc.Required
	return s
}

// keys returns the accepted argument names in a stable order.
func (s *toolSchema) keys() []string {
	keys := make([]string, 0, len(s.properties))
	for key := range s.properties {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// keyList renders the accepted argument names for an error message.
func (s *toolSchema) keyList() string {
	keys := s.keys()
	if len(keys) == 0 {
		return "(none)"
	}
	return strings.Join(keys, ", ")
}
