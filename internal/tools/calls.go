package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
)

type rangeArgs struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

func decodeRange(args json.RawMessage) (rangeArgs, error) {
	var a rangeArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return a, fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	return a, nil
}

func (env Env) readFile(ctx context.Context, raw json.RawMessage) (string, error) {
	a, err := decodeRange(raw)
	if err != nil {
		return "", err
	}
	rel, path, err := env.secureJoin(env.RepoDir, a.Path)
	if err != nil {
		return "", err
	}
	fromMain := false
	if !fileExists(path) && !env.Worktree && dependencyPath(rel) && env.MainDir != "" {
		_, mainPath, mainErr := env.secureJoin(env.MainDir, a.Path)
		if mainErr == nil && fileExists(mainPath) {
			path = mainPath
			fromMain = true
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %s", rel, env.sanitize(err.Error()))
	}
	out, err := numberedHead(string(data), a.StartLine, a.EndLine)
	if err != nil {
		return "", err
	}
	if fromMain {
		out = "[read from the main working tree]\n" + out
	}
	return capOutput(out, env.OutputCap), nil
}

func (env Env) readBaseFile(ctx context.Context, raw json.RawMessage) (string, error) {
	a, err := decodeRange(raw)
	if err != nil {
		return "", err
	}
	rel, err := cleanRel(a.Path)
	if err != nil {
		return "", err
	}
	if env.Base == "" {
		return "", fmt.Errorf("no base version is available")
	}
	out, err := env.git(ctx, env.RepoDir, "show", env.Base+":"+rel)
	if err != nil {
		var ge *gitError
		if errors.As(err, &ge) {
			return "", fmt.Errorf("read base %s: %s", rel, ge.Output)
		}
		return "", err
	}
	numbered, err := numberedHead(out, a.StartLine, a.EndLine)
	if err != nil {
		return "", err
	}
	return capOutput(numbered, env.OutputCap), nil
}

func (env Env) grep(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Pattern    string `json:"pattern"`
		Glob       string `json:"glob"`
		MaxResults int    `json:"max_results"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	if a.MaxResults == 0 {
		a.MaxResults = 100
	}
	if a.MaxResults > 500 {
		a.MaxResults = 500
	}
	if a.Glob != "" && dependencyGlob(a.Glob) {
		return env.grepDependencyFiles(a.Glob, a.Pattern, a.MaxResults)
	}
	args := []string{"grep", "-n", "-E"}
	if env.Worktree {
		args = append(args, "--untracked")
	}
	args = append(args, "-e", a.Pattern, "--")
	if a.Glob != "" {
		args = append(args, ":(glob)"+a.Glob)
	}
	out, err := env.git(ctx, env.RepoDir, args...)
	if err != nil {
		var ge *gitError
		if errors.As(err, &ge) && ge.ExitCode == 1 {
			return "", nil
		}
		return "", err
	}
	lines := splitLines(out)
	sort.Strings(lines)
	truncated := false
	if len(lines) > a.MaxResults {
		lines = lines[:a.MaxResults]
		truncated = true
	}
	result := strings.Join(lines, "\n")
	if len(result) > 0 {
		result += "\n"
	}
	if truncated {
		result += fmt.Sprintf("[stopped after %d matches]\n", a.MaxResults)
	}
	return capOutput(result, env.OutputCap), nil
}

func (env Env) findFiles(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Glob string `json:"glob"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	if dependencyGlob(a.Glob) {
		return env.findDependencyFiles(a.Glob)
	}
	out, err := env.git(ctx, env.RepoDir, "ls-files", "--cached", "--others", "--exclude-standard", "--", ":(glob)"+a.Glob)
	if err != nil {
		return "", err
	}
	lines := splitLines(out)
	sort.Strings(lines)
	result := strings.Join(lines, "\n")
	if result != "" {
		result += "\n"
	}
	return capOutput(result, env.OutputCap), nil
}

func (env Env) gitLog(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Path string `json:"path"`
		Max  int    `json:"max"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	rel, err := cleanRel(a.Path)
	if err != nil {
		return "", err
	}
	if a.Max == 0 {
		a.Max = 20
	}
	out, err := env.git(ctx, env.RepoDir, "log", "--oneline", "-n", fmt.Sprint(a.Max), "--", rel)
	if err != nil {
		return "", err
	}
	return capOutput(out, env.OutputCap), nil
}

func (env Env) blame(ctx context.Context, raw json.RawMessage) (string, error) {
	var a rangeArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	rel, err := cleanRel(a.Path)
	if err != nil {
		return "", err
	}
	if a.StartLine < 1 || a.EndLine < a.StartLine {
		return "", fmt.Errorf("start_line and end_line must describe a valid range")
	}
	out, err := env.git(ctx, env.RepoDir, "blame", "-L", fmt.Sprintf("%d,%d", a.StartLine, a.EndLine), "--", rel)
	if err != nil {
		return "", err
	}
	return capOutput(out, env.OutputCap), nil
}
