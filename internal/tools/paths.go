package tools

import (
	"fmt"
	"os"
	pathpkg "path"
	"path/filepath"
	"strings"
)

func cleanRel(input string) (string, error) {
	if input == "" {
		return "", fmt.Errorf("path is required")
	}
	if strings.ContainsRune(input, 0) {
		return "", fmt.Errorf("path contains a NUL byte")
	}
	slashed := strings.ReplaceAll(input, "\\", "/")
	if filepath.IsAbs(input) || pathpkg.IsAbs(slashed) || len(slashed) > 1 && slashed[1] == ':' || strings.HasPrefix(slashed, "//") {
		return "", fmt.Errorf("path must be relative to the repository")
	}
	clean := pathpkg.Clean(slashed)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("path escapes the repository")
	}
	if deniedPath(clean) {
		return "", fmt.Errorf("access to %s is denied", clean)
	}
	return clean, nil
}

// repoRelative turns an absolute path that points inside the repository into
// a repository-relative path. It reports whether the conversion happened.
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

// relativeInside returns the path of target relative to root when the target
// lies inside the repository.
//
// The resolved paths are compared first, so that a link inside the
// repository that points outside of it stays outside. The directories are
// then compared by their identity, so that a repository that is reached
// through a link, or with a name that differs in its case, still holds the
// paths inside it.
func relativeInside(root, target string) (string, bool) {
	root = filepath.Clean(root)
	target = filepath.Clean(target)
	if resolvePath(root) == resolvePath(target) {
		return "", false
	}
	if rel, ok := relativeResolved(root, target); ok {
		return rel, true
	}
	return relativeByIdentity(root, target)
}

// relativeResolved compares the resolved forms of the two paths.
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

// relativeByIdentity compares the directories of the two paths by their
// identity. A path that reaches the repository through a link is inside it,
// even when the file system does not resolve the link.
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
	for {
		if info, err := os.Stat(dir); err == nil && os.SameFile(info, rootInfo) {
			return filepath.ToSlash(rest), true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
	}
}

// resolvePath resolves the longest existing prefix of a path and keeps the
// rest of it. A path that does not exist is compared with the repository
// through the part of it that does exist.
func resolvePath(path string) string {
	path = filepath.Clean(path)
	rest := ""
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			if rest == "" {
				return resolved
			}
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(path)
		if parent == path {
			return filepath.Join(path, rest)
		}
		rest = filepath.Join(filepath.Base(path), rest)
		path = parent
	}
}

// cleanPath normalizes a path argument. An absolute path inside the repository
// becomes repository-relative and every other path goes through cleanRel, so
// a path outside the repository is still rejected.
func (env Env) cleanPath(input string) (string, string, error) {
	if input == "" {
		return "", "", fmt.Errorf("path is required")
	}
	if strings.ContainsRune(input, 0) {
		return "", "", fmt.Errorf("path contains a NUL byte")
	}
	if rel, ok := env.repoRelative(input); ok {
		clean, err := cleanRel(rel)
		if err != nil {
			return "", "", err
		}
		// The original path is an absolute path of the machine and stays
		// out of the result, so that the model never learns the layout of
		// the file system.
		note := fmt.Sprintf("[adjusted: path -> %s]", clean)
		return clean, note, nil
	}
	clean, err := cleanRel(input)
	return clean, "", err
}

func deniedPath(p string) bool {
	p = strings.ToLower(strings.ReplaceAll(p, "\\", "/"))
	for _, seg := range strings.Split(p, "/") {
		if seg == ".git" || strings.HasPrefix(seg, ".env") || seg == ".npmrc" || seg == ".netrc" || strings.HasPrefix(seg, "id_rsa") {
			return true
		}
		if strings.HasSuffix(seg, ".pem") || strings.HasSuffix(seg, ".key") {
			return true
		}
	}
	return false
}

func (env Env) secureJoin(root, input string) (string, string, error) {
	rel, err := cleanRel(input)
	if err != nil {
		return "", "", err
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", "", err
	}
	rootResolved, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		rootResolved = rootAbs
	}
	candidate := filepath.Join(rootResolved, filepath.FromSlash(rel))
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		parent := filepath.Dir(candidate)
		resolvedParent, parentErr := filepath.EvalSymlinks(parent)
		if parentErr == nil {
			resolved = filepath.Join(resolvedParent, filepath.Base(candidate))
		} else {
			resolved = candidate
		}
	}
	relToRoot, err := filepath.Rel(rootResolved, resolved)
	if err != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("path escapes the repository")
	}
	return rel, resolved, nil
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

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
