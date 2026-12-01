package tools

import (
	"bufio"
	"fmt"
	"os"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const walkEntryCap = 200000

func dependencyGlob(glob string) bool {
	for _, part := range strings.Split(strings.ReplaceAll(glob, "\\", "/"), "/") {
		if strings.ContainsAny(part, "*?") {
			break
		}
		if part == "node_modules" || part == "vendor" {
			return true
		}
	}
	return false
}

func dependencyRoot(glob string) string {
	first, _, _ := strings.Cut(strings.ReplaceAll(glob, "\\", "/"), "/")
	return first
}

func matchGlobSegments(pattern, name string) bool {
	pp := strings.Split(strings.ReplaceAll(pattern, "\\", "/"), "/")
	np := strings.Split(strings.ReplaceAll(name, "\\", "/"), "/")
	var match func(pi, ni int) bool
	match = func(pi, ni int) bool {
		if pi == len(pp) {
			return ni == len(np)
		}
		if pp[pi] == "**" {
			for skip := 0; ni+skip <= len(np); skip++ {
				if match(pi+1, ni+skip) {
					return true
				}
			}
			return false
		}
		if ni == len(np) {
			return false
		}
		ok, err := pathpkg.Match(pp[pi], np[ni])
		return err == nil && ok && match(pi+1, ni+1)
	}
	return match(0, 0)
}

type depWalkResult struct {
	files []string
	main  bool
	hit   bool
}

func (env Env) dependencyFiles(glob string) (depWalkResult, error) {
	cleanGlob := strings.ReplaceAll(glob, "\\", "/")
	parts := strings.Split(cleanGlob, "/")
	literal := make([]string, 0, len(parts))
	for _, part := range parts {
		if strings.ContainsAny(part, "*?") {
			break
		}
		literal = append(literal, part)
	}
	if len(literal) == 0 {
		literal = append(literal, dependencyRoot(glob))
	}
	prefix := strings.Join(literal, "/")
	rootBase := env.RepoDir
	main := false
	root := filepath.Join(rootBase, filepath.FromSlash(prefix))
	if st, err := os.Stat(root); (err != nil || !st.IsDir()) && !env.Worktree && env.MainDir != "" {
		alt := filepath.Join(env.MainDir, filepath.FromSlash(prefix))
		if st, err := os.Stat(alt); err == nil && st.IsDir() {
			root = alt
			rootBase = env.MainDir
			main = true
		}
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return depWalkResult{}, err
	}
	rootResolved, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return depWalkResult{}, nil
	}
	baseResolved, err := filepath.EvalSymlinks(rootBase)
	if err != nil {
		baseResolved = rootBase
	}
	var out depWalkResult
	out.main = main
	count := 0
	active := map[string]bool{}
	var walk func(dir, logicalDir string) error
	walk = func(dir, logicalDir string) error {
		if count >= walkEntryCap {
			out.hit = true
			return nil
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil
		}
		for _, entry := range entries {
			if count >= walkEntryCap {
				out.hit = true
				return nil
			}
			count++
			full := filepath.Join(dir, entry.Name())
			logical := filepath.Join(logicalDir, entry.Name())
			relRoot, relErr := filepath.Rel(rootResolved, logical)
			if relErr != nil {
				continue
			}
			rel := filepath.ToSlash(filepath.Join(filepath.FromSlash(prefix), relRoot))
			if deniedPath(rel) {
				continue
			}
			info, infoErr := entry.Info()
			if infoErr != nil {
				continue
			}
			mode := info.Mode()
			if mode&(os.ModeSymlink|os.ModeIrregular) != 0 {
				resolved, err := filepath.EvalSymlinks(full)
				if err != nil {
					continue
				}
				inside, err := filepath.Rel(baseResolved, resolved)
				if err != nil || inside == ".." || strings.HasPrefix(inside, ".."+string(filepath.Separator)) || filepath.IsAbs(inside) || deniedPath(filepath.ToSlash(inside)) {
					continue
				}
				st, err := os.Stat(resolved)
				if err != nil {
					continue
				}
				if st.IsDir() {
					if active[resolved] {
						continue
					}
					active[resolved] = true
					err := walk(resolved, logical)
					delete(active, resolved)
					if err != nil {
						return err
					}
					continue
				}
				if !st.Mode().IsRegular() {
					continue
				}
			} else if info.IsDir() {
				if err := walk(full, logical); err != nil {
					return err
				}
				continue
			} else if !mode.IsRegular() {
				continue
			}
			if matchGlobSegments(glob, rel) {
				out.files = append(out.files, rel)
			}
		}
		return nil
	}
	if err := walk(rootResolved, rootResolved); err != nil {
		return out, err
	}
	sort.Strings(out.files)
	return out, nil
}

func (env Env) findDependencyFiles(glob string) (string, error) {
	res, err := env.dependencyFiles(glob)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if res.main {
		b.WriteString("[read from the main working tree]\n")
	}
	for _, p := range res.files {
		b.WriteString(p + "\n")
	}
	if res.hit {
		b.WriteString(fmt.Sprintf("[stopped after %d entries]\n", walkEntryCap))
	}
	return capOutput(b.String(), env.OutputCap), nil
}

func (env Env) grepDependencyFiles(glob, pattern string, maxResults int) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", fmt.Errorf("invalid regular expression: %v", err)
	}
	res, err := env.dependencyFiles(glob)
	if err != nil {
		return "", err
	}
	rootBase := env.RepoDir
	if res.main {
		rootBase = env.MainDir
	}
	var lines []string
	for _, rel := range res.files {
		full := filepath.Join(rootBase, filepath.FromSlash(rel))
		f, err := os.Open(full)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 4096), 1024*1024)
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			text := scanner.Text()
			if re.MatchString(text) {
				lines = append(lines, fmt.Sprintf("%s:%d:%s", rel, lineNo, text))
			}
		}
		_ = f.Close()
	}
	sort.Strings(lines)
	truncated := false
	if len(lines) > maxResults {
		lines = lines[:maxResults]
		truncated = true
	}
	var b strings.Builder
	if res.main {
		b.WriteString("[read from the main working tree]\n")
	}
	for _, line := range lines {
		b.WriteString(line + "\n")
	}
	if truncated {
		b.WriteString(fmt.Sprintf("[stopped after %d matches]\n", maxResults))
	}
	if res.hit {
		b.WriteString(fmt.Sprintf("[stopped after %d entries]\n", walkEntryCap))
	}
	return capOutput(b.String(), env.OutputCap), nil
}
