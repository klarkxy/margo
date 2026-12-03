package tools

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/gitx"
)

type gitError struct {
	ExitCode int
	Output   string
}

func (e *gitError) Error() string { return e.Output }

func (env Env) git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd, err := gitx.Command(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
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

// sanitize replaces the paths of the machine that the result must not show.
func (env Env) sanitize(s string) string {
	for _, root := range []string{env.RepoDir, env.MainDir} {
		if root == "" {
			continue
		}
		abs, err := filepath.Abs(root)
		if err != nil {
			abs = root
		}
		forms := []string{
			filepath.Clean(root),
			filepath.ToSlash(filepath.Clean(root)),
			filepath.Clean(abs),
			filepath.ToSlash(filepath.Clean(abs)),
			resolvePath(abs),
		}
		for _, form := range forms {
			if form == "" || form == "." {
				continue
			}
			s = strings.ReplaceAll(s, form, "[repo]")
		}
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

// cutLines cuts text to at most budget bytes. The cut lands on a line
// boundary so that a line never ends in the middle.
func cutLines(text string, budget int) (string, bool) {
	if budget <= 0 {
		return "", text != ""
	}
	if len(text) <= budget {
		return text, false
	}
	end := budget
	for end > 0 && !utf8.ValidString(text[:end]) {
		end--
	}
	idx := strings.LastIndexByte(text[:end], '\n')
	if idx < 0 {
		return "", true
	}
	return text[:idx+1], true
}
