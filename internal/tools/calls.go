package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// defaultMaxResults and hardMaxResults bound one page of search results.
	defaultMaxResults = 100
	hardMaxResults    = 500
	// defaultContext and hardMaxContext bound the context lines of a search.
	defaultContext = 0
	hardMaxContext = 10
	// defaultReadLines is how many lines a read returns without a range.
	defaultReadLines = 2000
	// maxLineChars is how many characters one line may contribute.
	maxLineChars = 2000
	// readFooterReserve keeps room for the continuation note of a read.
	readFooterReserve = 128
)

// rangeArgs are the arguments of the tools that read a line range of a file.
type rangeArgs struct {
	Path      string `json:"path"`
	StartLine *int   `json:"start_line"`
	EndLine   *int   `json:"end_line"`
}

func decodeRange(args json.RawMessage) (rangeArgs, error) {
	var a rangeArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return a, fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	return a, nil
}

// adjust renders one repaired argument as a note line.
func adjust(name string, from, to any) string {
	return fmt.Sprintf("[adjusted: %s %v -> %v]", name, from, to)
}

// repairRange normalizes a line range. A start_line below 1 becomes 1 and an
// end_line before start_line swaps the two. A missing or zero end_line means
// "to the end of the file".
func repairRange(start, end *int) (int, int, []string) {
	var notes []string
	s, e := 0, 0
	if start != nil {
		s = *start
	}
	if end != nil {
		e = *end
	}
	if start != nil && s < 1 {
		notes = append(notes, adjust("start_line", s, 1))
		s = 1
	}
	if start == nil {
		s = 1
	}
	if end != nil && e > 0 && e < s {
		notes = append(notes, adjust("start_line", s, e))
		notes = append(notes, adjust("end_line", e, s))
		s, e = e, s
	}
	return s, e, notes
}

// readWindow resolves the requested window against the length of the file. It
// reports whether the window was cut short by the default line limit.
func readWindow(start, end int, given bool, total int) (int, int, bool, error) {
	if total == 0 {
		return 1, 0, false, nil
	}
	if !given {
		if total > defaultReadLines {
			return 1, defaultReadLines, true, nil
		}
		return 1, total, false, nil
	}
	if start > total {
		return 0, 0, false, fmt.Errorf("start_line %d is beyond the end of the file (%d lines)", start, total)
	}
	if end <= 0 || end > total {
		end = total
	}
	return start, end, false, nil
}

// clipLine cuts a line that is longer than the per-line limit.
func clipLine(text string) string {
	if utf8.RuneCountInString(text) <= maxLineChars {
		return text
	}
	runes := []rune(text)
	return string(runes[:maxLineChars]) + fmt.Sprintf("... (line truncated to %d chars)", maxLineChars)
}

// readEntry is one numbered line of a read result.
type readEntry struct {
	no   int
	text string
}

// renderRead builds the output of read_file and read_base_file.
//
// The first line names the path and the window that is shown, the body keeps
// the numbered-line format and the last line reports either the end of the
// file or the cut that stopped the output.
func renderRead(prefix string, entries []readEntry, total int, limit int, atEOF bool, limited bool, notes []string, extra []string) string {
	var out strings.Builder
	out.WriteString(notesText(notes))
	if total == 0 {
		out.WriteString(prefix + " (0 lines)\n")
		for _, n := range extra {
			out.WriteString(n + "\n")
		}
		out.WriteString("(End of file - total 0 lines)\n")
		return out.String()
	}
	first := entries[0].no
	last := entries[len(entries)-1].no
	header := fmt.Sprintf("%s (lines %d-%d of %d)", prefix, first, last, total)
	used := out.Len() + len(header) + 1
	for _, n := range extra {
		used += len(n) + 1
	}
	var body strings.Builder
	shown := 0
	truncated := false
	for i, e := range entries {
		line := fmt.Sprintf("%5d  %s\n", e.no, e.text)
		if i > 0 && used+len(line)+readFooterReserve > limit {
			truncated = true
			break
		}
		body.WriteString(line)
		used += len(line)
		shown++
	}
	if truncated {
		limited = true
		last = entries[shown-1].no
	}
	out.WriteString(fmt.Sprintf("%s (lines %d-%d of %d)\n", prefix, first, last, total))
	for _, n := range extra {
		out.WriteString(n + "\n")
	}
	out.WriteString(body.String())
	switch {
	case limited:
		out.WriteString(fmt.Sprintf("Output capped. Showing lines %d-%d of %d. Use start_line=%d to continue.\n", first, last, total, last+1))
	case atEOF:
		out.WriteString(fmt.Sprintf("(End of file - total %d lines)\n", total))
	}
	return out.String()
}

// notesText renders the repaired-argument notes that prefix an output.
func notesText(notes []string) string {
	if len(notes) == 0 {
		return ""
	}
	return strings.Join(notes, "\n") + "\n"
}

func (env Env) readFile(ctx context.Context, raw json.RawMessage) (string, error) {
	a, err := decodeRange(raw)
	if err != nil {
		return "", err
	}
	rel, pathNote, err := env.cleanPath(a.Path)
	if err != nil {
		return "", err
	}
	var notes []string
	if pathNote != "" {
		notes = append(notes, pathNote)
	}
	start, end, rangeNotes := repairRange(a.StartLine, a.EndLine)
	notes = append(notes, rangeNotes...)
	content, fromMain, err := env.readHeadFile(rel)
	if err != nil {
		return "", err
	}
	lines := splitLines(content)
	total := len(lines)
	lo, hi, limited, err := readWindow(start, end, a.StartLine != nil || a.EndLine != nil, total)
	if err != nil {
		return "", err
	}
	entries := make([]readEntry, 0, hi-lo+1)
	for i := lo; i <= hi; i++ {
		entries = append(entries, readEntry{no: i, text: clipLine(lines[i-1])})
	}
	var extra []string
	if fromMain {
		extra = append(extra, "[read from the main working tree]")
	}
	return renderRead(rel, entries, total, env.cap(), hi >= total && !limited, limited, notes, extra), nil
}

func (env Env) readBaseFile(ctx context.Context, raw json.RawMessage) (string, error) {
	a, err := decodeRange(raw)
	if err != nil {
		return "", err
	}
	rel, pathNote, err := env.cleanPath(a.Path)
	if err != nil {
		return "", err
	}
	var notes []string
	if pathNote != "" {
		notes = append(notes, pathNote)
	}
	start, end, rangeNotes := repairRange(a.StartLine, a.EndLine)
	notes = append(notes, rangeNotes...)
	if env.Base == "" {
		return "", fmt.Errorf("no base version is available")
	}
	out, err := env.git(ctx, env.RepoDir, "show", env.Base+":"+rel)
	if err != nil {
		var ge *gitError
		if errors.As(err, &ge) {
			return "", fmt.Errorf("read base %s: %s", rel, ge.Output)
		}
		return "", err
	}
	lines := splitLines(out)
	total := len(lines)
	lo, hi, limited, err := readWindow(start, end, a.StartLine != nil || a.EndLine != nil, total)
	if err != nil {
		return "", err
	}
	entries := make([]readEntry, 0, hi-lo+1)
	for i := lo; i <= hi; i++ {
		entries = append(entries, readEntry{no: i, text: clipLine(lines[i-1])})
	}
	return renderRead("base version of "+rel, entries, total, env.cap(), hi >= total && !limited, limited, notes, nil), nil
}

// readHeadFile reads a file of the head version. It reports whether the
// content came from the main working tree.
func (env Env) readHeadFile(rel string) (string, bool, error) {
	_, path, err := env.secureJoin(env.RepoDir, rel)
	if err != nil {
		return "", false, err
	}
	fromMain := false
	if !fileExists(path) && !env.Worktree && dependencyPath(rel) && env.MainDir != "" {
		_, mainPath, mainErr := env.secureJoin(env.MainDir, rel)
		if mainErr == nil && fileExists(mainPath) {
			path = mainPath
			fromMain = true
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false, fmt.Errorf("read %s: %s", rel, env.sanitize(err.Error()))
	}
	return string(data), fromMain, nil
}

// fileStats reports the size of a file. It exists so that the model never has
// to count characters with a regular expression.
func (env Env) fileStats(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Path      string `json:"path"`
		StartLine *int   `json:"start_line"`
		EndLine   *int   `json:"end_line"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	rel, pathNote, err := env.cleanPath(a.Path)
	if err != nil {
		return "", err
	}
	var notes []string
	if pathNote != "" {
		notes = append(notes, pathNote)
	}
	start, end, rangeNotes := repairRange(a.StartLine, a.EndLine)
	notes = append(notes, rangeNotes...)
	content, fromMain, err := env.readHeadFile(rel)
	if err != nil {
		return "", err
	}
	lines := splitLines(content)
	longest := 0
	for _, line := range lines {
		if n := utf8.RuneCountInString(line); n > longest {
			longest = n
		}
	}
	var b strings.Builder
	b.WriteString(notesText(notes))
	b.WriteString(fmt.Sprintf("%s: %d lines, %d characters, %d bytes, longest line %d chars\n",
		rel, len(lines), utf8.RuneCountInString(content), len(content), longest))
	if fromMain {
		b.WriteString("[read from the main working tree]\n")
	}
	if a.StartLine != nil || a.EndLine != nil {
		lo, hi, _, err := readWindow(start, end, true, len(lines))
		if err != nil {
			return "", err
		}
		for i := lo; i <= hi; i++ {
			b.WriteString(fmt.Sprintf("%d:%d\n", i, utf8.RuneCountInString(lines[i-1])))
		}
	}
	out, cut := cutLines(b.String(), env.cap())
	if cut {
		out += "[output truncated]\n"
	}
	return out, nil
}

func (env Env) findFiles(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Glob string `json:"glob"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	if dependencyGlob(a.Glob) {
		return env.findDependencyFiles(a.Glob)
	}
	out, err := env.git(ctx, env.RepoDir, "ls-files", "--cached", "--others", "--exclude-standard", "--", ":(glob)"+a.Glob)
	if err != nil {
		return "", err
	}
	lines := splitLines(out)
	sort.Strings(lines)
	result := strings.Join(lines, "\n")
	if result != "" {
		result += "\n"
	}
	return capOutput(result, env.cap()), nil
}

func (env Env) gitLog(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Path string `json:"path"`
		Max  *int   `json:"max"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	rel, pathNote, err := env.cleanPath(a.Path)
	if err != nil {
		return "", err
	}
	var notes []string
	if pathNote != "" {
		notes = append(notes, pathNote)
	}
	max := 20
	if a.Max != nil {
		if *a.Max < 1 {
			notes = append(notes, adjust("max", *a.Max, max))
		} else {
			max = *a.Max
		}
	}
	out, err := env.git(ctx, env.RepoDir, "log", "--oneline", "-n", fmt.Sprint(max), "--", rel)
	if err != nil {
		return "", err
	}
	return notesText(notes) + out, nil
}

func (env Env) blame(ctx context.Context, raw json.RawMessage) (string, error) {
	var a rangeArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	rel, pathNote, err := env.cleanPath(a.Path)
	if err != nil {
		return "", err
	}
	var notes []string
	if pathNote != "" {
		notes = append(notes, pathNote)
	}
	start, end, rangeNotes := repairRange(a.StartLine, a.EndLine)
	notes = append(notes, rangeNotes...)
	out, err := env.git(ctx, env.RepoDir, "blame", "-L", fmt.Sprintf("%d,%d", start, end), "--", rel)
	if err != nil {
		return "", err
	}
	return notesText(notes) + out, nil
}

// grepOptions are the resolved arguments of a search.
type grepOptions struct {
	pattern    string
	glob       string
	maxResults int
	context    int
	ignoreCase bool
	mode       string
	offset     int
}

type grepArgs struct {
	Pattern    string `json:"pattern"`
	Glob       string `json:"glob"`
	MaxResults *int   `json:"max_results"`
	Context    *int   `json:"context"`
	IgnoreCase *bool  `json:"ignore_case"`
	Mode       string `json:"mode"`
	Offset     *int   `json:"offset"`
}

// parseGrepArgs resolves the arguments of a search and repairs the ones that
// are out of range.
func parseGrepArgs(raw json.RawMessage) (grepOptions, []string, error) {
	var a grepArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return grepOptions{}, nil, fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	var notes []string
	o := grepOptions{
		pattern:    a.Pattern,
		glob:       a.Glob,
		maxResults: defaultMaxResults,
		context:    defaultContext,
		mode:       "content",
	}
	if a.MaxResults != nil {
		v := *a.MaxResults
		if v < 1 {
			notes = append(notes, adjust("max_results", v, defaultMaxResults))
			v = defaultMaxResults
		}
		if v > hardMaxResults {
			notes = append(notes, adjust("max_results", v, hardMaxResults))
			v = hardMaxResults
		}
		o.maxResults = v
	}
	if a.Context != nil {
		v := *a.Context
		if v < 0 {
			notes = append(notes, adjust("context", v, 0))
			v = 0
		}
		if v > hardMaxContext {
			notes = append(notes, adjust("context", v, hardMaxContext))
			v = hardMaxContext
		}
		o.context = v
	}
	if a.IgnoreCase != nil {
		o.ignoreCase = *a.IgnoreCase
	}
	switch a.Mode {
	case "", "content":
		o.mode = "content"
	case "files", "count":
		o.mode = a.Mode
	default:
		notes = append(notes, adjust("mode", a.Mode, "content"))
		o.mode = "content"
	}
	if o.context > 0 && o.mode != "content" {
		notes = append(notes, adjust("context", o.context, 0))
		o.context = 0
	}
	if a.Offset != nil {
		v := *a.Offset
		if v < 0 {
			notes = append(notes, adjust("offset", v, 0))
			v = 0
		}
		o.offset = v
	}
	return o, notes, nil
}

// grepEntry is one line of a content-mode search. A match carries the text of
// the line, a context line only carries the text around a match.
type grepEntry struct {
	path  string
	line  int
	text  string
	match bool
}

// grepUnit is one match together with the context lines around it.
type grepUnit struct {
	path    string
	line    int
	entries []grepEntry
}

// pathCount is the number of matches of one file in count mode.
type pathCount struct {
	path  string
	count int
}

func (env Env) grep(ctx context.Context, raw json.RawMessage) (string, error) {
	o, notes, err := parseGrepArgs(raw)
	if err != nil {
		return "", err
	}
	if o.glob != "" && dependencyGlob(o.glob) {
		return env.grepDependencyFiles(o, notes)
	}
	args := []string{"grep", "-n", "-E"}
	if o.ignoreCase {
		args = append(args, "-i")
	}
	if o.context > 0 {
		args = append(args, "-C", strconv.Itoa(o.context))
	}
	switch o.mode {
	case "files":
		args = append(args, "-l")
	case "count":
		args = append(args, "-c")
	}
	if env.Worktree {
		args = append(args, "--untracked")
	}
	args = append(args, "-e", o.pattern, "--")
	if o.glob != "" {
		args = append(args, ":(glob)"+o.glob)
	}
	out, err := env.git(ctx, env.RepoDir, args...)
	if err != nil {
		var ge *gitError
		if !errors.As(err, &ge) || ge.ExitCode != 1 {
			return "", err
		}
		out = ""
	}
	switch o.mode {
	case "files":
		files := splitLines(out)
		sort.Strings(files)
		return renderGrepFiles(o, files, notes, env.cap()), nil
	case "count":
		return renderGrepCount(o, parseGrepCounts(out), notes, env.cap()), nil
	default:
		entries, ambiguous := parseGrepContent(out, nil)
		if ambiguous {
			entries, _ = parseGrepContent(out, env.knownPaths(ctx, o.glob))
		}
		return renderGrepContent(o, buildGrepUnits(entries, o.context), notes, env.cap()), nil
	}
}

// knownPaths lists the files a search covers. The list tells the parser where
// the path of a line of git grep output ends.
func (env Env) knownPaths(ctx context.Context, glob string) map[string]bool {
	args := []string{"ls-files", "--cached", "--others", "--exclude-standard"}
	if glob != "" {
		args = append(args, "--", ":(glob)"+glob)
	}
	out, err := env.git(ctx, env.RepoDir, args...)
	if err != nil {
		return nil
	}
	known := map[string]bool{}
	for _, p := range splitLines(out) {
		known[p] = true
	}
	return known
}

// parseGrepCounts splits the "path:count" lines of a count-mode search.
func parseGrepCounts(out string) []pathCount {
	var counts []pathCount
	for _, line := range splitLines(out) {
		idx := strings.LastIndexByte(line, ':')
		if idx < 0 {
			continue
		}
		n, err := strconv.Atoi(line[idx+1:])
		if err != nil {
			continue
		}
		counts = append(counts, pathCount{path: line[:idx], count: n})
	}
	sort.Slice(counts, func(i, j int) bool { return counts[i].path < counts[j].path })
	return counts
}

// parseGrepContent splits the output of a content-mode search into entries. A
// match line looks like "path:line:text" and a context line like
// "path-line-text". It reports whether a line had more than one possible path.
func parseGrepContent(out string, known map[string]bool) ([]grepEntry, bool) {
	var entries []grepEntry
	ambiguous := false
	for _, raw := range splitLines(out) {
		if raw == "--" {
			continue
		}
		e, ok, amb := parseGrepLine(raw, known)
		if !ok {
			continue
		}
		ambiguous = ambiguous || amb
		entries = append(entries, e)
	}
	return entries, ambiguous
}

// parseGrepLine splits one line of search output. known holds the paths the
// search covered; it tells a path that contains the separator apart from a
// separator that belongs to the text of the line. A line with more than one
// possible path is reported as ambiguous.
func parseGrepLine(raw string, known map[string]bool) (grepEntry, bool, bool) {
	var candidates []grepEntry
	for i := 0; i < len(raw); i++ {
		sep := raw[i]
		if sep != ':' && sep != '-' {
			continue
		}
		j := i + 1
		for j < len(raw) && raw[j] >= '0' && raw[j] <= '9' {
			j++
		}
		if j == i+1 || j >= len(raw) || raw[j] != sep {
			continue
		}
		num, err := strconv.Atoi(raw[i+1 : j])
		if err != nil {
			continue
		}
		candidates = append(candidates, grepEntry{path: raw[:i], line: num, text: raw[j+1:], match: sep == ':'})
	}
	if len(candidates) == 0 {
		return grepEntry{}, false, false
	}
	if len(candidates) == 1 {
		return candidates[0], true, false
	}
	best := candidates[0]
	bestLen := -1
	for _, c := range candidates {
		if known != nil && known[c.path] && len(c.path) > bestLen {
			best = c
			bestLen = len(c.path)
		}
	}
	return best, true, true
}

// buildGrepUnits groups the entries of a content-mode search into one unit per
// match. The units are ordered by path and by line number.
func buildGrepUnits(entries []grepEntry, contextLines int) []grepUnit {
	sort.SliceStable(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.path != b.path {
			return a.path < b.path
		}
		if a.line != b.line {
			return a.line < b.line
		}
		return !a.match && b.match
	})
	byPath := map[string][]grepEntry{}
	var order []string
	for _, e := range entries {
		if _, ok := byPath[e.path]; !ok {
			order = append(order, e.path)
		}
		byPath[e.path] = append(byPath[e.path], e)
	}
	var units []grepUnit
	for _, path := range order {
		group := byPath[path]
		var pathUnits []grepUnit
		for _, e := range group {
			if e.match {
				pathUnits = append(pathUnits, grepUnit{path: path, line: e.line, entries: []grepEntry{e}})
			}
		}
		first := 0
		for _, e := range group {
			if e.match {
				continue
			}
			for first < len(pathUnits) && pathUnits[first].line < e.line-contextLines {
				first++
			}
			for i := first; i < len(pathUnits); i++ {
				if pathUnits[i].line > e.line+contextLines {
					break
				}
				pathUnits[i].entries = append(pathUnits[i].entries, e)
				break
			}
		}
		for i := range pathUnits {
			sort.SliceStable(pathUnits[i].entries, func(x, y int) bool {
				a, b := pathUnits[i].entries[x], pathUnits[i].entries[y]
				if a.line != b.line {
					return a.line < b.line
				}
				return !a.match && b.match
			})
		}
		units = append(units, pathUnits...)
	}
	return units
}

// renderGrepContent renders a content-mode search. The header reports the
// totals, the body lists the matches with their context lines and the last
// line points at the next page.
func renderGrepContent(o grepOptions, units []grepUnit, notes []string, limit int) string {
	total := len(units)
	files := map[string]bool{}
	for _, u := range units {
		files[u.path] = true
	}
	offset := o.offset
	if offset > total {
		offset = total
	}
	header, body, hint := "", "", ""
	for count := o.maxResults; count >= 0; count-- {
		end := offset + count
		if end > total {
			end = total
		}
		page := units[offset:end]
		body = renderGrepUnits(page)
		header = fmt.Sprintf("Found %d matches in %d files (showing %d, offset %d)", total, len(files), len(page), offset)
		hint = ""
		if len(page) > 0 && end < total {
			hint = fmt.Sprintf("Showing matches %d-%d of %d. Use offset=%d to continue.\n", offset+1, end, total, end)
		}
		if len(notesText(notes))+len(header)+1+len(body)+len(hint) <= limit {
			break
		}
	}
	return notesText(notes) + header + "\n" + body + hint
}

// renderGrepUnits renders the entries of one page of a content-mode search.
func renderGrepUnits(page []grepUnit) string {
	var b strings.Builder
	for _, u := range page {
		for _, e := range u.entries {
			if e.match {
				fmt.Fprintf(&b, "%s:%d:%s\n", e.path, e.line, e.text)
			} else {
				fmt.Fprintf(&b, "%s-%d-%s\n", e.path, e.line, e.text)
			}
		}
	}
	return b.String()
}

// renderGrepFiles renders a files-mode search.
func renderGrepFiles(o grepOptions, files []string, notes []string, limit int) string {
	total := len(files)
	offset := o.offset
	if offset > total {
		offset = total
	}
	header, body, hint := "", "", ""
	for count := o.maxResults; count >= 0; count-- {
		end := offset + count
		if end > total {
			end = total
		}
		page := files[offset:end]
		var b strings.Builder
		for _, p := range page {
			b.WriteString(p + "\n")
		}
		body = b.String()
		header = fmt.Sprintf("Found %d files (showing %d, offset %d)", total, len(page), offset)
		hint = ""
		if len(page) > 0 && end < total {
			hint = fmt.Sprintf("Showing files %d-%d of %d. Use offset=%d to continue.\n", offset+1, end, total, end)
		}
		if len(notesText(notes))+len(header)+1+len(body)+len(hint) <= limit {
			break
		}
	}
	return notesText(notes) + header + "\n" + body + hint
}

// renderGrepCount renders a count-mode search.
func renderGrepCount(o grepOptions, counts []pathCount, notes []string, limit int) string {
	total := 0
	for _, c := range counts {
		total += c.count
	}
	offset := o.offset
	if offset > len(counts) {
		offset = len(counts)
	}
	header, body, hint := "", "", ""
	for count := o.maxResults; count >= 0; count-- {
		end := offset + count
		if end > len(counts) {
			end = len(counts)
		}
		page := counts[offset:end]
		var b strings.Builder
		for _, c := range page {
			fmt.Fprintf(&b, "%s:%d\n", c.path, c.count)
		}
		body = b.String()
		header = fmt.Sprintf("Found %d matches in %d files (showing %d files, offset %d)", total, len(counts), len(page), offset)
		hint = ""
		if len(page) > 0 && end < len(counts) {
			hint = fmt.Sprintf("Showing files %d-%d of %d. Use offset=%d to continue.\n", offset+1, end, len(counts), end)
		}
		if len(notesText(notes))+len(header)+1+len(body)+len(hint) <= limit {
			break
		}
	}
	return notesText(notes) + header + "\n" + body + hint
}
