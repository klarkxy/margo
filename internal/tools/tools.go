package tools

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/klarkxy/margo/internal/agent"
)

type Env struct {
	RepoDir   string
	MainDir   string
	Base      string
	Worktree  bool
	OutputCap int
}

type simpleTool struct {
	name        string
	description string
	schema      json.RawMessage
	call        func(context.Context, json.RawMessage) (string, error)
}

func (t simpleTool) Name() string            { return t.name }
func (t simpleTool) Description() string     { return t.description }
func (t simpleTool) Schema() json.RawMessage { return t.schema }
func (t simpleTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	return t.call(ctx, args)
}

func All(env Env) []agent.Tool {
	if env.OutputCap == 0 {
		env.OutputCap = 20000
	}
	return []agent.Tool{
		simpleTool{"read_file", "Read a file from the head version of the repository. Returns numbered lines. Without a range, returns at most the first 2000 lines.", rangeSchema(false), env.readFile},
		simpleTool{"read_base_file", "Read a file as it was in the base version, before the change. Returns numbered lines. Without a range, returns at most the first 2000 lines.", rangeSchema(false), env.readBaseFile},
		simpleTool{"grep", "Search files in the head version with an extended regular expression. Returns path:line:text matches. Optionally restrict to files matching a glob such as src/**/*.ts. Searches tracked files, or installed dependencies when the glob passes through a node_modules/ or vendor/ directory.", grepSchema(), env.grep},
		simpleTool{"find_files", "List files in the head version that match a glob such as **/*_test.go. Lists tracked files, or installed dependencies when the glob passes through a node_modules/ or vendor/ directory.", findSchema(), env.findFiles},
		simpleTool{"git_log", "Show recent commits that touched a path, one line each.", logSchema(), env.gitLog},
		simpleTool{"blame", "Show which commit last changed each line in a range of the head version.", blameSchema(), env.blame},
		simpleTool{"submit_findings", "Submit your findings for this task. Call exactly once; an empty list is valid.", submitFindingsSchema(), submitOK},
		simpleTool{"submit_verdicts", "Submit one verdict per candidate for this task. Call exactly once.", submitVerdictsSchema(), submitOK},
	}
}

func submitOK(context.Context, json.RawMessage) (string, error) {
	return `{"status":"submitted"}`, nil
}

func rangeSchema(requiredRange bool) json.RawMessage {
	required := []string{`"path"`}
	if requiredRange {
		required = append(required, `"start_line"`, `"end_line"`)
	}
	return json.RawMessage(`{"type":"object","required":[` + strings.Join(required, ",") + `],"properties":{"path":{"type":"string"},"start_line":{"type":"integer","minimum":1},"end_line":{"type":"integer","minimum":1}}}`)
}

func grepSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["pattern"],"properties":{"pattern":{"type":"string"},"glob":{"type":"string"},"max_results":{"type":"integer","minimum":1}}}`)
}

func findSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["glob"],"properties":{"glob":{"type":"string"}}}`)
}

func logSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["path"],"properties":{"path":{"type":"string"},"max":{"type":"integer","minimum":1}}}`)
}

func blameSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["path","start_line","end_line"],"properties":{"path":{"type":"string"},"start_line":{"type":"integer","minimum":1},"end_line":{"type":"integer","minimum":1}}}`)
}

func submitFindingsSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "required": ["findings"],
  "properties": {
    "findings": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["kind", "severity", "path", "start_line", "end_line", "title", "scenario", "evidence"],
        "properties": {
          "kind": { "enum": ["bug", "security", "investigate"] },
          "severity": { "enum": ["high", "low"] },
          "path": { "type": "string" },
          "start_line": { "type": "integer", "minimum": 1 },
          "end_line": { "type": "integer", "minimum": 1 },
          "title": { "type": "string" },
          "scenario": { "type": "string" },
          "evidence": {
            "type": "array",
            "items": {
              "type": "object",
              "required": ["path", "start_line", "end_line", "note"],
              "properties": {
                "path": { "type": "string" },
                "start_line": { "type": "integer" },
                "end_line": { "type": "integer" },
                "note": { "type": "string" }
              }
            }
          },
          "example": { "type": "string" },
          "fix": { "type": "string" }
        }
      }
    }
  }
}`)
}

func submitVerdictsSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["verdicts"],"properties":{"verdicts":{"type":"array","items":{"type":"object","required":["id","verdict","reason"],"properties":{"id":{"type":"string"},"verdict":{"enum":["confirmed","rejected"]},"severity":{"enum":["high","low"]},"reason":{"type":"string"}}}}}}`)
}
