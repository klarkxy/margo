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
	// defaultReadLines is how many lines a read returns without an end_line.
	defaultReadLines = 2000
	// maxLineChars is how many characters one line may contribute.
	maxLineChars = 2000
	// readFooterReserve keeps room for the continuation note of a read.
	readFooterReserve = 128
	// binaryMatchPrefix and binaryMatchSuffix frame git grep's binary notice.
	binaryMatchPrefix = "Binary file "
	binaryMatchSuffix = " matches"
)

// rangeArgs are the arguments of the tools that read a line range of a file.
type rangeArgs struct {
	Path      string `json:"path"`
	StartLine *int   `json:"start_line"`
	EndLine   *int   `json:"end_line"`
	Outline   bool   `json:"outline"`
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
// end_line before start_line swaps the two. A missing or zero end_line leaves
// the upper bound open.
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
	if end != nil && e < 0 {
		// A negative end_line names no line of the file. The end of the range
		// becomes the start line, so that the read does not fall through to
		// the end of the file.
		notes = append(notes, adjust("end_line", e, s))
		e = s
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
		if given && start > 1 {
			return 0, 0, false, fmt.Errorf("start_line %d is beyond the end of the file (0 lines)", start)
		}
		return 1, 0, false, nil
	}
	if start > total {
		return 0, 0, false, fmt.Errorf("start_line %d is beyond the end of the file (%d lines)", start, total)
	}
	if end <= 0 {
		span := total - start + 1
		if span > defaultReadLines {
			hi := start + defaultReadLines - 1
			return start, hi, true, nil
		}
		return start, total, false, nil
	}
	if end > total {
		end = total
	}
	return start, end, false, nil
}

// clipLine cuts a line that is longer than the per-line limit.
func clipLine(text string) string {
	if len(text) <= maxLineChars {
		return text
	}
	i := 0
	for n := 0; n < maxLineChars && i < len(text); n++ {
		_, size := utf8.DecodeRuneInString(text[i:])
		i += size
	}
	if i >= len(text) {
		return text
	}
	return text[:i] + fmt.Sprintf("... (line truncated to %d chars)", maxLineChars)
}

// renderRead builds the output of read_file and read_base_file.
//
// The first line names the path and the window that is shown, the body keeps
// the numbered-line format and the last line reports either the end of the
// file or the cut that stopped the output.
func renderRead(prefix string, lines []string, lo, hi, limit int, atEOF, limited bool, notes, extra []string) string {
	total := len(lines)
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
	first := lo
	last := hi
	header := fmt.Sprintf("%s (lines %d-%d of %d)", prefix, first, last, total)
	used := out.Len() + len(header) + 1
	for _, n := range extra {
		used += len(n) + 1
	}
	var body strings.Builder
	shown := 0
	truncated := false
	for no := lo; no <= hi; no++ {
		line := fmt.Sprintf("%5d  %s\n", no, clipLine(lines[no-1]))
		if shown > 0 && used+len(line)+readFooterReserve > limit {
			truncated = true
			break
		}
		body.WriteString(line)
		used += len(line)
		shown++
	}
	if truncated {
		limited = true
		last = first + shown - 1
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

type preparedRead struct {
	prefix  string
	lines   []string
	lo      int
	hi      int
	atEOF   bool
	limited bool
	outline bool
	notes   []string
	extra   []string
}

func (p preparedRead) render(limit int) string {
	if p.outline {
		return renderOutline(p.prefix, p.lines, p.lo, p.hi, limit, p.notes, p.extra)
	}
	return renderRead(p.prefix, p.lines, p.lo, p.hi, limit, p.atEOF, p.limited, p.notes, p.extra)
}

func buildPreparedRead(prefix, content, pathNote string, a rangeArgs, extra []string) (preparedRead, error) {
	var notes []string
	if pathNote != "" {
		notes = append(notes, pathNote)
	}
	start, end, rangeNotes := repairRange(a.StartLine, a.EndLine)
	notes = append(notes, rangeNotes...)
	lines := splitLines(content)
	total := len(lines)
	given := a.StartLine != nil || a.EndLine != nil
	lo, hi, limited, err := readWindow(start, end, given, total)
	if err != nil {
		return preparedRead{}, err
	}
	return preparedRead{
		prefix:  prefix,
		lines:   lines,
		lo:      lo,
		hi:      hi,
		atEOF:   hi >= total && !limited,
		limited: limited,
		outline: a.Outline,
		notes:   notes,
		extra:   extra,
	}, nil
}

func (env Env) prepareHeadRead(ctx context.Context, rel, pathNote string, a rangeArgs) (preparedRead, error) {
	content, fromBase, err := env.readHeadFile(ctx, rel)
	if err != nil {
		return preparedRead{}, err
	}
	var extra []string
	if fromBase {
		extra = append(extra, env.dependencyFallbackNote())
	}
	return buildPreparedRead(rel, content, pathNote, a, extra)
}

func (env Env) prepareBaseRead(ctx context.Context, rel, pathNote string, a rangeArgs) (preparedRead, error) {
	if env.Base == "" {
		return preparedRead{}, fmt.Errorf("no base version is available")
	}
	content, err := env.readBaseContent(ctx, rel)
	if err != nil {
		return preparedRead{}, err
	}
	return buildPreparedRead("base version of "+rel, content, pathNote, a, nil)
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
	p, err := env.prepareHeadRead(ctx, rel, pathNote, a)
	if err != nil {
		return "", err
	}
	return p.render(env.cap()), nil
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
	p, err := env.prepareBaseRead(ctx, rel, pathNote, a)
	if err != nil {
		return "", err
	}
	return p.render(env.cap()), nil
}

func (env Env) readBaseContent(ctx context.Context, rel string) (string, error) {
	return env.cache.loadBase(ctx, rel, func(lctx context.Context) (string, error) {
		out, err := env.git(lctx, env.RepoDir, "show", env.Base+":"+rel)
		if err != nil {
			var ge *gitError
			if errors.As(err, &ge) {
				return "", fmt.Errorf("read base %s: %s", rel, ge.Output)
			}
			return "", err
		}
		return out, nil
	})
}

// readHeadFile reads a file of the head version. It reports whether the
// content came from the committed comparison base instead.
func (env Env) readHeadFile(ctx context.Context, rel string) (string, bool, error) {
	entry, err := env.cache.loadHead(ctx, rel, func(lctx context.Context) (cachedHeadFile, error) {
		root, err := fileRoot(env.RepoDir)
		if err != nil {
			return cachedHeadFile{}, err
		}
		path, err := env.secureJoin(root, rel)
		if err != nil {
			return cachedHeadFile{}, err
		}
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) && env.canFallbackDependency(rel) {
			blobs, treeErr := env.baseDependencyBlobs(lctx, rel, false)
			if treeErr != nil {
				return cachedHeadFile{}, treeErr
			}
			if len(blobs) == 1 && blobs[0].path == rel {
				content, err := env.git(lctx, env.RepoDir, "cat-file", "blob", blobs[0].oid)
				if err != nil {
					return cachedHeadFile{}, err
				}
				return cachedHeadFile{content: content, fromBase: true}, nil
			}
		}
		if err != nil {
			return cachedHeadFile{}, fmt.Errorf("read %s: %s", rel, env.sanitize(err.Error()))
		}
		return cachedHeadFile{content: string(data)}, nil
	})
	if err != nil {
		return "", false, err
	}
	return entry.content, entry.fromBase, nil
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
	content, fromBase, err := env.readHeadFile(ctx, rel)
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
	if fromBase {
		b.WriteString(env.dependencyFallbackNote() + "\n")
	}
	limit := env.cap()
	if a.StartLine != nil || a.EndLine != nil {
		if len(lines) == 0 {
			if start > 1 {
				return "", fmt.Errorf("start_line %d is beyond the end of the file (0 lines)", start)
			}
		} else {
			if start > len(lines) {
				return "", fmt.Errorf("start_line %d is beyond the end of the file (%d lines)", start, len(lines))
			}
			hi := end
			if hi <= 0 || hi > len(lines) {
				hi = len(lines)
			}
			for i := start; i <= hi; i++ {
				b.WriteString(fmt.Sprintf("%d:%d\n", i, utf8.RuneCountInString(lines[i-1])))
				if b.Len() > limit {
					break
				}
			}
		}
	}
	text := b.String()
	if len(text) <= limit {
		return text, nil
	}
	const truncFooter = "[output truncated]\n"
	room := limit - len(truncFooter)
	if room <= 0 {
		return truncFooter[:limit], nil
	}
	out, _ := cutLines(text, room)
	return out + truncFooter, nil
}

func (env Env) findFiles(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Glob string `json:"glob"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	if dependencyGlob(a.Glob) {
		return env.findDependencyFiles(ctx, a.Glob)
	}
	out, err := env.git(ctx, env.RepoDir, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", ":(glob)"+a.Glob)
	if err != nil {
		return "", err
	}
	lines := env.filterAllowedPaths(strings.Split(strings.TrimSuffix(out, "\x00"), "\x00"))
	sort.Strings(lines)
	for i, p := range lines {
		if strings.ContainsAny(p, "\r\n\t\\\"") {
			lines[i] = strconv.Quote(p)
		}
	}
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
	out, err := env.git(ctx, env.RepoDir, "log", "--oneline", "--no-color", "-n", fmt.Sprint(max), "--", rel)
	if err != nil {
		return "", err
	}
	return capOutput(notesText(notes)+out, env.cap()), nil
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
	// The range of a blame must name lines that exist. An end_line of 0
	// means "to the end of the file", which git does not accept as a line
	// number, so the range is clamped to the lines of the file.
	content, fromBase, readErr := env.readHeadFile(ctx, rel)
	if readErr != nil {
		return "", fmt.Errorf("blame %s: %s", rel, env.sanitize(readErr.Error()))
	}
	if fromBase {
		return "", fmt.Errorf("blame %s: file is missing from the reviewed head", rel)
	}
	total := len(splitLines(content))
	if total == 0 {
		return "", fmt.Errorf("blame %s: the file has no lines", rel)
	}
	if start > total {
		notes = append(notes, adjust("start_line", start, total))
		start = total
	}
	if end <= 0 {
		end = total
	} else if end > total {
		notes = append(notes, adjust("end_line", end, total))
		end = total
	}
	out, err := env.git(ctx, env.RepoDir, "blame", "-L", fmt.Sprintf("%d,%d", start, end), "--", rel)
	if err != nil {
		return "", err
	}
	return capOutput(notesText(notes)+out, env.cap()), nil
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
		return env.grepDependencyFiles(ctx, o, notes)
	}
	// The colour of git must not reach the output: a repository that turns
	// the colour on would otherwise put escape codes into every match.
	args := []string{"-c", "color.ui=false", "-c", "color.grep=false", "grep", "--no-color", "-n", "-E"}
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
	for _, path := range env.SensitivePaths {
		args = append(args, ":(exclude,literal,icase)"+path)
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
		files := env.filterAllowedPaths(splitLines(out))
		sort.Strings(files)
		return renderGrepFiles(o, files, notes, env.cap()), nil
	case "count":
		counts := env.filterAllowedCounts(parseGrepCounts(out))
		return renderGrepCount(o, counts, notes, env.cap()), nil
	default:
		entries, ambiguous := parseGrepContent(out, nil)
		if ambiguous {
			entries, _ = parseGrepContent(out, env.knownPaths(ctx, o.glob))
		}
		entries = env.filterAllowedEntries(entries)
		return renderGrepContent(o, buildGrepUnits(entries, o.context), notes, env.cap()), nil
	}
}

func (env Env) filterAllowedPaths(paths []string) []string {
	var kept []string
	for _, p := range paths {
		if p != "" && !env.deniedPath(p) {
			kept = append(kept, p)
		}
	}
	return kept
}

func (env Env) filterAllowedCounts(counts []pathCount) []pathCount {
	var kept []pathCount
	for _, c := range counts {
		if !env.deniedPath(c.path) {
			kept = append(kept, c)
		}
	}
	return kept
}

func (env Env) filterAllowedEntries(entries []grepEntry) []grepEntry {
	var kept []grepEntry
	for _, e := range entries {
		if !env.deniedPath(e.path) {
			kept = append(kept, e)
		}
	}
	return kept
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
	// git grep -c may print "path:count", or, on some git versions, the
	// "Binary file <path> matches" notice instead of a count for a file
	// that contains a NUL. The notice is treated as at least one match.
	// A later path:count for the same file, if both appear, wins.
	seen := map[string]int{}
	order := []string{}
	add := func(path string, n int, replace bool) {
		if prev, ok := seen[path]; ok {
			if replace {
				seen[path] = n
			} else if n > prev {
				seen[path] = n
			}
			return
		}
		seen[path] = n
		order = append(order, path)
	}
	for _, line := range splitLines(out) {
		if e, ok, _ := parseBinaryGrepLine(line, nil); ok {
			add(e.path, 1, false)
			continue
		}
		idx := strings.LastIndexByte(line, ':')
		if idx < 0 {
			continue
		}
		n, err := strconv.Atoi(line[idx+1:])
		if err != nil {
			continue
		}
		add(line[:idx], n, true)
	}
	counts := make([]pathCount, len(order))
	for i, path := range order {
		counts[i] = pathCount{path: path, count: seen[path]}
	}
	sort.Slice(counts, func(i, j int) bool { return counts[i].path < counts[j].path })
	return counts
}

// parseGrepContent splits the output of a content-mode search into entries. A
// match line looks like "path:line:text", a context line like "path-line-text"
// and a binary match like "Binary file path matches". It reports whether a
// line had more than one possible path.
func parseGrepContent(out string, known map[string]bool) ([]grepEntry, bool) {
	var entries []grepEntry
	ambiguous := false
	for _, raw := range splitLines(out) {
		if raw == "--" {
			continue
		}
		if e, ok, amb := parseBinaryGrepLine(raw, known); ok {
			ambiguous = ambiguous || amb
			entries = append(entries, e)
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

// parseBinaryGrepLine recognizes git grep's "Binary file <path> matches"
// notice and distinguishes it from a text match on a file whose name starts
// with "Binary file ".
func parseBinaryGrepLine(raw string, known map[string]bool) (grepEntry, bool, bool) {
	if !strings.HasPrefix(raw, binaryMatchPrefix) || !strings.HasSuffix(raw, binaryMatchSuffix) {
		return grepEntry{}, false, false
	}
	end := len(raw) - len(binaryMatchSuffix)
	if end <= len(binaryMatchPrefix) {
		return grepEntry{}, false, false
	}
	binPath := raw[len(binaryMatchPrefix):end]
	_, lineOK, _ := parseGrepLine(raw, known)
	if known == nil {
		return grepEntry{path: binPath, line: 1, text: "[binary file matches]", match: true}, true, lineOK
	}
	if known[binPath] {
		return grepEntry{path: binPath, line: 1, text: "[binary file matches]", match: true}, true, false
	}
	return grepEntry{}, false, false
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
// match. The units are ordered by path and by line number. Every context line
// joins the match whose window holds it and that lies closest to it, so that
// the lines of a file keep their order and no line is left behind.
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
		matchLines := make([]int, 0, len(pathUnits))
		for _, u := range pathUnits {
			matchLines = append(matchLines, u.line)
		}
		for _, e := range group {
			if e.match {
				continue
			}
			i := closestMatch(matchLines, e.line, contextLines)
			if i < 0 {
				continue
			}
			pathUnits[i].entries = append(pathUnits[i].entries, e)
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

// closestMatch returns the index of the match whose window holds a context
// line and that lies closest to it. A line that no window holds returns -1.
// The closest match keeps the lines of a file in ascending order: a context
// line above a later match joins that later match and never the earlier one.
func closestMatch(matchLines []int, line, contextLines int) int {
	best := -1
	bestDist := 0
	idx := sort.SearchInts(matchLines, line)
	for _, i := range []int{idx - 1, idx} {
		if i < 0 || i >= len(matchLines) {
			continue
		}
		dist := matchLines[i] - line
		if dist < 0 {
			dist = -dist
		}
		if dist > contextLines {
			continue
		}
		if best < 0 || dist < bestDist {
			best, bestDist = i, dist
		}
	}
	return best
}

// fitItems returns how many of the items of a page fit into the limit. The
// header and the hint are rendered for the number of items on the page.
func fitItems(sizes []int, head string, header func(int) string, hint func(int) string, limit int) int {
	prefix := make([]int, len(sizes)+1)
	for i, size := range sizes {
		prefix[i+1] = prefix[i] + size
	}
	for shown := len(sizes); shown > 0; shown-- {
		size := len(head) + len(header(shown)) + 1 + len(hint(shown)) + prefix[shown]
		if size <= limit {
			return shown
		}
	}
	return 0
}

// grepContentHeader renders the header of a content-mode search.
func grepContentHeader(total, files, shown, offset int) string {
	return fmt.Sprintf("Found %d matches in %d files (showing %d, offset %d)", total, files, shown, offset)
}

// grepContentHint renders the continuation hint of a content-mode search.
func grepContentHint(offset, end, total int) string {
	if end >= total {
		return ""
	}
	return fmt.Sprintf("Showing matches %d-%d of %d. Use offset=%d to continue.\n", offset+1, end, total, end)
}

// renderGrepContent renders a content-mode search. The header reports the
// totals, the body lists the matches with their context lines and the last
// line points at the next page. A page that has matches left always shows at
// least one of them, even when a single match does not fit into the limit.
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
	head := notesText(notes)
	page := units[offset:]
	if len(page) > o.maxResults {
		page = page[:o.maxResults]
	}
	sizes := make([]int, len(page))
	for i := range page {
		sizes[i] = len(renderGrepUnits(page[i : i+1]))
	}
	shown := fitItems(sizes, head,
		func(n int) string { return grepContentHeader(total, len(files), n, offset) },
		func(n int) string { return grepContentHint(offset, offset+n, total) },
		limit)
	if shown == 0 && len(page) > 0 {
		u := page[0]
		header := grepContentHeader(total, len(files), 1, offset)
		hint := grepContentHint(offset, offset+1, total)
		budget := limit - len(head) - len(header) - 1 - len(hint)
		return head + header + "\n" + renderOversizeGrepUnit(u, offset, total, budget) + hint
	}
	header := grepContentHeader(total, len(files), shown, offset)
	hint := grepContentHint(offset, offset+shown, total)
	return head + header + "\n" + renderGrepUnits(page[:shown]) + hint
}

// renderOversizeGrepUnit renders a single match unit that could not fit on a
// page in full. When the match line itself fits, it is kept intact and as much
// surrounding context as fits is kept around it; only when the match line
// itself exceeds the page budget is the match line cut.
func renderOversizeGrepUnit(u grepUnit, offset, total, budget int) string {
	ctxNote := fmt.Sprintf("[note: context around %s:%d truncated to fit one page; read the file for full context", u.path, u.line)
	if offset+1 < total {
		ctxNote += fmt.Sprintf(" and use offset=%d to continue after it", offset+1)
	}
	ctxNote += "]\n"

	matchIdx := -1
	var matchLine string
	for i, e := range u.entries {
		if e.match {
			matchIdx = i
			matchLine = fmt.Sprintf("%s:%d:%s\n", e.path, e.line, e.text)
			break
		}
	}
	avail := budget - len(ctxNote)
	if len(u.entries) > 1 && matchIdx >= 0 && len(matchLine) <= avail {
		rendered := make([]string, len(u.entries))
		rendered[matchIdx] = matchLine
		rem := avail - len(matchLine)
		for d := 1; d < len(u.entries) && rem > 0; d++ {
			for _, idx := range []int{matchIdx - d, matchIdx + d} {
				if idx < 0 || idx >= len(u.entries) || rem <= 0 {
					continue
				}
				ce := u.entries[idx]
				full := fmt.Sprintf("%s-%d-%s\n", ce.path, ce.line, ce.text)
				if len(full) <= rem {
					rendered[idx] = full
					rem -= len(full)
					continue
				}
				prefix := fmt.Sprintf("%s-%d-", ce.path, ce.line)
				textRoom := rem - len(prefix) - 1
				if textRoom > 0 {
					rendered[idx] = prefix + cutText(ce.text, textRoom) + "\n"
				}
				rem = 0
			}
		}
		var b strings.Builder
		for _, s := range rendered {
			b.WriteString(s)
		}
		return b.String() + ctxNote
	}

	note := fmt.Sprintf("[note: the match at %s:%d does not fit into one page; read the file to see it", u.path, u.line)
	if offset+1 < total {
		note += fmt.Sprintf(" and use offset=%d to continue after it", offset+1)
	}
	note += "]\n"
	room := budget - len(note)
	return renderGrepMatch(u, room) + note
}

// renderGrepMatch renders the match of a unit. The text of the match is cut
// so that the line stays inside the budget.
func renderGrepMatch(u grepUnit, budget int) string {
	for _, e := range u.entries {
		if !e.match {
			continue
		}
		prefix := fmt.Sprintf("%s:%d:", e.path, e.line)
		if len(prefix)+1 > budget {
			return cutText(prefix, budget)
		}
		room := budget - len(prefix) - 1
		return prefix + cutText(e.text, room) + "\n"
	}
	return ""
}

// cutText cuts text to at most budget bytes and marks the cut.
func cutText(text string, budget int) string {
	if budget <= 0 {
		return ""
	}
	if len(text) <= budget {
		return text
	}
	const mark = "... (truncated)"
	if budget <= len(mark) {
		return mark[:budget]
	}
	room := budget - len(mark)
	end := trimIncompleteUTF8(text, room)
	return text[:end] + mark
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

// grepFilesHeader renders the header of a files-mode search.
func grepFilesHeader(total, shown, offset int) string {
	return fmt.Sprintf("Found %d files (showing %d, offset %d)", total, shown, offset)
}

// grepFilesHint renders the continuation hint of a files-mode search.
func grepFilesHint(offset, end, total int) string {
	if end >= total {
		return ""
	}
	return fmt.Sprintf("Showing files %d-%d of %d. Use offset=%d to continue.\n", offset+1, end, total, end)
}

// renderGrepFiles renders a files-mode search. A page that has files left
// always shows at least one of them.
func renderGrepFiles(o grepOptions, files []string, notes []string, limit int) string {
	total := len(files)
	offset := o.offset
	if offset > total {
		offset = total
	}
	head := notesText(notes)
	page := files[offset:]
	if len(page) > o.maxResults {
		page = page[:o.maxResults]
	}
	sizes := make([]int, len(page))
	for i, p := range page {
		sizes[i] = len(p) + 1
	}
	shown := fitItems(sizes, head,
		func(n int) string { return grepFilesHeader(total, n, offset) },
		func(n int) string { return grepFilesHint(offset, offset+n, total) },
		limit)
	if shown == 0 && len(page) > 0 {
		header := grepFilesHeader(total, 1, offset)
		hint := grepFilesHint(offset, offset+1, total)
		room := limit - len(head) - len(header) - 1 - len(hint) - 1
		if room < 0 {
			room = 0
		}
		return head + header + "\n" + cutText(page[0], room) + "\n" + hint
	}
	header := grepFilesHeader(total, shown, offset)
	hint := grepFilesHint(offset, offset+shown, total)
	var b strings.Builder
	for _, p := range page[:shown] {
		b.WriteString(p + "\n")
	}
	return head + header + "\n" + b.String() + hint
}

// grepCountHeader renders the header of a count-mode search.
func grepCountHeader(total, files, shown, offset int) string {
	return fmt.Sprintf("Found %d matches in %d files (showing %d files, offset %d)", total, files, shown, offset)
}

// grepCountHint renders the continuation hint of a count-mode search.
func grepCountHint(offset, end, total int) string {
	if end >= total {
		return ""
	}
	return fmt.Sprintf("Showing files %d-%d of %d. Use offset=%d to continue.\n", offset+1, end, total, end)
}

// renderGrepCount renders a count-mode search. A page that has files left
// always shows at least one of them.
func renderGrepCount(o grepOptions, counts []pathCount, notes []string, limit int) string {
	total := 0
	for _, c := range counts {
		total += c.count
	}
	offset := o.offset
	if offset > len(counts) {
		offset = len(counts)
	}
	head := notesText(notes)
	page := counts[offset:]
	if len(page) > o.maxResults {
		page = page[:o.maxResults]
	}
	sizes := make([]int, len(page))
	for i, c := range page {
		sizes[i] = len(fmt.Sprintf("%s:%d\n", c.path, c.count))
	}
	shown := fitItems(sizes, head,
		func(n int) string { return grepCountHeader(total, len(counts), n, offset) },
		func(n int) string { return grepCountHint(offset, offset+n, len(counts)) },
		limit)
	if shown == 0 && len(page) > 0 {
		header := grepCountHeader(total, len(counts), 1, offset)
		hint := grepCountHint(offset, offset+1, len(counts))
		suffix := fmt.Sprintf(":%d\n", page[0].count)
		avail := limit - len(head) - len(header) - 1 - len(hint)
		if avail <= len(suffix) {
			lineRoom := avail - 1
			if lineRoom < 0 {
				lineRoom = 0
			}
			full := fmt.Sprintf("%s:%d", page[0].path, page[0].count)
			return head + header + "\n" + cutText(full, lineRoom) + "\n" + hint
		}
		room := avail - len(suffix)
		return head + header + "\n" + cutText(page[0].path, room) + suffix + hint
	}
	header := grepCountHeader(total, len(counts), shown, offset)
	hint := grepCountHint(offset, offset+shown, len(counts))
	var b strings.Builder
	for _, c := range page[:shown] {
		fmt.Fprintf(&b, "%s:%d\n", c.path, c.count)
	}
	return head + header + "\n" + b.String() + hint
}
