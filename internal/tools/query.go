package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/codefs"
)

type fileMetrics struct {
	Lines      int
	Characters int
	Bytes      int64
	Longest    int
	Binary     bool
}

type metadataData struct {
	metrics                fileMetrics
	path, summary, history string
	notes, lines           []string
	blob                   FileBlob
	extraNotes             []string
	start, end             int
}

func (env Env) fileStatsData(ctx context.Context, raw json.RawMessage) (metadataData, error) {
	var a struct {
		Path      string `json:"path"`
		StartLine *int   `json:"start_line"`
		EndLine   *int   `json:"end_line"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return metadataData{}, fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	rel, pathNote, err := env.cleanPath(a.Path)
	if err != nil {
		return metadataData{}, err
	}
	var notes []string
	if pathNote != "" {
		notes = append(notes, pathNote)
	}
	start, end, rangeNotes, err := repairRange(a.StartLine, a.EndLine)
	if err != nil {
		return metadataData{}, err
	}
	notes = append(notes, rangeNotes...)
	entry, err := env.headEntry(ctx, rel)
	if err != nil {
		return metadataData{}, err
	}
	blob := entry.blob
	d := metadataData{path: rel, notes: notes, blob: blob, extraNotes: env.headEntryNotes(entry)}
	if blob.Binary {
		d.metrics = fileMetrics{Binary: true, Bytes: blob.Size}
		d.summary = fmt.Sprintf("%s: binary file, %d bytes", rel, blob.Size)
		return d, nil
	}
	d.lines = env.cache.sourceLines(rel, false, blob.Content)
	longest := 0
	for _, line := range d.lines {
		longest = max(longest, utf8.RuneCountInString(line))
	}
	d.metrics = fileMetrics{Lines: len(d.lines), Characters: utf8.RuneCountInString(blob.Content), Bytes: int64(len(blob.Content)), Longest: longest}
	d.summary = fmt.Sprintf("%s: %d lines, %d characters, %d bytes, longest line %d chars",
		rel, d.metrics.Lines, d.metrics.Characters, d.metrics.Bytes, d.metrics.Longest)
	if a.StartLine != nil || a.EndLine != nil {
		if start > max(1, len(d.lines)) {
			return metadataData{}, fmt.Errorf("start_line %d is beyond the end of the file (%d lines)", start, len(d.lines))
		}
		if end <= 0 || end > len(d.lines) {
			end = len(d.lines)
		}
		d.start, d.end = start, end
	}
	return d, nil
}

func (env Env) gitLogData(ctx context.Context, raw json.RawMessage) (metadataData, error) {
	var a struct {
		Path string `json:"path"`
		Max  *int   `json:"max"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return metadataData{}, fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	rel, pathNote, err := env.cleanPath(a.Path)
	if err != nil {
		return metadataData{}, err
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
	b := env.backend()
	hp, ok := b.(codefs.HistoryProvider)
	if !ok {
		return metadataData{}, fmt.Errorf("git_log is not supported by filesystem backend %q", b.Name())
	}
	out, err := hp.GitLog(ctx, rel, max)
	if err != nil {
		return metadataData{}, err
	}
	return metadataData{path: rel, notes: notes, history: out, end: max}, nil
}

func (env Env) blameData(ctx context.Context, raw json.RawMessage) (metadataData, error) {
	var a rangeArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return metadataData{}, fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	rel, pathNote, err := env.cleanPath(a.Path)
	if err != nil {
		return metadataData{}, err
	}
	var notes []string
	if pathNote != "" {
		notes = append(notes, pathNote)
	}
	start, end, rangeNotes, err := repairRange(a.StartLine, a.EndLine)
	if err != nil {
		return metadataData{}, err
	}
	notes = append(notes, rangeNotes...)
	// The range of a blame must name lines that exist. An end_line of 0
	// means "to the end of the file", which git does not accept as a line
	// number, so the range is clamped to the lines of the file.
	content, origin, _, readErr := env.readHeadFile(ctx, rel)
	if readErr != nil {
		return metadataData{}, fmt.Errorf("blame %s: %s", rel, env.sanitize(readErr.Error()))
	}
	if origin != "" {
		return metadataData{}, fmt.Errorf("blame %s: file is missing from the reviewed head", rel)
	}
	lines := env.cache.sourceLines(rel, false, content)
	total := len(lines)
	if total == 0 {
		return metadataData{}, fmt.Errorf("blame %s: the file has no lines", rel)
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
	b := env.backend()
	hp, ok := b.(codefs.HistoryProvider)
	if !ok {
		return metadataData{}, fmt.Errorf("blame is not supported by filesystem backend %q", b.Name())
	}
	out, err := hp.Blame(ctx, rel, start, end)
	if err != nil {
		return metadataData{}, err
	}
	return metadataData{path: rel, notes: notes, history: out, lines: lines, start: start, end: end}, nil
}

func (env Env) queryFilesParsed(ctx context.Context, a findArgs) ([]string, *depWalkResult, error) {
	if a.Base {
		lines, err := env.queryBaseFiles(ctx, a.Glob)
		return lines, nil, err
	}
	env = env.withSensitivePaths()
	if env.localDependencyGlob(a.Glob) {
		res, err := env.dependencyFiles(ctx, a.Glob)
		return nil, &res, err
	}
	if env.systemCacheGlob(a.Glob) {
		res, fromRepo, err := env.systemCacheDependencyFiles(ctx, a.Glob)
		if err != nil {
			return nil, nil, err
		}
		if fromRepo {
			lines := make([]string, len(res.files))
			for i, f := range res.files {
				lines[i] = f.path
			}
			return lines, nil, ctx.Err()
		}
		return nil, &res, ctx.Err()
	}
	lines, err := env.backend().FindFiles(ctx, a.Glob)
	if err != nil {
		return nil, nil, err
	}
	lines = env.filterAllowedPaths(lines)
	slices.Sort(lines)
	return lines, nil, ctx.Err()
}

type grepResult struct {
	units  []grepUnit
	counts []pathCount
	notes  []string
	hit    bool
}

func (env Env) queryGrep(ctx context.Context, o grepOptions, notes []string) (grepResult, error) {
	env = env.withSensitivePaths()
	adaptive := o.mode == "content" && !o.contextExplicit
	reqContext := o.context
	if adaptive {
		reqContext = adaptiveGrepContext
	}
	var matches []GrepMatch
	var err error
	b := env.backend()
	if o.base {
		baseRev := env.baseRevision()
		if baseRev == "" {
			return grepResult{}, fmt.Errorf("no base version is available")
		}
		cleanGlob, gerr := env.normalizeBaseGlob(o.glob, true)
		if gerr != nil {
			return grepResult{}, gerr
		}
		req := GrepRequest{Pattern: o.pattern, Glob: cleanGlob, IgnoreCase: o.ignoreCase, Context: reqContext, Mode: o.mode, ExcludePath: env.deniedPath}
		if s, ok := b.(codefs.Searcher); ok {
			matches, err = s.GrepBase(ctx, req)
		} else {
			matches, err = codefs.FallbackGrep(ctx, b, true, req)
		}
		if err != nil {
			return grepResult{}, err
		}
		notes = prependBaseGrepNotes(baseRev, notes)
	} else {
		if env.localDependencyGlob(o.glob) {
			return env.queryDependencyGrep(ctx, o, notes)
		}
		if env.systemCacheGlob(o.glob) {
			res, fromRepo, err := env.systemCacheDependencyFiles(ctx, o.glob)
			if err != nil {
				return grepResult{}, err
			}
			if !fromRepo {
				return env.grepWalkResult(ctx, res, o, notes)
			}
		}
		req := GrepRequest{Pattern: o.pattern, Glob: o.glob, IgnoreCase: o.ignoreCase, Context: reqContext, Mode: o.mode, ExcludePath: env.deniedPath}
		if s, ok := b.(codefs.Searcher); ok {
			matches, err = s.Grep(ctx, req)
		} else {
			matches, err = codefs.FallbackGrep(ctx, b, false, req)
		}
		if err != nil {
			return grepResult{}, err
		}
	}
	var entries []grepEntry
	counts := map[string]int{}
	var matchRe *regexp.Regexp
	if o.mode == "content" {
		matchRe = compileGrepRegex(o.pattern, o.ignoreCase)
	}
	for _, m := range matches {
		if err := ctx.Err(); err != nil {
			return grepResult{}, err
		}
		if env.deniedPath(m.Path) {
			continue
		}
		if o.mode == "content" {
			if m.Binary {
				m.Text = "[binary file matches]"
			}
			col, matchLen := m.Column, 0
			if m.IsHit && !m.Binary {
				col, matchLen = locateGrepMatch(matchRe, m.Text, col)
			}
			inDiff := false
			if !o.base && m.IsHit && !m.Binary && len(m.Text) <= maxGrepSnippetBytes {
				text, ok := env.VisibleHead[m.Path][m.Line]
				inDiff = ok && text == m.Text
			}
			entries = append(entries, grepEntry{path: m.Path, line: m.Line, column: col, matchLen: matchLen, text: m.Text, binary: m.Binary, match: m.IsHit, inDiff: inDiff})
		} else if m.IsHit {
			counts[m.Path] += max(1, m.Count)
		}
	}
	r := grepResult{notes: notes}
	if o.mode == "content" {
		ctxLines := reqContext
		if adaptive {
			entries, ctxLines = applyAdaptiveGrepContext(entries, ctxLines)
		}
		r.units = buildGrepUnits(entries, ctxLines)
	} else {
		for path, count := range counts {
			r.counts = append(r.counts, pathCount{path, count})
		}
		slices.SortFunc(r.counts, func(a, b pathCount) int { return cmp.Compare(a.path, b.path) })
	}
	return r, ctx.Err()
}

func applyAdaptiveGrepContext(entries []grepEntry, ctxLines int) ([]grepEntry, int) {
	matchCount := 0
	for _, e := range entries {
		if e.match {
			matchCount++
		}
	}
	if matchCount > 0 && matchCount <= adaptiveGrepMaxMatches {
		return entries, ctxLines
	}
	kept := entries[:0]
	for _, e := range entries {
		if e.match {
			kept = append(kept, e)
		}
	}
	return kept, 0
}

func (r grepResult) render(o grepOptions, limit int) string {
	switch o.mode {
	case "files":
		files := make([]string, len(r.counts))
		for i, c := range r.counts {
			files[i] = c.path
		}
		return renderGrepFiles(o, files, r.notes, limit)
	case "count":
		return renderGrepCount(o, r.counts, r.notes, limit)
	default:
		return renderGrepContent(o, r.units, r.notes, limit)
	}
}
