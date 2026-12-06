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
	root  string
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
	prefix, err := env.cleanRel(strings.Join(literal, "/"))
	if err != nil {
		return depWalkResult{}, err
	}
	base, err := fileRoot(env.RepoDir)
	if err != nil {
		return depWalkResult{}, err
	}
	root, err := env.secureJoin(base, prefix)
	if err != nil {
		return depWalkResult{}, err
	}
	out := depWalkResult{root: base}
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		main, ok := env.dependencyFallback(prefix)
		if !ok {
			return out, nil
		}
		alt, err := env.secureJoin(main, prefix)
		if err != nil {
			return out, err
		}
		if st, err := os.Stat(alt); err != nil || !st.IsDir() {
			return out, nil
		}
		root = alt
		out.root = main
		out.main = true
	}
	count := 0
	active := map[string]bool{}
	var walk func(dir, logicalDir string)
	walk = func(dir, logicalDir string) {
		if count >= walkEntryCap {
			out.hit = true
			return
		}
		if active[dir] {
			return
		}
		active[dir] = true
		defer delete(active, dir)
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if count >= walkEntryCap {
				out.hit = true
				return
			}
			count++
			full := filepath.Join(dir, entry.Name())
			rel := filepath.ToSlash(filepath.Join(logicalDir, entry.Name()))
			if env.deniedPath(rel) {
				continue
			}
			info, infoErr := entry.Info()
			if infoErr != nil {
				continue
			}
			isLink := info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0
			if isLink {
				full, err = filepath.EvalSymlinks(full)
				if err != nil {
					continue
				}
			}
			if _, err := env.allowedTarget(out.root, full); err != nil {
				continue
			}
			if isLink {
				info, err = os.Stat(full)
				if err != nil {
					continue
				}
			}
			if info.IsDir() {
				walk(full, filepath.FromSlash(rel))
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			if matchGlobSegments(glob, rel) {
				out.files = append(out.files, rel)
			}
		}
	}
	walk(root, filepath.FromSlash(prefix))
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
	var entries []grepEntry
	var counts []pathCount
	for _, rel := range res.files {
		full, err := env.secureJoin(res.root, rel)
		if err != nil {
			continue
		}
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
