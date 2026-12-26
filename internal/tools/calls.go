package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/layerfs"
)

const (
	defaultMaxResults      = 100
	hardMaxResults         = 500
	defaultContext         = 0
	adaptiveGrepContext    = 2
	adaptiveGrepMaxMatches = 20
	hardMaxContext         = 10
	defaultReadLines       = 2000
	maxLineChars           = 2000
	binaryMatchPrefix      = "Binary file "
	binaryMatchSuffix      = " matches"
)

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

func adjust(name string, from, to any) string {
	return fmt.Sprintf("[adjusted: %s %v -> %v]", name, from, to)
}

func repairRange(start, end *int) (int, int, []string, error) {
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
		notes = append(notes, adjust("end_line", e, s))
		e = s
	}
	if end != nil && e > 0 && e < s {
		return 0, 0, nil, fmt.Errorf("end_line (%d) < start_line (%d): end_line is a 1-based inclusive line number, not a line count; to read %d lines from %d use end_line=%d", e, s, e, s, s+e-1)
	}
	return s, e, notes, nil
}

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

func (p preparedRead) renderBody(limit int) string {
	total := len(p.lines)
	var out strings.Builder
	out.WriteString(notesText(p.notes))
	if total == 0 {
		out.WriteString(p.prefix + " (0 lines)\n")
		for _, n := range p.extra {
			out.WriteString(n + "\n")
		}
		out.WriteString("(End of file - total 0 lines)\n")
		return out.String()
	}
	extra := notesText(p.extra)
	fixed := out.Len() + len(extra)
	var body strings.Builder
	var shortFooter string
	last := p.lo - 1
	for no := p.lo; no <= p.hi; no++ {
		end, marker := p.foldAt(no)
		text := marker
		width := len(marker)
		if marker == "" {
			text = p.lines[no-1]
			if !p.wide {
				text = clipLine(text)
			}
			width = len(text) + max(5, len(strconv.Itoa(no))) + 3
		}
		if !p.complete {
			candidate := p
			candidate.limited = end < p.hi || p.limited
			room := limit - fixed - body.Len() - width - len(p.header(end))
			if room < len(candidate.footer(end)) {
				if last >= p.lo {
					p.limited = true
					break
				}
				// Keep the numbered first line when only the verbose continuation is too long.
				shortFooter = fmt.Sprintf("Use start_line=%d to continue.\n", end+1)
				if !candidate.limited || len(shortFooter) > room {
					fmt.Fprintf(&out, "%s [line %d exceeds output limit; use start_line=%d to continue]\n", p.prefix, no, end+1)
					out.WriteString(extra)
					fmt.Fprintf(&out, "%5d  ", no)
					out.WriteString(text[:min(len(text), max(0, limit-out.Len()))])
					out.WriteByte('\n')
					return fitBudget(out.String(), limit)
				}
			}
		}
		if marker != "" {
			body.WriteString(marker)
		} else {
			fmt.Fprintf(&body, "%5d  ", no)
			body.WriteString(text)
			body.WriteByte('\n')
		}
		last = end
		if shortFooter != "" {
			break
		}
		no = end
	}
	out.WriteString(p.header(last))
	out.WriteString(extra)
	if p.wide || p.batch {
		out.WriteString(body.String())
	} else {
		out.WriteString(p.compactBody(body.String()))
	}
	if shortFooter != "" {
		out.WriteString(shortFooter)
	} else {
		out.WriteString(p.footer(last))
	}
	return out.String()
}

func (p preparedRead) footer(last int) string {
	first, total := p.lo, len(p.lines)
	switch {
	case p.limited:
		return fmt.Sprintf("Output capped. Showing lines %d-%d of %d. Use start_line=%d to continue.\n", first, last, total, last+1)
	case p.atEOF:
		return fmt.Sprintf("(End of file - total %d lines)\n", total)
	}
	return ""
}

func (p preparedRead) header(last int) string {
	return fmt.Sprintf("%s (lines %d-%d of %d)\n", p.prefix, p.lo, last, len(p.lines))
}

func notesText(notes []string) string {
	if len(notes) == 0 {
		return ""
	}
	return strings.Join(notes, "\n") + "\n"
}

type preparedRead struct {
	batch, complete bool
	wide            bool
	visible         map[int]string
	prefix          string
	lines           []string
	lo              int
	hi              int
	atEOF           bool
	limited         bool
	outline         bool
	notes           []string
	extra           []string
}

func (p preparedRead) renderSingle(limit int) string {
	// The counter saturates at its argument. Probe one byte beyond an exact fit.
	p.complete = p.renderBudget(limit+1) <= limit
	return fitBudget(p.render(limit), limit)
}

func (p preparedRead) render(limit int) string {
	if p.outline {
		return renderOutline(p.prefix, p.lines, p.lo, p.hi, limit, p.notes, p.extra, p.complete)
	}
	return p.renderBody(limit)
}

func buildPreparedRead(prefix, content, pathNote string, a rangeArgs, extra []string) (preparedRead, error) {
	var notes []string
	if pathNote != "" {
		notes = append(notes, pathNote)
	}
	if strings.ContainsRune(content, 0) {
		return preparedRead{}, errors.New("binary file omitted")
	}
	start, end, rangeNotes, err := repairRange(a.StartLine, a.EndLine)
	if err != nil {
		return preparedRead{}, err
	}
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
	content, origin, extraNotes, err := env.readHeadFile(ctx, rel)
	if err != nil {
		return preparedRead{}, err
	}
	var extra []string
	if origin != "" {
		extra = append(extra, origin)
	}
	extra = append(extra, extraNotes...)
	p, err := buildPreparedRead(rel, content, pathNote, a, extra)
	p.wide = env.cap() == agent.ProgramOutputCap
	if err == nil && origin == "" && !p.outline {
		p.visible = env.VisibleHead[rel]
	}
	return p, err
}

func (env Env) prepareBaseRead(ctx context.Context, rel, pathNote string, a rangeArgs) (preparedRead, error) {
	if env.baseRevision() == "" {
		return preparedRead{}, fmt.Errorf("no base version is available")
	}
	content, err := env.readBaseContent(ctx, rel)
	if err != nil {
		return preparedRead{}, err
	}
	p, err := buildPreparedRead("base version of "+rel, content, pathNote, a, nil)
	p.wide = env.cap() == agent.ProgramOutputCap
	return p, err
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
	return p.renderSingle(env.cap()), nil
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
	return p.renderSingle(env.cap()), nil
}

func (env Env) readBaseContent(ctx context.Context, rel string) (string, error) {
	return env.cache.loadBase(ctx, rel, func(lctx context.Context) (string, error) {
		blob, err := env.backend().ReadBase(lctx, rel)
		if err == nil && blob.Binary {
			return "", fmt.Errorf("read base %s: binary file (%d bytes)", rel, blob.Size)
		}
		return blob.Content, err
	})
}

func (env Env) headEntry(ctx context.Context, rel string) (cachedHeadFile, error) {
	// A cached workspace or cache path may now resolve through a different link.
	if cachedEntry, cached := env.cache.getHead(rel); cached {
		if cachedEntry.cacheRoot != "" {
			if _, err := env.secureJoin(cachedEntry.cacheRoot, cachedEntry.cacheSubRel); err != nil {
				return cachedHeadFile{}, sanitizeCacheError(err, cachedEntry.cacheRoot)
			}
		} else if env.RepoDir != "" && (env.FS == nil || (env.FS.Name() == "local" && !env.FS.IsFrozen())) {
			root, err := fileRoot(env.RepoDir)
			if err != nil {
				return cachedHeadFile{}, err
			}
			if _, err := env.secureJoin(root, rel); err != nil {
				return cachedHeadFile{}, err
			}
		}
	}
	return env.cache.loadHead(ctx, rel, func(lctx context.Context) (cachedHeadFile, error) {
		return env.readHeadUncached(lctx, rel)
	})
}

func (env Env) readHeadUncached(ctx context.Context, rel string) (cachedHeadFile, error) {
	blob, err := env.backend().ReadHead(ctx, rel)
	if err == nil {
		// In git-tree snapshot mode with MainDir set, prefer local MainDir
		// dependency over committed-base fallback (consistent with LayerFS and find_files/grep).
		if blob.FromBase && !env.systemDepCacheDisabled() && env.FS != nil && env.FS.Name() == "git-tree" && env.MainDir != "" && dependencyPath(rel) {
			if localEntry, ok, lerr := env.tryLocalMainDirDependencyRead(ctx, rel); lerr != nil {
				return cachedHeadFile{}, lerr
			} else if ok {
				return localEntry, nil
			}
		}
		// Verify installed JS node_modules version against PR head when served from local disk.
		if !blob.FromBase && !env.systemDepCacheDisabled() && (!env.usesSnapshotFS() || blob.Local) {
			if entry, handled, cerr := env.checkJSNodeModulesRead(ctx, rel, blob, true); cerr != nil {
				return cachedHeadFile{}, cerr
			} else if handled {
				return entry, nil
			}
		}
		return cachedHeadFile{blob: blob, origin: env.dependencyOrigin(blob)}, nil
	}

	if env.systemDepCacheDisabled() || isPolicyError(err) || env.strictErr() != nil || ctx.Err() != nil {
		return cachedHeadFile{}, err
	}
	if !errors.Is(err, os.ErrNotExist) && !layerfs.IsCode(err, "NotFound") {
		return cachedHeadFile{}, err
	}

	// Snapshot git-tree fallback to local MainDir for node_modules/ and vendor/.
	if env.FS != nil && env.FS.Name() == "git-tree" && env.MainDir != "" && dependencyPath(rel) {
		if localEntry, ok, lerr := env.tryLocalMainDirDependencyRead(ctx, rel); lerr != nil {
			return cachedHeadFile{}, lerr
		} else if ok {
			return localEntry, nil
		}
	}

	// Non-hoisted repo-local .pnpm exact-version lookup for node_modules/<pkg>/...
	if entry, handled, cerr := env.checkJSNodeModulesRead(ctx, rel, FileBlob{}, false); cerr != nil {
		return cachedHeadFile{}, cerr
	} else if handled {
		return entry, nil
	}

	// Explicit gomod/... or cargo/... system cache lookup.
	if entry, handled, cerr := env.readSystemDepCacheFile(ctx, rel, false); handled {
		return entry, cerr
	}

	// Fallback vendor/<module>/... to Go module cache when declared in PR head go.mod.
	if entry, handled, cerr := env.readSystemDepCacheFile(ctx, rel, true); handled {
		return entry, cerr
	}

	return cachedHeadFile{}, err
}

func (env Env) tryLocalMainDirDependencyRead(ctx context.Context, rel string) (cachedHeadFile, bool, error) {
	root, err := fileRoot(env.MainDir)
	if err != nil {
		return cachedHeadFile{}, false, err
	}
	target, err := env.secureJoin(root, rel)
	if err != nil {
		return cachedHeadFile{}, false, err
	}
	info, err := os.Stat(target)
	if err != nil {
		if os.IsNotExist(err) {
			return cachedHeadFile{}, false, nil
		}
		return cachedHeadFile{}, false, fmt.Errorf("read %s: %s", rel, env.sanitize(err.Error()))
	}
	if !info.Mode().IsRegular() {
		return cachedHeadFile{}, false, fmt.Errorf("read %s: not a regular file", rel)
	}
	if info.Size() > maxBatchBlobBytes {
		return cachedHeadFile{}, false, fmt.Errorf("read %s: file size %d exceeds %d-byte limit", rel, info.Size(), maxBatchBlobBytes)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		if os.IsNotExist(err) {
			return cachedHeadFile{}, false, nil
		}
		return cachedHeadFile{}, false, fmt.Errorf("read %s: %s", rel, env.sanitize(err.Error()))
	}
	blob := FileBlob{Size: int64(len(data)), Local: true}
	if bytes.IndexByte(data, 0) >= 0 {
		blob.Binary = true
	} else {
		blob.Content = string(data)
	}
	if entry, handled, cerr := env.checkJSNodeModulesRead(ctx, rel, blob, true); cerr != nil {
		return cachedHeadFile{}, false, cerr
	} else if handled {
		return entry, true, nil
	}
	return cachedHeadFile{blob: blob, origin: env.dependencyOrigin(blob)}, true, nil
}

func (env Env) headEntryOrigin(entry cachedHeadFile) string {
	if entry.origin != "" {
		return entry.origin
	}
	return env.dependencyOrigin(entry.blob)
}

func (env Env) headEntryNotes(entry cachedHeadFile) []string {
	var out []string
	if origin := env.headEntryOrigin(entry); origin != "" {
		out = append(out, origin)
	}
	out = append(out, entry.extraNotes...)
	return out
}

func (env Env) readHeadFile(ctx context.Context, rel string) (string, string, []string, error) {
	entry, err := env.headEntry(ctx, rel)
	if err == nil && entry.blob.Binary {
		return "", "", nil, fmt.Errorf("read %s: binary file (%d bytes)", rel, entry.blob.Size)
	}
	return entry.blob.Content, env.headEntryOrigin(entry), entry.extraNotes, err
}

// ReadHeadContent returns the head-side text content of path when available.
// It returns os.ErrNotExist when the file does not exist on the head side (or
// is binary / base-only / system-cache), and returns another non-nil error on
// read or policy failure so callers can distinguish absent files from unreadable ones.
func (env Env) ReadHeadContent(ctx context.Context, path string) (string, error) {
	if env.RepoDir == "" && env.FS == nil {
		return "", os.ErrNotExist
	}
	env = env.withSensitivePaths()
	rel, _, err := env.cleanPath(path)
	if err != nil {
		return "", err
	}
	// Check already-completed head cache before applying any caller IO deadline
	// so cached files remain readable even after a shared timeout expires.
	if entry, ok := env.cache.getHead(rel); ok {
		if entry.blob.Binary || entry.blob.FromBase || entry.systemCache || strings.ContainsRune(entry.blob.Content, 0) {
			return "", os.ErrNotExist
		}
		return entry.blob.Content, nil
	}
	entry, err := env.headEntry(ctx, rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || layerfs.IsCode(err, "NotFound") {
			return "", os.ErrNotExist
		}
		return "", err
	}
	if entry.blob.Binary || entry.blob.FromBase || entry.systemCache || strings.ContainsRune(entry.blob.Content, 0) {
		return "", os.ErrNotExist
	}
	return entry.blob.Content, nil
}

func (env Env) dependencyOrigin(blob FileBlob) string {
	if blob.Local {
		return localDependencyNote
	}
	if blob.FromBase {
		return env.dependencyFallbackNote()
	}
	return ""
}

func (env Env) fileStats(ctx context.Context, raw json.RawMessage) (string, error) {
	d, err := env.fileStatsData(ctx, raw)
	if err != nil {
		return "", err
	}
	rel, blob, notes := d.path, d.blob, d.notes
	if blob.Binary {
		var b strings.Builder
		b.WriteString(notesText(notes))
		b.WriteString(fmt.Sprintf("%s: binary file, %d bytes\n", rel, blob.Size))
		for _, n := range d.extraNotes {
			b.WriteString(n + "\n")
		}
		return capOutput(b.String(), env.cap()), nil
	}
	var b strings.Builder
	b.WriteString(notesText(notes))
	b.WriteString(d.summary + "\n")
	for _, n := range d.extraNotes {
		b.WriteString(n + "\n")
	}
	limit := env.cap()
	for i := d.start; i > 0 && i <= d.end; i++ {
		b.WriteString(fmt.Sprintf("%d:%d\n", i, utf8.RuneCountInString(d.lines[i-1])))
		if b.Len() > limit {
			break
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
	q, err := parseFindArgs(raw)
	if err != nil {
		return "", err
	}
	lines, deps, err := env.queryFilesParsed(ctx, q)
	if err != nil {
		return "", err
	}
	if deps != nil {
		return env.renderDependencyFiles(*deps), nil
	}
	for i, p := range lines {
		if strings.ContainsAny(p, "\r\n\t\\\"") {
			lines[i] = strconv.Quote(p)
		}
	}
	result := strings.Join(lines, "\n")
	if result != "" {
		result += "\n"
	}
	if q.Base {
		result = baseFindPrefix(env.baseRevision()) + result
	}
	return capOutput(result, env.cap()), nil
}

func (env Env) gitLog(ctx context.Context, raw json.RawMessage) (string, error) {
	d, err := env.gitLogData(ctx, raw)
	if err != nil {
		return "", err
	}
	return capOutput(notesText(d.notes)+d.history, env.cap()), nil
}

func (env Env) blame(ctx context.Context, raw json.RawMessage) (string, error) {
	d, err := env.blameData(ctx, raw)
	if err != nil {
		return "", err
	}
	return capOutput(notesText(d.notes)+d.history, env.cap()), nil
}

type grepOptions struct {
	pattern         string
	glob            string
	maxResults      int
	context         int
	contextExplicit bool
	ignoreCase      bool
	mode            string
	offset          int
	base            bool
}

type grepArgs struct {
	Pattern    string `json:"pattern"`
	Glob       string `json:"glob"`
	MaxResults *int   `json:"max_results"`
	Context    *int   `json:"context"`
	IgnoreCase *bool  `json:"ignore_case"`
	Mode       string `json:"mode"`
	Offset     *int   `json:"offset"`
	Base       *bool  `json:"base"`
}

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
		o.contextExplicit = true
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
	if a.Base != nil {
		o.base = *a.Base
	}
	return o, notes, nil
}

type grepEntry struct {
	binary   bool
	path     string
	line     int
	column   int
	matchLen int
	text     string
	match    bool
}

type grepUnit struct {
	path    string
	line    int
	entries []grepEntry
}

type pathCount struct {
	path  string
	count int
}

func (env Env) grep(ctx context.Context, raw json.RawMessage) (string, error) {
	o, notes, err := parseGrepArgs(raw)
	if err != nil {
		return "", err
	}
	result, err := env.queryGrep(ctx, o, notes)
	if err != nil {
		return "", err
	}
	return result.render(o, env.cap()), nil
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

func parseGrepCounts(out string) []pathCount {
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
		return grepEntry{path: binPath, binary: true, line: 1, text: "[binary file matches]", match: true}, true, lineOK
	}
	if known[binPath] {
		return grepEntry{path: binPath, binary: true, line: 1, text: "[binary file matches]", match: true}, true, false
	}
	return grepEntry{}, false, false
}

func parseGrepLine(raw string, known map[string]bool) (grepEntry, bool, bool) {
	var candidates []grepEntry
	for i := 0; i < len(raw); i++ {
		sep := raw[i]
		if sep != ':' && sep != '-' {
			continue
		}
		if i == 0 {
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
		if err != nil || num < 1 {
			continue
		}
		if sep == '-' {
			candidates = append(candidates, grepEntry{path: raw[:i], line: num, text: raw[j+1:], match: false})
			continue
		}
		k := j + 1
		for k < len(raw) && raw[k] >= '0' && raw[k] <= '9' {
			k++
		}
		if k == j+1 || k >= len(raw) || raw[k] != ':' {
			continue
		}
		col, err := strconv.Atoi(raw[j+1 : k])
		if err != nil || col < 1 {
			continue
		}
		text := raw[k+1:]
		if col-1 > len(text) {
			continue
		}
		candidates = append(candidates, grepEntry{path: raw[:i], line: num, column: col, text: text, match: true})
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

func grepContentHeader(total, files, shown, offset int) string {
	return fmt.Sprintf("Found %d matches in %d files (showing %d, offset %d)", total, files, shown, offset)
}

func grepContentHint(offset, end, total int) string {
	if end >= total {
		return ""
	}
	return fmt.Sprintf("Showing matches %d-%d of %d. Use offset=%d to continue.\n", offset+1, end, total, end)
}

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
	if total == 0 {
		header := grepContentHeader(0, 0, 0, 0)
		hint := grepNoMatchHint(o)
		if len(head)+len(header)+1+len(hint) <= limit {
			return head + header + "\n" + hint
		}
		return boundGrepOutput(head+header+"\n", limit)
	}
	page := units[offset:]
	if len(page) > o.maxResults {
		page = page[:o.maxResults]
	}
	page, excerpted, unlocated := windowGrepPage(page)
	unitSizes := func(items []grepUnit) []int {
		sizes := make([]int, len(items))
		for i := range items {
			for _, e := range items[i].entries {
				sizes[i] += len(e.path) + len(strconv.Itoa(e.line)) + len(e.text) + 3 // two separators and a newline
			}
		}
		return sizes
	}
	sizes := unitSizes(page)
	hintFor := func(n int) string {
		var suffix string
		hasExcerpt, hasUnlocated := false, false
		for i := 0; i < n; i++ {
			if excerpted[i] {
				hasExcerpt = true
			}
			if unlocated[i] {
				hasUnlocated = true
			}
		}
		if hasExcerpt {
			suffix += grepSnippetNote
		}
		if hasUnlocated {
			suffix += grepUnlocatedNote
		}
		return suffix + grepContentHint(offset, offset+n, total)
	}
	headerFor := func(n int) string { return grepContentHeader(total, len(files), n, offset) }
	shown := fitItems(sizes, head, headerFor, hintFor, limit)
	if !o.contextExplicit && shown < len(page) {
		if plain, hadContext := stripGrepContext(page); hadContext {
			if plainShown := fitItems(unitSizes(plain), head, headerFor, hintFor, limit); plainShown > shown {
				page = plain
				shown = plainShown
			}
		}
	}
	if shown == 0 && len(page) > 0 {
		u := page[0]
		header := grepContentHeader(total, len(files), 1, offset)
		hint := grepContentHint(offset, offset+1, total)
		budget := limit - len(head) - len(header) - 1 - len(hint)
		return boundGrepOutput(head+header+"\n"+renderOversizeGrepUnit(u, offset, total, budget)+hint, limit)
	}
	header := grepContentHeader(total, len(files), shown, offset)
	hint := hintFor(shown)
	return boundGrepOutput(head+header+"\n"+compactGrepPage(page[:shown])+hint, limit)
}

func stripGrepContext(page []grepUnit) ([]grepUnit, bool) {
	hadContext := false
	out := make([]grepUnit, len(page))
	for i, u := range page {
		entries := make([]grepEntry, 0, 1)
		for _, e := range u.entries {
			if e.match {
				entries = append(entries, e)
			} else {
				hadContext = true
			}
		}
		out[i] = grepUnit{path: u.path, line: u.line, entries: entries}
	}
	return out, hadContext
}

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
		if e.column > 0 {
			snippet, _, _ := centerGrepSnippet(e.text, e.column, e.matchLen, room)
			return prefix + snippet + "\n"
		}
		return prefix + cutText(e.text, room) + "\n"
	}
	return ""
}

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

func grepFilesHeader(total, shown, offset int) string {
	return fmt.Sprintf("Found %d files (showing %d, offset %d)", total, shown, offset)
}

func grepFilesHint(offset, end, total int) string {
	if end >= total {
		return ""
	}
	return fmt.Sprintf("Showing files %d-%d of %d. Use offset=%d to continue.\n", offset+1, end, total, end)
}

func renderGrepFiles(o grepOptions, files []string, notes []string, limit int) string {
	total := len(files)
	offset := o.offset
	if offset > total {
		offset = total
	}
	head := notesText(notes)
	if total == 0 {
		header := grepFilesHeader(0, 0, 0)
		hint := grepNoMatchHint(o)
		if len(head)+len(header)+1+len(hint) <= limit {
			return head + header + "\n" + hint
		}
		return boundGrepOutput(head+header+"\n", limit)
	}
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
		return boundGrepOutput(head+header+"\n"+cutText(page[0], room)+"\n"+hint, limit)
	}
	header := grepFilesHeader(total, shown, offset)
	hint := grepFilesHint(offset, offset+shown, total)
	var b strings.Builder
	for _, p := range page[:shown] {
		b.WriteString(p + "\n")
	}
	return boundGrepOutput(head+header+"\n"+b.String()+hint, limit)
}

func grepCountHeader(total, files, shown, offset int) string {
	return fmt.Sprintf("Found %d matches in %d files (showing %d files, offset %d)", total, files, shown, offset)
}

func grepCountHint(offset, end, total int) string {
	if end >= total {
		return ""
	}
	return fmt.Sprintf("Showing files %d-%d of %d. Use offset=%d to continue.\n", offset+1, end, total, end)
}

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
	if len(counts) == 0 {
		header := grepCountHeader(0, 0, 0, 0)
		hint := grepNoMatchHint(o)
		if len(head)+len(header)+1+len(hint) <= limit {
			return head + header + "\n" + hint
		}
		return boundGrepOutput(head+header+"\n", limit)
	}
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
			return boundGrepOutput(head+header+"\n"+cutText(full, lineRoom)+"\n"+hint, limit)
		}
		room := avail - len(suffix)
		return boundGrepOutput(head+header+"\n"+cutText(page[0].path, room)+suffix+hint, limit)
	}
	header := grepCountHeader(total, len(counts), shown, offset)
	hint := grepCountHint(offset, offset+shown, len(counts))
	var b strings.Builder
	for _, c := range page[:shown] {
		fmt.Fprintf(&b, "%s:%d\n", c.path, c.count)
	}
	return boundGrepOutput(head+header+"\n"+b.String()+hint, limit)
}
