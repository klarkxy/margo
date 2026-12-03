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
	root, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		root = rootAbs
	}
	candidate := input
	if !filepath.IsAbs(input) {
		candidate = filepath.FromSlash(slashed)
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		resolved = candidate
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil {
		return input, false
	}
	rel = filepath.ToSlash(rel)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || pathpkg.IsAbs(rel) {
		return input, false
	}
	return rel, true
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
		note := fmt.Sprintf("[adjusted: path %s -> %s]", env.sanitize(input), clean)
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
