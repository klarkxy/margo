package tools

import (
	"context"
	"encoding/json"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/ptc"
)

type Env struct {
	RepoDir   string
	MainDir   string
	Base      string
	Worktree  bool
	OutputCap int
}

// cap is the size limit of one tool result.
func (env Env) cap() int {
	if env.OutputCap <= 0 {
		return 20000
	}
	return env.OutputCap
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

// All lists the read-only tools. The order and the schemas are part of the
// cached prompt prefix, so a new tool is appended at the end.
func All(env Env) []agent.Tool {
	if env.OutputCap == 0 {
		env.OutputCap = 20000
	}
	tools := build(env)
	// The tools a script calls are built with the script budget, so their own
	// header and continuation footer describe exactly what the script sees.
	inner := build(Env{RepoDir: env.RepoDir, MainDir: env.MainDir, Base: env.Base, Worktree: env.Worktree, OutputCap: scriptOutputCap})
	return append(tools, ptc.New(inner, ptc.Options{InnerOutputCap: scriptOutputCap, ResultCap: scriptResultCap}))
}

// scriptOutputCap is the output budget of one tool call made from a script.
const scriptOutputCap = 4000

// scriptResultCap is the budget of the text a script returns. It stays below
// the 20000 byte cap the agent applies to every tool result, so a result made
// of multi-byte characters is not cut again by the agent.
const scriptResultCap = 5000

func build(env Env) []agent.Tool {
	return []agent.Tool{
		simpleTool{"read_file", "Read a file from the head version of the repository. The first line names the path and the window that is shown, the body keeps numbered lines. Optional start_line and end_line select a range: a range without start_line starts at line 1 and an end_line of 0 or none reads to the end of the file. Without a range the first 2000 lines are returned. Lines longer than 2000 characters are cut.", rangeSchema(), env.readFile},
		simpleTool{"read_base_file", "Read a file as it was in the base version, before the change. The first line names the path and the window that is shown, the body keeps numbered lines. Optional start_line and end_line select a range: a range without start_line starts at line 1 and an end_line of 0 or none reads to the end of the file. Without a range the first 2000 lines are returned.", rangeSchema(), env.readBaseFile},
		simpleTool{"grep", "Search files in the head version with an extended regular expression. Optional context adds that many lines around every match (0 by default, 10 at most), ignore_case matches case-insensitively, mode selects content (default), files or count, offset skips the first results and max_results caps one page (100 by default, 500 at most). Optionally restrict to files matching a glob such as src/**/*.ts. Searches tracked files, or installed dependencies when the glob passes through a node_modules/ or vendor/ directory.", grepSchema(), env.grep},
		simpleTool{"find_files", "List files in the head version that match a glob such as **/*_test.go. Lists tracked files, or installed dependencies when the glob passes through a node_modules/ or vendor/ directory.", findSchema(), env.findFiles},
		simpleTool{"git_log", "Show recent commits that touched a path, one line each. Optional max caps the number of commits (20 by default).", logSchema(), env.gitLog},
		simpleTool{"blame", "Show which commit last changed each line in a range of the head version. An end_line of 0 reads to the end of the file.", blameSchema(), env.blame},
		simpleTool{"file_stats", "Report the size of a file. Use this tool instead of counting characters with a regular expression. The result is \"path: N lines, C characters, B bytes, longest line L chars\"; with a line range the character count of every line of that range follows as \"line:chars\". Characters and bytes cover the whole file including the line endings.", statsSchema(), env.fileStats},
	}
}

func rangeSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["path"],"properties":{"path":{"type":"string"},"start_line":{"type":"integer"},"end_line":{"type":"integer"}}}`)
}

func grepSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["pattern"],"properties":{"pattern":{"type":"string"},"glob":{"type":"string"},"max_results":{"type":"integer"},"context":{"type":"integer"},"ignore_case":{"type":"boolean"},"mode":{"type":"string"},"offset":{"type":"integer"}}}`)
}

func findSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["glob"],"properties":{"glob":{"type":"string"}}}`)
}

func logSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["path"],"properties":{"path":{"type":"string"},"max":{"type":"integer"}}}`)
}

func blameSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["path","start_line","end_line"],"properties":{"path":{"type":"string"},"start_line":{"type":"integer"},"end_line":{"type":"integer"}}}`)
}

func statsSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["path"],"properties":{"path":{"type":"string"},"start_line":{"type":"integer"},"end_line":{"type":"integer"}}}`)
}
