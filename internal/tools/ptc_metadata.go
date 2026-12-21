package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/agent"
)

type fileMetrics struct {
	Lines      int   `json:"lines"`
	Characters int   `json:"characters"`
	Bytes      int64 `json:"bytes"`
	Longest    int   `json:"longest"`
	Binary     bool  `json:"binary"`
}
type metadataData struct {
	metrics                fileMetrics
	path, summary, history string
	notes, lines           []string
	blob                   FileBlob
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
	start, end, rangeNotes := repairRange(a.StartLine, a.EndLine)
	notes = append(notes, rangeNotes...)
	blob, err := env.headBlob(ctx, rel)
	if err != nil {
		return metadataData{}, err
	}
	d := metadataData{path: rel, notes: notes, blob: blob}
	if blob.Binary {
		d.metrics = fileMetrics{Binary: true, Bytes: blob.Size}
		d.summary = fmt.Sprintf("%s: binary file, %d bytes", rel, blob.Size)
		return d, nil
	}
	d.lines = splitLines(blob.Content)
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

func (env Env) gitLogData(ctx context.Context, raw json.RawMessage, lookahead bool) (metadataData, error) {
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
	limit := max
	if lookahead && max < math.MaxInt {
		limit++
	}
	out, err := env.backend().GitLog(ctx, rel, limit)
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
	start, end, rangeNotes := repairRange(a.StartLine, a.EndLine)
	notes = append(notes, rangeNotes...)
	// The range of a blame must name lines that exist. An end_line of 0
	// means "to the end of the file", which git does not accept as a line
	// number, so the range is clamped to the lines of the file.
	content, origin, readErr := env.readHeadFile(ctx, rel)
	if readErr != nil {
		return metadataData{}, fmt.Errorf("blame %s: %s", rel, env.sanitize(readErr.Error()))
	}
	if origin != "" {
		return metadataData{}, fmt.Errorf("blame %s: file is missing from the reviewed head", rel)
	}
	lines := splitLines(content)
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
	out, err := env.backend().Blame(ctx, rel, start, end)
	if err != nil {
		return metadataData{}, err
	}
	return metadataData{path: rel, notes: notes, history: out, lines: lines, start: start, end: end}, nil
}

type metadataPage struct {
	Items     []metadataItem `json:"items"`
	Truncated bool           `json:"truncated"`
	Next      int            `json:"next_start_line,omitempty"`
}

type metadataItem struct {
	TextClipped bool         `json:"text_clipped,omitempty"`
	Stats       *fileMetrics `json:"stats,omitempty"`
	Path        string       `json:"path"`
	Version     string       `json:"version"`
	Kind        string       `json:"kind"`
	Line        int          `json:"line,omitempty"`
	Text        *string      `json:"text,omitempty"`
	Summary     string       `json:"summary,omitempty"`
	Characters  *int         `json:"characters,omitempty"`
}

func (env Env) metadataJSON(ctx context.Context, name string, raw json.RawMessage) (json.RawMessage, error) {
	var d metadataData
	var err error
	switch name {
	case "file_stats":
		d, err = env.fileStatsData(ctx, raw)
	case "git_log":
		d, err = env.gitLogData(ctx, raw, true)
	case "blame":
		d, err = env.blameData(ctx, raw)
	default:
		return nil, fmt.Errorf("unknown metadata tool %q", name)
	}
	if err != nil {
		return nil, err
	}
	item := metadataItem{Path: d.path, Version: "head", Kind: name}
	if d.blob.Local {
		item.Version = "local"
	} else if d.blob.FromBase {
		item.Version = "base"
	}
	page := metadataPage{Items: []metadataItem{}}
	budget := env.cap()
	add := func(row metadataItem) bool {
		encoded, _ := json.Marshal(row)
		budget -= len(encoded) + 1
		if budget < 0 {
			page.Truncated = true
			page.Next = row.Line
			return false
		}
		page.Items = append(page.Items, row)
		return true
	}
	if name == "file_stats" {
		item.Stats = &d.metrics
		if add(item) {
			item.Stats = nil
			for i := d.start; i > 0 && i <= d.end; i++ {
				chars := utf8.RuneCountInString(d.lines[i-1])
				item.Line, item.Characters = i, &chars
				if !add(item) {
					break
				}
			}
		}
	} else {
		line := d.start
		for i, row := range splitLines(d.history) {
			if name == "git_log" && i >= d.end {
				page.Truncated = true
				break
			}
			item.Summary = row
			if name == "blame" {
				if row == "[partial blame]" {
					page.Truncated = true
					continue
				}
				if line > d.end {
					break
				}
				item.Line, item.Text = line, &d.lines[line-1]
				var matched bool
				item.Summary, matched = strings.CutSuffix(row, " "+*item.Text)
				if !matched {
					return nil, fmt.Errorf("blame %s: source mismatch at line %d", d.path, line)
				}
				line++
			}
			if !add(item) {
				if name == "blame" && len(page.Items) == 0 {
					return clippedBlamePage(item, d.end, env.cap())
				}
				break
			}
		}
		if name == "blame" && line <= d.end && page.Next == 0 {
			page.Truncated, page.Next = true, line
		}
	}
	// A range page must fit the summary and at least one complete line count.
	minimum := 0
	if name == "file_stats" {
		minimum = 1
		if d.start > 0 && d.start <= d.end {
			minimum++
		}
	}
	for {
		if len(page.Items) < minimum {
			return nil, agent.ErrReadBudget
		}
		out, err := json.Marshal(page)
		if len(out) <= env.cap() {
			return out, err
		}
		n := len(page.Items)
		if n == 0 {
			if page.Next != 0 {
				page.Next = 0
				continue
			}
			return nil, fmt.Errorf("metadata output cap too small")
		}
		if name == "blame" && n == 1 {
			return clippedBlamePage(page.Items[0], d.end, env.cap())
		}
		page.Truncated, page.Next = true, page.Items[n-1].Line
		page.Items = page.Items[:n-1]
	}
}

// Fit the first row including its attribution, clipping flag and cursor. JSON
// escaping can expand a single source byte into six bytes on the wire.
func clippedBlamePage(row metadataItem, end, limit int) (json.RawMessage, error) {
	source := *row.Text
	prefix := ""
	row.Text = &prefix
	row.TextClipped = true
	page := metadataPage{Items: []metadataItem{row}, Truncated: true}
	if row.Line < end {
		page.Next = row.Line + 1
	}
	best, err := json.Marshal(page)
	if err != nil || len(best) > limit {
		return nil, agent.ErrReadBudget
	}
	lo, hi := 0, min(len(source), limit-len(best))
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		prefix = source[:trimIncompleteUTF8(source, mid)]
		data, err := json.Marshal(page)
		if err != nil {
			return nil, err
		}
		if len(data) > limit {
			hi = mid - 1
		} else {
			lo = mid
			best = data
		}
	}
	return best, nil
}
