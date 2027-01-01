package pathx

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// On Windows a directory junction Lstat's as ModeIrregular (not ModeSymlink)
// and filepath.EvalSymlinks returns it unchanged even though os.Readlink
// resolves it.
func EvalLinks(path string) (string, error) {
	for depth := 0; depth < 16; depth++ {
		p, err := resolveIrregulars(path)
		if err != nil {
			return "", err
		}
		p, err = filepath.EvalSymlinks(p)
		if err != nil {
			return "", err
		}
		if p == path {
			return p, nil
		}
		path = p
	}
	return "", fmt.Errorf("EvalLinks: too many levels of links")
}

func resolveIrregulars(path string) (string, error) {
	var err error
	for depth := 0; depth < 255; depth++ {
		var resolved bool
		path, resolved, err = resolveOneIrregular(path)
		if err != nil {
			return "", err
		}
		if !resolved {
			return path, nil
		}
	}
	return "", fmt.Errorf("resolveIrregulars: too many levels of links")
}

func resolveOneIrregular(path string) (string, bool, error) {
	vol := filepath.VolumeName(path)
	rest := path[len(vol):]
	prefix := vol
	if len(rest) > 0 && os.IsPathSeparator(rest[0]) {
		prefix += string(filepath.Separator)
		rest = rest[1:]
	}
	cur := prefix
	if cur == "" {
		cur = "."
	}
	comps := strings.FieldsFunc(rest, func(r rune) bool {
		return r == '/' || (filepath.Separator == '\\' && r == '\\')
	})
	for i, comp := range comps {
		cur = filepath.Join(cur, comp)
		info, err := os.Lstat(cur)
		if err != nil {
			return "", false, err
		}
		if info.Mode()&os.ModeIrregular == 0 {
			continue
		}
		target, err := os.Readlink(cur)
		if err != nil {
			return "", false, fmt.Errorf("resolve link component: %w", err)
		}
		next := target
		if !filepath.IsAbs(next) {
			next = filepath.Join(filepath.Dir(cur), next)
		}
		for _, tail := range comps[i+1:] {
			next = filepath.Join(next, tail)
		}
		return next, true, nil
	}
	return path, false, nil
}

// Canonicalize converts path to an absolute, cleaned path, resolving symlinks,
// Windows directory junctions, and 8.3 short names on the deepest existing
// ancestor and reattaching any nonexistent trailing segments with their
// original casing.
func Canonicalize(path string) (string, error) {
	if path == "" || strings.ContainsRune(path, 0) {
		return "", fmt.Errorf("invalid path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	cur := filepath.Clean(abs)
	var tail []string
	for hops := 0; hops < 16; {
		resolved, err := EvalLinks(cur)
		if err == nil {
			return joinResolvedTail(filepath.Clean(resolved), tail), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		// Follow dangling symlinks or Windows directory junctions so links
		// pointing into a nonexistent descendant are resolved to their target.
		if info, lerr := os.Lstat(cur); lerr == nil && info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			target, rerr := os.Readlink(cur)
			if rerr != nil {
				return "", rerr
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(cur), target)
			}
			cur = filepath.Clean(target)
			hops++
			continue
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return joinResolvedTail(cur, tail), nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
	return "", fmt.Errorf("Canonicalize: too many levels of links")
}

func joinResolvedTail(base string, reversedTail []string) string {
	if len(reversedTail) == 0 {
		return base
	}
	parts := make([]string, 0, 1+len(reversedTail))
	parts = append(parts, base)
	for i := len(reversedTail) - 1; i >= 0; i-- {
		parts = append(parts, reversedTail[i])
	}
	return filepath.Clean(filepath.Join(parts...))
}

// RelWithin reports whether target is equal to or contained within base after
// canonicalizing both paths. When true, it returns the relative path from base
// to target ("." when equal) while preserving the original casing of target's
// relative suffix.
func RelWithin(base, target string) (string, bool) {
	canonBase, err := Canonicalize(base)
	if err != nil {
		return "", false
	}
	canonTarget, err := Canonicalize(target)
	if err != nil {
		return "", false
	}
	return relWithinCanonical(canonBase, canonTarget, runtime.GOOS == "windows")
}

// IsWithin reports whether target is equal to or contained within base after
// canonicalizing both paths.
func IsWithin(base, target string) bool {
	_, ok := RelWithin(base, target)
	return ok
}

func relWithinCanonical(base, target string, caseInsensitive bool) (string, bool) {
	base = filepath.Clean(base)
	target = filepath.Clean(target)
	if !filepath.IsAbs(base) || !filepath.IsAbs(target) {
		return "", false
	}
	baseVol, baseSegs := splitAbsPath(base)
	targetVol, targetSegs := splitAbsPath(target)
	if !equalSegment(baseVol, targetVol, caseInsensitive) {
		return "", false
	}
	if len(targetSegs) < len(baseSegs) {
		return "", false
	}
	for i := range baseSegs {
		if !equalSegment(baseSegs[i], targetSegs[i], caseInsensitive) {
			return "", false
		}
	}
	if len(targetSegs) == len(baseSegs) {
		return ".", true
	}
	rel := filepath.Join(targetSegs[len(baseSegs):]...)
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

func splitAbsPath(p string) (string, []string) {
	vol := filepath.VolumeName(p)
	rest := p[len(vol):]
	segs := strings.FieldsFunc(rest, func(r rune) bool {
		return r == '/' || (filepath.Separator == '\\' && r == '\\')
	})
	return vol, segs
}

func equalSegment(a, b string, caseInsensitive bool) bool {
	if caseInsensitive {
		return strings.EqualFold(a, b)
	}
	return a == b
}
