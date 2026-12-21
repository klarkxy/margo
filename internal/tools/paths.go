package tools

import (
	"errors"
	"fmt"
	"os"
	pathpkg "path"
	"path/filepath"
	"strings"

	"github.com/klarkxy/margo/internal/pathx"
	"github.com/klarkxy/margo/internal/repopath"
)

type pathPolicyError struct {
	msg string
}

func (e *pathPolicyError) Error() string { return e.msg }

func policyErrorf(format string, args ...any) error {
	return &pathPolicyError{msg: fmt.Sprintf(format, args...)}
}

func isPolicyError(err error) bool {
	var pe *pathPolicyError
	return errors.As(err, &pe)
}

func cleanRel(input string) (string, error) {
	if input == "" {
		return "", policyErrorf("path is required")
	}
	if strings.ContainsRune(input, 0) {
		return "", policyErrorf("path contains a NUL byte")
	}
	if strings.ContainsAny(input, "\r\n") {
		return "", policyErrorf("path contains a newline")
	}
	slashed := strings.ReplaceAll(input, "\\", "/")
	if filepath.IsAbs(input) || pathpkg.IsAbs(slashed) || len(slashed) > 1 && slashed[1] == ':' || strings.HasPrefix(slashed, "//") {
		return "", policyErrorf("path must be relative to the repository")
	}
	clean := pathpkg.Clean(slashed)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", policyErrorf("path escapes the repository")
	}
	if deniedPath(clean) {
		return "", policyErrorf("access to %s is denied", clean)
	}
	return clean, nil
}

func (env Env) repoRelative(input string) (string, bool) {
	slashed := strings.ReplaceAll(input, "\\", "/")
	if !filepath.IsAbs(input) && !pathpkg.IsAbs(slashed) {
		return input, false
	}
	if env.RepoDir == "" {
		return input, false
	}
	rootAbs, err := filepath.Abs(env.RepoDir)
	if err != nil {
		return input, false
	}
	candidate := input
	if !filepath.IsAbs(input) {
		candidate = filepath.FromSlash(slashed)
	}
	rel, ok := relativeInside(rootAbs, candidate)
	if !ok {
		return input, false
	}
	return rel, true
}

func relativeInside(root, target string) (string, bool) {
	root = filepath.Clean(root)
	target = filepath.Clean(target)
	if resolvePath(root) == resolvePath(target) {
		return "", false
	}
	if rel, ok := relativeByIdentity(root, target); ok {
		return rel, true
	}
	return relativeResolved(root, target)
}

func relativeResolved(root, target string) (string, bool) {
	rel, err := filepath.Rel(resolvePath(root), resolvePath(target))
	if err != nil {
		return "", false
	}
	rel = filepath.ToSlash(rel)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || pathpkg.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

func relativeByIdentity(root, target string) (string, bool) {
	root = filepath.Clean(root)
	target = filepath.Clean(target)
	rootInfo, err := os.Stat(root)
	if err != nil {
		return "", false
	}
	if info, err := os.Stat(target); err == nil && os.SameFile(info, rootInfo) {
		return "", false
	}
	dir := filepath.Dir(target)
	if dir == target {
		return "", false
	}
	rest := filepath.Base(target)
	var rel string
	for {
		if info, err := os.Stat(dir); err == nil && os.SameFile(info, rootInfo) {
			rel = filepath.ToSlash(rest)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return rel, rel != ""
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
	}
}

func isPathSep(c, sep byte) bool {
	return c == '/' || c == sep
}

func splitRawSegments(s string, sep byte) []string {
	var segs []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || isPathSep(s[i], sep) {
			if i > start {
				seg := s[start:i]
				if seg != "." {
					segs = append(segs, seg)
				}
			}
			start = i + 1
		}
	}
	return segs
}

// anchorUnresolvedPath resolves a raw path or symlink target against cur
// without lexically collapsing ".." across unexpanded symlinks.
func anchorUnresolvedPath(cur, raw string, sep byte, volFn func(string) string) (string, []string) {
	vol := volFn(raw)
	rest := raw[len(vol):]
	rooted := len(rest) > 0 && isPathSep(rest[0], sep)

	var base string
	switch {
	case vol != "":
		if rooted || !strings.EqualFold(volFn(cur), vol) {
			base = vol + string(sep)
		} else {
			base = cur
		}
	case rooted:
		base = volFn(cur) + string(sep)
	default:
		base = cur
	}
	return base, splitRawSegments(rest, sep)
}

func resolvePathStrict(path string) (string, error) {
	const maxSymlinkDepth = 40

	vol := filepath.VolumeName(path)
	rest := path[len(vol):]
	rooted := len(rest) > 0 && isPathSep(rest[0], filepath.Separator)

	var cur string
	var queue []string
	switch {
	case vol != "" && rooted:
		cur, queue = anchorUnresolvedPath("", path, filepath.Separator, filepath.VolumeName)
	case vol == "" && rooted:
		initBase := ""
		if filepath.Separator == '\\' {
			if wd, err := os.Getwd(); err == nil {
				initBase = wd
			}
		}
		cur, queue = anchorUnresolvedPath(initBase, path, filepath.Separator, filepath.VolumeName)
	default:
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		wdBase, wdSegs := anchorUnresolvedPath("", wd, filepath.Separator, filepath.VolumeName)
		if vol != "" && !strings.EqualFold(filepath.VolumeName(wd), vol) {
			cur, queue = anchorUnresolvedPath("", path, filepath.Separator, filepath.VolumeName)
		} else {
			cur = wdBase
			queue = append(wdSegs, splitRawSegments(rest, filepath.Separator)...)
		}
	}

	hops := 0
	for len(queue) > 0 {
		seg := queue[0]
		queue = queue[1:]
		if seg == ".." {
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, seg)
		info, err := os.Lstat(next)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				cur = next
				continue
			}
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 || info.Mode()&os.ModeIrregular != 0 {
			hops++
			if hops > maxSymlinkDepth {
				return "", errors.New("too many levels of symbolic links")
			}
			linkTarget, rerr := os.Readlink(next)
			if rerr != nil {
				return "", rerr
			}
			newCur, targetSegs := anchorUnresolvedPath(cur, linkTarget, filepath.Separator, filepath.VolumeName)
			cur = newCur
			queue = append(targetSegs, queue...)
			continue
		}
		cur = next
	}

	return canonicalizeExistingPrefix(cur)
}

func canonicalizeExistingPrefix(path string) (string, error) {
	path = filepath.Clean(path)
	rest := ""
	for {
		resolved, err := pathx.EvalLinks(path)
		if err == nil {
			if rest == "" {
				return resolved, nil
			}
			return filepath.Join(resolved, rest), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(path)
		if parent == path {
			return filepath.Join(path, rest), nil
		}
		rest = filepath.Join(filepath.Base(path), rest)
		path = parent
	}
}

func resolvePath(path string) string {
	resolved, err := resolvePathStrict(path)
	if err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

func (env Env) cleanPath(input string) (string, string, error) {
	if input == "" {
		return "", "", policyErrorf("path is required")
	}
	if strings.ContainsRune(input, 0) {
		return "", "", policyErrorf("path contains a NUL byte")
	}
	if strings.ContainsAny(input, "\r\n") {
		return "", "", policyErrorf("path contains a newline")
	}
	if rel, ok := env.repoRelative(input); ok {
		clean, err := env.cleanRel(rel)
		if err != nil {
			return "", "", err
		}
		note := fmt.Sprintf("[adjusted: path -> %s]", clean)
		return clean, note, nil
	}
	clean, err := env.cleanRel(input)
	return clean, "", err
}

// AllowedSnapshotPath accepts only canonical, reviewable repository file names.
func AllowedSnapshotPath(rel string, sensitive []string) bool {
	clean, err := cleanRel(rel)
	if err != nil || rel != clean {
		return false
	}
	key := sensitivePathKey(rel)
	for _, p := range sensitive {
		if sensitivePathKey(p) == key {
			return false
		}
	}
	return true
}

func deniedPath(p string) bool {
	return repopath.Denied(p)
}

func sensitivePathKey(path string) string {
	return strings.ToLower(strings.ReplaceAll(path, "\\", "/"))
}

func (env Env) deniedPath(path string) bool {
	return deniedPath(path) || env.sensitive[sensitivePathKey(path)]
}

func (env Env) cleanRel(input string) (string, error) {
	rel, err := cleanRel(input)
	if err == nil && env.sensitive[sensitivePathKey(rel)] {
		return "", policyErrorf("access to %s is denied", rel)
	}
	return rel, err
}

func fileRoot(root string) (string, error) {
	if root == "" {
		return "", policyErrorf("no repository root is available")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", policyErrorf("invalid repository root")
	}
	return resolvePath(abs), nil
}

func (env Env) secureJoin(root, input string) (string, error) {
	rel, err := env.cleanRel(input)
	if err != nil {
		return "", err
	}
	target, err := resolvePathStrict(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return "", policyErrorf("failed to resolve path: %s", env.sanitize(err.Error()))
	}
	return env.allowedTarget(root, target)
}

func (env Env) allowedTarget(root, target string) (string, error) {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", policyErrorf("path escapes the repository")
	}
	if env.deniedPath(rel) {
		return "", policyErrorf("access to the resolved path is denied")
	}
	return target, nil
}

func dependencyPath(p string) bool {
	p = strings.ToLower(strings.ReplaceAll(p, "\\", "/"))
	for _, seg := range strings.Split(p, "/") {
		if seg == "node_modules" || seg == "vendor" {
			return true
		}
	}
	return false
}
