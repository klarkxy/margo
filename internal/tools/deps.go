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
	return capOutput(b.String(), env.cap()), nil
}

func (env Env) grepDependencyFiles(o grepOptions, notes []string) (string, error) {
	pattern := o.pattern
	if o.ignoreCase {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", fmt.Errorf("invalid regular expression: %v", err)
	}
	res, err := env.dependencyFiles(o.glob)
	if err != nil {
		return "", err
	}
	rootBase := env.RepoDir
	if res.main {
		rootBase = env.MainDir
	}
	var entries []grepEntry
	var counts []pathCount
	for _, rel := range res.files {
		full := filepath.Join(rootBase, filepath.FromSlash(rel))
		f, err := os.Open(full)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 4096), 1024*1024)
		var lines []string
		for scanner.Scan() {
			lines = append(lines, scanner.Text())
		}
		_ = f.Close()
		matched := make([]bool, len(lines))
		count := 0
		for i, text := range lines {
			if re.MatchString(text) {
				matched[i] = true
				count++
				entries = append(entries, grepEntry{path: rel, line: i + 1, text: text, match: true})
			}
		}
		if count == 0 {
			continue
		}
		counts = append(counts, pathCount{path: rel, count: count})
		if o.context <= 0 {
			continue
		}
		for i, text := range lines {
			if matched[i] {
				continue
			}
			if !nearMatch(matched, i, o.context) {
				continue
			}
			entries = append(entries, grepEntry{path: rel, line: i + 1, text: text})
		}
	}
	if res.main {
		notes = append(notes, "[read from the main working tree]")
	}
	if res.hit {
		notes = append(notes, fmt.Sprintf("[stopped after %d entries]", walkEntryCap))
	}
	switch o.mode {
	case "files":
		files := make([]string, 0, len(counts))
		for _, c := range counts {
			files = append(files, c.path)
		}
		return renderGrepFiles(o, files, notes, env.cap()), nil
	case "count":
		return renderGrepCount(o, counts, notes, env.cap()), nil
	default:
		return renderGrepContent(o, buildGrepUnits(entries, o.context), notes, env.cap()), nil
	}
}

// nearMatch reports whether a match sits within context lines of a line.
func nearMatch(matched []bool, i, context int) bool {
	for d := 1; d <= context; d++ {
		if i-d >= 0 && matched[i-d] {
			return true
		}
		if i+d < len(matched) && matched[i+d] {
			return true
		}
	}
	return false
}
