package tools

import (
	"context"
	"encoding/json"

	"github.com/klarkxy/margo/internal/agent"
)

type Env struct {
	RepoDir        string
	MainDir        string
	Base           string
	Worktree       bool
	OutputCap      int
	SensitivePaths []string
	sensitive      map[string]bool
	cache          *fileReadCache
}

func (env Env) cap() int {
	if env.OutputCap <= 0 {
		return 20000
	}
	return min(env.OutputCap, agent.ProgramOutputCap)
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

// read_files already runs its own workers. Keep it exclusive at the agent level.
func (t simpleTool) ReadOnly() bool {
	switch t.name {
	case "read_file", "read_base_file", "grep", "find_files", "git_log", "blame", "file_stats":
		return true
	}
	return false
}

func All(env Env) []agent.Tool {
	if len(env.SensitivePaths) != 0 {
		env.sensitive = make(map[string]bool, len(env.SensitivePaths))
		for _, path := range env.SensitivePaths {
			env.sensitive[sensitivePathKey(path)] = true
		}
	}
	if env.OutputCap == 0 {
		env.OutputCap = 20000
	}
	if env.cache == nil {
		env.cache = newFileReadCache()
	}
	return []agent.Tool{
		simpleTool{"read_file", "Read a file from the head version of the repository. The first line names the path and the window that is shown, the body keeps numbered lines. Optional start_line and end_line select a range: a range without start_line starts at line 1, and without end_line (or with end_line=0) returns at most 2000 lines starting at start_line. Optional outline=true returns only top-level declarations and headings with line numbers. Large results may be shortened. Use read_result when a saved result ID is shown.", rangeSchema(), env.readFile},
		simpleTool{"read_base_file", "Read a file as it was in the base version, before the change. The first line names the path and the window that is shown, the body keeps numbered lines. Optional start_line and end_line select a range: a range without start_line starts at line 1, and without end_line (or with end_line=0) returns at most 2000 lines starting at start_line. Optional outline=true returns only top-level declarations and headings with line numbers. Large results may be shortened. Use read_result when a saved result ID is shown.", rangeSchema(), env.readBaseFile},
		simpleTool{"grep", "Search files in the head version with an extended regular expression. Optional context adds that many lines around every match (0 by default, 10 at most), ignore_case matches case-insensitively, mode selects content (default), files or count, offset skips the first results and max_results caps one page (100 by default, 500 at most). Optionally restrict to files matching a glob such as src/**/*.ts. Searches tracked files, or installed dependencies when the glob passes through a node_modules/ or vendor/ directory.", grepSchema(), env.grep},
		simpleTool{"find_files", "List files in the head version that match a glob such as **/*_test.go. Lists tracked files, or installed dependencies when the glob passes through a node_modules/ or vendor/ directory.", findSchema(), env.findFiles},
		simpleTool{"git_log", "Show recent commits that touched a path, one line each. Optional max caps the number of commits (20 by default).", logSchema(), env.gitLog},
		simpleTool{"blame", "Show which commit last changed each line in a range of the head version. An end_line of 0 reads to the end of the file.", blameSchema(), env.blame},
		simpleTool{"file_stats", "Report the size of a file. Use this tool instead of counting characters with a regular expression. The result is \"path: N lines, C characters, B bytes, longest line L chars\"; with a line range the character count of every line of that range follows as \"line:chars\". Characters and bytes cover the whole file including the line endings.", statsSchema(), env.fileStats},
		simpleTool{"read_files", "Read up to 16 files or line ranges concurrently in one call. Each item in files takes path and optional start_line, end_line, outline, and base (true reads the base version before the change; false reads the head version). Sections are returned in request order under \"=== [i/N] ===\" headers and share one output size cap.", batchRangeSchema(), env.readFiles},
	}
}

func rangeSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["path"],"properties":{"path":{"type":"string"},"start_line":{"type":"integer"},"end_line":{"type":"integer"},"outline":{"type":"boolean"}}}`)
}

func batchRangeSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["files"],"properties":{"files":{"type":"array","minItems":1,"maxItems":16,"items":{"type":"object","required":["path"],"properties":{"path":{"type":"string"},"start_line":{"type":"integer"},"end_line":{"type":"integer"},"outline":{"type":"boolean"},"base":{"type":"boolean"}}}}}}`)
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
