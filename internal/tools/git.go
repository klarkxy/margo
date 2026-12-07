package tools

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/perf"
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
	if len(cmd.Env) == 0 {
		cmd.Env = append(os.Environ(), "LC_ALL=C")
	} else {
		cmd.Env = append(cmd.Env, "LC_ALL=C")
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = perf.Run(ctx, cmd)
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
	end := trimIncompleteUTF8(s, cap)
	return s[:end] + "\n[output truncated]\n"
}

func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.TrimSuffix(text, "\n")
	return strings.Split(text, "\n")
}

// trimIncompleteUTF8 backs end off a split multi-byte UTF-8 character at the
// tail without scanning earlier bytes that may already be invalid UTF-8.
func trimIncompleteUTF8(s string, end int) int {
	if end <= 0 || end >= len(s) || utf8.RuneStart(s[end]) {
		return end
	}
	start := end - 1
	for start > 0 && end-start < utf8.UTFMax-1 && !utf8.RuneStart(s[start]) {
		start--
	}
	r, size := utf8.DecodeRuneInString(s[start:])
	if r != utf8.RuneError && start+size > end {
		return start
	}
	return end
}

// cutLines cuts text to at most budget bytes. The cut lands on a line
// boundary when one fits so that a line does not end in the middle.
func cutLines(text string, budget int) (string, bool) {
	if budget <= 0 {
		return "", text != ""
	}
	if len(text) <= budget {
		return text, false
	}
	end := trimIncompleteUTF8(text, budget)
	idx := strings.LastIndexByte(text[:end], '\n')
	if idx < 0 {
		if budget == 1 {
			return "\n", true
		}
		lineBudget := budget - 1
		end = trimIncompleteUTF8(text, lineBudget)
		return text[:end] + "\n", true
	}
	return text[:idx+1], true
}
