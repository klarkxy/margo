package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

type gitError struct {
	ExitCode int
	Output   string
}

func (e *gitError) Error() string { return e.Output }

func (env Env) git(ctx context.Context, dir string, args ...string) (string, error) {
	all := []string{"-c", "core.quotepath=off", "-C", dir}
	all = append(all, args...)
	cmd := exec.CommandContext(ctx, "git", all...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	out := stdout.String()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(out)
		}
		code := 1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		}
		return out, &gitError{ExitCode: code, Output: env.sanitize(msg)}
	}
	return out, nil
}

func (env Env) sanitize(s string) string {
	for _, root := range []string{env.RepoDir, env.MainDir} {
		if root == "" {
			continue
		}
		s = strings.ReplaceAll(s, filepath.Clean(root), "[repo]")
		s = strings.ReplaceAll(s, filepath.ToSlash(filepath.Clean(root)), "[repo]")
	}
	return s
}

func capOutput(s string, cap int) string {
	if cap <= 0 {
		cap = 20000
	}
	if len(s) <= cap {
		return s
	}
	end := cap
	for end > 0 && !utf8.ValidString(s[:end]) {
		end--
	}
	return s[:end] + "\n[output truncated]\n"
}

func splitLines(text string) []string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func numberedRange(text string, start, end int) (string, error) {
	if start < 1 || end < 1 {
		return "", fmt.Errorf("start_line and end_line must be positive")
	}
	if end < start {
		return "", fmt.Errorf("end_line must be greater than or equal to start_line")
	}
	lines := splitLines(text)
	if len(lines) == 0 {
		return "", nil
	}
	if start > len(lines) {
		return "", fmt.Errorf("start_line %d is beyond the end of the file (%d lines)", start, len(lines))
	}
	if end > len(lines) {
		end = len(lines)
	}
	var b strings.Builder
	for i := start; i <= end; i++ {
		fmt.Fprintf(&b, "%5d  %s\n", i, lines[i-1])
	}
	return b.String(), nil
}

func numberedHead(text string, start, end int) (string, error) {
	if start != 0 || end != 0 {
		return numberedRange(text, start, end)
	}
	lines := splitLines(text)
	if len(lines) > 2000 {
		lines = lines[:2000]
	}
	var b strings.Builder
	for i, line := range lines {
		fmt.Fprintf(&b, "%5d  %s\n", i+1, line)
	}
	if len(splitLines(text)) > 2000 {
		b.WriteString("[file continues; use start_line and end_line to read further]\n")
	}
	return b.String(), nil
}
