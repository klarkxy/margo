package tools

import (
	"bytes"
	"context"
	"strings"

	"github.com/klarkxy/margo/internal/diff"
)

func numberedDiffFile(f *diff.File, hunkIndexes []int) string {
	var b strings.Builder
	diff.AppendNumberedFile(&b, f, hunkIndexes)
	return b.String()
}

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (w *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if w.limit > 0 {
		rem := w.limit - w.buf.Len()
		if rem <= 0 {
			w.truncated = true
			return n, nil
		}
		if len(p) > rem {
			p = p[:rem]
			w.truncated = true
		}
	}
	_, _ = w.buf.Write(p)
	return n, nil
}

func (w *limitedBuffer) String() string {
	s := strings.TrimSpace(w.buf.String())
	if w.truncated && s != "" {
		return s + "\n[stderr truncated]"
	}
	return s
}

func (env Env) findDependencyFiles(ctx context.Context, glob string) (string, error) {
	res, err := env.dependencyFiles(ctx, glob)
	if err != nil {
		return "", err
	}
	return env.renderDependencyFiles(res), nil
}

func (env Env) grepDependencyFiles(ctx context.Context, o grepOptions, notes []string) (string, error) {
	result, err := env.queryDependencyGrep(ctx, o, notes)
	if err != nil {
		return "", err
	}
	return result.render(o, env.cap()), nil
}

func (env Env) preloadBaseFiles(ctx context.Context, rels []string) map[string]error {
	return preloadGitBase(ctx, env.RepoDir, env.Base, rels, false, env.cache, nil)
}
