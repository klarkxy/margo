package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/klarkxy/margo/internal/codefs"
)

const (
	baseFindNotice       = "[base revision: paths are base-side, not head paths]"
	baseGrepNotice       = "[base revision: paths and line numbers are base-side, not head lines]"
	maxBaseTreePathArgs  = 200
	maxBaseTreePathBytes = 12 * 1024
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
	if env.Base != "" {
		return env.Base
	}
	if env.FS != nil {
		return env.FS.Identity().Base
	}
	return ""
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
// When allowEmpty is true (grep), an empty glob means no path filter. Non-empty
// globs that collapse to empty (such as "." or "./") are rejected consistently
// across both find_files and grep.
func (env Env) normalizeBaseGlob(glob string, allowEmpty bool) (string, error) {
	if strings.ContainsRune(glob, 0) {
		return "", policyErrorf("glob contains a NUL byte")
	}
	if strings.ContainsAny(glob, "\r\n") {
		return "", policyErrorf("glob contains a newline")
	}
	if glob == "" {
		if allowEmpty {
			return "", nil
		}
		return "", policyErrorf("glob is required")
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
		return "", policyErrorf("glob must match repository files (use **/* for all files)")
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

func findGitTreeFiles(ctx context.Context, env Env, rev, glob string) ([]string, error) {
	if rev == "" {
		return nil, fmt.Errorf("no base version is available")
	}
	blobs, err := env.treeBlobs(ctx, rev, true)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, blob := range blobs {
		if codefs.MatchGlobSegments(glob, blob.path) {
			files = append(files, blob.path)
		}
	}
	return files, nil
}

func (b *localBackend) FindBaseFiles(ctx context.Context, glob string) ([]string, error) {
	return findGitTreeFiles(ctx, b.env, b.env.Base, glob)
}

func (b *localBackend) GrepBase(ctx context.Context, o GrepRequest) ([]GrepMatch, error) {
	if b.env.Base == "" {
		return nil, fmt.Errorf("no base version is available")
	}
	return grepGitTree(ctx, b.env, b.env.Base, o)
}

func grepGitTree(ctx context.Context, env Env, rev string, o GrepRequest) ([]GrepMatch, error) {
	baseEnv := env.withSensitivePaths()
	baseEnv.Worktree = false

	args := []string{"-c", "core.quotePath=false", "-c", "color.ui=false", "-c", "color.grep=false", "grep", "--no-color", "-z", "-n", "-E"}
	if o.Mode == "" || o.Mode == "content" {
		args = append(args, "--column")
	}
	if o.IgnoreCase {
		args = append(args, "-i")
	}
	if o.Context > 0 {
		args = append(args, "-C", strconv.Itoa(o.Context))
	}
	switch o.Mode {
	case "files":
		args = append(args, "-l")
	case "count":
		args = append(args, "-c")
	}
	args = append(args, "-e", o.Pattern, rev, "--")
	if o.Glob != "" {
		args = append(args, ":(glob)"+o.Glob)
	}
	for _, path := range baseEnv.SensitivePaths {
		args = append(args, ":(exclude,literal,icase)"+path)
	}
	out, err := baseEnv.cachedGit(ctx, sharedSearch, rev, args...)
	if err != nil {
		var ge *gitError
		if !errors.As(err, &ge) || ge.ExitCode != 1 {
			return nil, formatGrepError(err, o.Pattern)
		}
		return nil, nil
	}
	matches := parseTreeGrepOutput(baseEnv, rev, out, o)
	if len(matches) == 0 {
		return nil, nil
	}
	return filterRegularTreeMatches(ctx, baseEnv, rev, matches)
}

func parseTreeGrepOutput(env Env, rev, out string, o GrepRequest) []GrepMatch {
	revPrefix := rev + ":"
	binPrefix := binaryMatchPrefix + revPrefix
	var matches []GrepMatch
	switch o.Mode {
	case "files":
		for entry := range strings.SplitSeq(out, "\x00") {
			if entry == "" {
				continue
			}
			path, ok := strings.CutPrefix(entry, revPrefix)
			if !ok || path == "" || env.deniedPath(path) {
				continue
			}
			matches = append(matches, GrepMatch{Path: path, IsHit: true})
		}
	case "count":
		seen := map[string]int{}
		var order []string
		add := func(path string, n int, replace bool) {
			if path == "" || env.deniedPath(path) {
				return
			}
			if prev, ok := seen[path]; ok {
				if replace || n > prev {
					seen[path] = n
				}
				return
			}
			seen[path] = n
			order = append(order, path)
		}
		for _, line := range splitLines(out) {
			if head, countStr, ok := strings.Cut(line, "\x00"); ok {
				path, hasRev := strings.CutPrefix(head, revPrefix)
				if !hasRev {
					continue
				}
				n, err := strconv.Atoi(countStr)
				if err != nil {
					continue
				}
				add(path, n, true)
				continue
			}
			if strings.HasPrefix(line, binPrefix) && strings.HasSuffix(line, binaryMatchSuffix) {
				path := line[len(binPrefix) : len(line)-len(binaryMatchSuffix)]
				add(path, 1, false)
			}
		}
		sort.Strings(order)
		for _, p := range order {
			matches = append(matches, GrepMatch{Path: p, IsHit: true, Count: seen[p]})
		}
	default:
		for _, raw := range splitLines(out) {
			if raw == "" || raw == "--" {
				continue
			}
			if head, rest, ok := strings.Cut(raw, "\x00"); ok {
				path, hasRev := strings.CutPrefix(head, revPrefix)
				if !hasRev || path == "" || env.deniedPath(path) {
					continue
				}
				lineStr, afterLine, ok := strings.Cut(rest, "\x00")
				if !ok {
					continue
				}
				lineNo, err := strconv.Atoi(lineStr)
				if err != nil {
					continue
				}
				if o.Context == 0 {
					colStr, text, ok := strings.Cut(afterLine, "\x00")
					if !ok {
						continue
					}
					col, err := strconv.Atoi(colStr)
					if err != nil || col < 1 {
						continue
					}
					matches = append(matches, GrepMatch{Path: path, Line: lineNo, Column: col, Text: text, IsHit: true})
					continue
				}
				if colStr, text, ok := strings.Cut(afterLine, "\x00"); ok {
					if col, err := strconv.Atoi(colStr); err == nil && col >= 1 {
						matches = append(matches, GrepMatch{Path: path, Line: lineNo, Column: col, Text: text, IsHit: true})
						continue
					}
				}
				matches = append(matches, GrepMatch{Path: path, Line: lineNo, Text: afterLine, IsHit: false})
				continue
			}
			if strings.HasPrefix(raw, binPrefix) && strings.HasSuffix(raw, binaryMatchSuffix) {
				path := raw[len(binPrefix) : len(raw)-len(binaryMatchSuffix)]
				if path == "" || env.deniedPath(path) {
					continue
				}
				matches = append(matches, GrepMatch{Path: path, Line: 1, Text: "[binary file matches]", Binary: true, IsHit: true})
			}
		}
	}
	return matches
}

func useFullBaseTree(paths []string) bool {
	if len(paths) > maxBaseTreePathArgs {
		return true
	}
	totalBytes := 0
	for _, p := range paths {
		totalBytes += len(p) + 4
		if totalBytes > maxBaseTreePathBytes {
			return true
		}
	}
	return false
}

func filterRegularTreeMatches(ctx context.Context, env Env, rev string, matches []GrepMatch) ([]GrepMatch, error) {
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
	var blobs []dependencyFile
	var err error
	if useFullBaseTree(paths) {
		blobs, err = env.treeBlobs(ctx, rev, true)
	} else {
		blobs, err = env.treeBlobs(ctx, rev, false, paths...)
	}
	if err != nil {
		return nil, err
	}
	for _, blob := range blobs {
		regular[blob.path] = true
	}
	kept := make([]GrepMatch, 0, len(matches))
	for _, m := range matches {
		if regular[m.Path] {
			kept = append(kept, m)
		}
	}
	return kept, nil
}

func (env Env) queryBaseFiles(ctx context.Context, glob string) ([]string, error) {
	env = env.withSensitivePaths()
	if env.baseRevision() == "" {
		return nil, fmt.Errorf("no base version is available")
	}
	cleanGlob, err := env.normalizeBaseGlob(glob, false)
	if err != nil {
		return nil, err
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
