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

// Only a real exit status 1 means "no matches" to git grep. A process
// that never started or was killed must not populate the search cache.
func gitExitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func (env Env) git(ctx context.Context, dir string, args ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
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
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(out)
		}
		if msg == "" {
			msg = err.Error()
		}
		return out, &gitError{ExitCode: gitExitCode(err), Output: env.sanitize(msg)}
	}
	return out, nil
}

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
	const suffix = "\n[output truncated]\n"
	if cap > len(suffix) {
		cap -= len(suffix)
	}
	return s[:trimIncompleteUTF8(s, cap)] + suffix
}

func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	// Keep views into the original blob even for CRLF. A final bare CR
	// without a newline is part of the last line.
	text, terminated := strings.CutSuffix(text, "\n")
	lines := strings.Split(text, "\n")
	if strings.Contains(text, "\r") {
		n := len(lines)
		if !terminated {
			n--
		}
		for i := range n {
			lines[i] = strings.TrimSuffix(lines[i], "\r")
		}
	}
	return lines
}

func trimIncompleteUTF8(s string, end int) int {
	if end <= 0 || end >= len(s) || utf8.RuneStart(s[end]) {
		return end
	}
	start := end - 1
	for start > 0 && end-start < utf8.UTFMax-1 && !utf8.RuneStart(s[start]) {
		start--
	}
	r, size := utf8.DecodeRuneInString(s[start:])
	if (r != utf8.RuneError || size > 1) && start+size > end {
		return start
	}
	return end
}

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
