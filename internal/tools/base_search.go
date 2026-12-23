package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/klarkxy/margo/internal/layerfs"
)

const (
	baseFindNotice = "[base revision: paths are base-side, not head paths]"
	baseGrepNotice = "[base revision: paths and line numbers are base-side, not head lines]"
)

type findArgs struct {
	Glob string `json:"glob"`
	Base bool   `json:"base"`
}

func parseFindArgs(raw json.RawMessage) (findArgs, error) {
	var a findArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return findArgs{}, fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	return a, nil
}

func (env Env) baseRevision() string {
	if env.Snapshot != nil {
		return env.Snapshot.BaseSHA
	}
	return env.Base
}

func baseFindPrefix(baseRev string) string {
	return "SIDE: base\nREVISION: " + baseRev + "\n" + baseFindNotice + "\n"
}

func prependBaseGrepNotes(baseRev string, notes []string) []string {
	prefix := make([]string, 0, 3+len(notes))
	prefix = append(prefix, "SIDE: base", "REVISION: "+baseRev, baseGrepNotice)
	return append(prefix, notes...)
}

// normalizeBaseGlob validates a repo-relative glob for base-snapshot search and
// blocks traversal, pathspec magic injection, and denied/sensitive literal prefixes.
func (env Env) normalizeBaseGlob(glob string) (string, error) {
	if strings.ContainsRune(glob, 0) {
		return "", policyErrorf("glob contains a NUL byte")
	}
	if strings.ContainsAny(glob, "\r\n") {
		return "", policyErrorf("glob contains a newline")
	}
	if glob == "" {
		return "", nil
	}
	slashed := strings.ReplaceAll(glob, "\\", "/")
	if strings.HasPrefix(slashed, "/") || (len(slashed) > 1 && slashed[1] == ':') {
		return "", policyErrorf("glob must be relative to the repository")
	}
	if strings.HasPrefix(slashed, ":(") {
		return "", policyErrorf("glob must not use git pathspec magic")
	}
	rawParts := strings.Split(slashed, "/")
	parts := make([]string, 0, len(rawParts))
	for _, seg := range rawParts {
		if seg == ".." {
			return "", policyErrorf("glob escapes the repository")
		}
		if seg == "" || seg == "." {
			continue
		}
		parts = append(parts, seg)
	}
	if len(parts) == 0 {
		return "", nil
	}
	normalized := strings.Join(parts, "/")
	if strings.HasPrefix(normalized, ":(") {
		return "", policyErrorf("glob must not use git pathspec magic")
	}
	literal := make([]string, 0, len(parts))
	for _, seg := range parts {
		if strings.ContainsAny(seg, "*?[") {
			break
		}
		literal = append(literal, seg)
	}
	if len(literal) > 0 {
		if _, err := env.cleanRel(strings.Join(literal, "/")); err != nil {
			return "", err
		}
	}
	return normalized, nil
}

func (env worktreeBackend) FindBaseFiles(ctx context.Context, glob string) ([]string, error) {
	if env.Base == "" {
		return nil, fmt.Errorf("no base version is available")
	}
	blobs, err := env.treeBlobs(ctx, env.Base, true)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, blob := range blobs {
		if matchGlobSegments(glob, blob.path) {
			files = append(files, blob.path)
		}
	}
	return files, nil
}

func (env worktreeBackend) GrepBase(ctx context.Context, o GrepRequest) ([]GrepMatch, error) {
	if env.Base == "" {
		return nil, fmt.Errorf("no base version is available")
	}
	baseBackend := worktreeBackend{Env: env.Env, rev: env.Base}
	baseBackend.Worktree = false
	matches, err := baseBackend.Grep(ctx, o)
	if err != nil || len(matches) == 0 {
		return matches, err
	}
	return baseBackend.filterRegularBaseMatches(ctx, matches)
}

func (env worktreeBackend) filterRegularBaseMatches(ctx context.Context, matches []GrepMatch) ([]GrepMatch, error) {
	seen := make(map[string]bool, len(matches))
	paths := make([]string, 0, len(matches))
	for _, m := range matches {
		if m.Path == "" || seen[m.Path] {
			continue
		}
		seen[m.Path] = true
		paths = append(paths, m.Path)
	}
	if len(paths) == 0 {
		return nil, nil
	}
	regular := make(map[string]bool, len(paths))
	if len(paths) > 200 {
		blobs, err := env.treeBlobs(ctx, env.rev, true)
		if err != nil {
			return nil, err
		}
		for _, blob := range blobs {
			regular[blob.path] = true
		}
	} else {
		blobs, err := env.treeBlobs(ctx, env.rev, false, paths...)
		if err != nil {
			return nil, err
		}
		for _, blob := range blobs {
			regular[blob.path] = true
		}
	}
	kept := make([]GrepMatch, 0, len(matches))
	for _, m := range matches {
		if regular[m.Path] {
			kept = append(kept, m)
		}
	}
	return kept, nil
}

func (b layerfsBackend) fallbackBase(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if b.Snapshot.Backend == "layerfs-strict" {
		if !layerfs.IsCode(err, "NotFound") && !layerfs.IsCode(err, "InvalidInput") {
			b.Snapshot.Fail(err)
		}
		return false
	}
	if !layerfs.IsCode(err, "NotFound") {
		level := slog.LevelDebug
		if b.Snapshot.Backend == "layerfs" {
			level = slog.LevelWarn
		}
		slog.Log(ctx, level, "LayerFS tool unavailable, reading Git commit")
	}
	return b.RepoDir != "" && b.Base != ""
}

func (b layerfsBackend) FindBaseFiles(ctx context.Context, glob string) ([]string, error) {
	if b.Snapshot.BaseSHA == "" {
		return nil, fmt.Errorf("no base version is available")
	}
	var files []string
	err := b.pages(ctx, b.args("glob", glob, true), func(row layerRow) bool {
		if row.Type == "file" && matchGlobSegments(glob, row.Path) {
			files = append(files, row.Path)
		}
		return true
	})
	if err == nil || !b.fallbackBase(ctx, err) {
		return files, err
	}
	return b.worktreeBackend.FindBaseFiles(ctx, glob)
}

func (b layerfsBackend) GrepBase(ctx context.Context, o GrepRequest) ([]GrepMatch, error) {
	if b.Snapshot.BaseSHA == "" {
		return nil, fmt.Errorf("no base version is available")
	}
	args := append(b.args("grep", o.Pattern, true), "--detail")
	if o.Glob != "" {
		args = append(args, "--include", o.Glob)
	}
	if o.IgnoreCase {
		args = append(args, "-i")
	}
	if o.Context > 0 {
		args = append(args, "-C", strconv.Itoa(o.Context))
	}
	switch o.Mode {
	case "files":
		args = append(args, "--files-only")
	case "count":
		args = append(args, "--count")
	}
	var matches []GrepMatch
	type key struct {
		path string
		line int
	}
	seen := map[key]int{}
	err := b.pages(ctx, args, func(row layerRow) bool {
		if row.Path == "" || o.Glob != "" && !matchGlobSegments(o.Glob, row.Path) {
			return true
		}
		m := GrepMatch{Path: row.Path, Line: row.Line, Text: row.Text, IsHit: !row.Context, Binary: row.Binary, Count: row.Count}
		if m.Binary {
			m.Line = 1
		}
		k := key{m.Path, m.Line}
		if i, ok := seen[k]; ok {
			if m.IsHit {
				matches[i] = m
			}
			return true
		}
		seen[k] = len(matches)
		matches = append(matches, m)
		return true
	})
	if err != nil && (err == errSkippedBinary || b.fallbackBase(ctx, err)) {
		return b.worktreeBackend.GrepBase(ctx, o)
	}
	return matches, err
}

func (env Env) queryBaseFiles(ctx context.Context, glob string) ([]string, error) {
	env = env.withSensitivePaths()
	if env.baseRevision() == "" {
		return nil, fmt.Errorf("no base version is available")
	}
	cleanGlob, err := env.normalizeBaseGlob(glob)
	if err != nil {
		return nil, err
	}
	if cleanGlob == "" {
		return nil, ctx.Err()
	}
	lines, err := env.backend().FindBaseFiles(ctx, cleanGlob)
	if err != nil {
		return nil, err
	}
	lines = env.filterAllowedPaths(lines)
	slices.Sort(lines)
	lines = slices.Compact(lines)
	return lines, ctx.Err()
}
