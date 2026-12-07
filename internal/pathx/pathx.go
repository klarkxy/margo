// Package pathx provides path resolution helpers shared by the model-facing
// file tools and repository scanning code.
package pathx

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// EvalLinks resolves all symbolic links in path like filepath.EvalSymlinks,
// but additionally resolves Windows junctions and mount points. On Windows a
// directory junction Lstat's as ModeIrregular (not ModeSymlink) and
// filepath.EvalSymlinks returns it unchanged even though os.Readlink resolves
// it, so callers relying on EvalSymlinks alone misplace junction targets
// inside the repository. Returns an error when the path does not exist or an
// irregular component cannot be resolved, so callers can deny access.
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

// resolveIrregulars substitutes every ModeIrregular path component (Windows
// junctions and mount points) with its readlink target.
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
		return r == '/' || r == '\\' || os.IsPathSeparator(byte(r))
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
