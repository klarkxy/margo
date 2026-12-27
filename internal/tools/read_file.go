package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/agent"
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

func readWindow(start, end int, given bool, total, maxLines int) (int, int, bool, error) {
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
		if span > maxLines {
			hi := start + maxLines - 1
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

// Numbered lines have a minimum of five columns, two spaces and a newline.
func readLineBytes(no int, text string) int {
	if no < 100000 {
		return len(text) + 8
	}
	var buf [24]byte
	return len(text) + 3 + len(strconv.AppendInt(buf[:0], int64(no), 10))
}

func writeLineNumber(out *strings.Builder, no int) {
	var buf [24]byte
	digits := strconv.AppendInt(buf[:0], int64(no), 10)
	if len(digits) < 5 {
		out.WriteString("     "[:5-len(digits)])
	}
	out.Write(digits)
	out.WriteString("  ")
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
	// Complete reads know the end line and size up front. Only partial
	// reads and post-pagination folding need a second buffer.
	var pending strings.Builder
	body := &pending
	direct := p.complete && (p.wide || p.batch || len(p.visible) == 0)
	if direct {
		out.Grow(max(0, p.measured-out.Len()))
		out.WriteString(p.header(p.hi))
		out.WriteString(extra)
		body = &out
	}
	// The last possible line has the widest line number. Check exact
	// header and footer lengths only near the end of a partial page.
	var maxMeta int
	if !p.complete {
		limited := p
		limited.limited = true
		maxMeta = len(p.header(p.hi)) + max(len(p.footer(p.hi)), len(limited.footer(p.hi)))
	}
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
			width = readLineBytes(no, text)
		}
		if !p.complete && limit-fixed-body.Len()-width < maxMeta {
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
					writeLineNumber(&out, no)
					out.WriteString(text[:min(len(text), max(0, limit-out.Len()))])
					out.WriteByte('\n')
					return fitBudget(out.String(), limit)
				}
			}
		}
		if marker != "" {
			body.WriteString(marker)
		} else {
			writeLineNumber(body, no)
			body.WriteString(text)
			body.WriteByte('\n')
		}
		last = end
		if shortFooter != "" {
			break
		}
		no = end
	}
	if !direct {
		out.WriteString(p.header(last))
		out.WriteString(extra)
		if p.wide || p.batch {
			out.WriteString(body.String())
		} else {
			out.WriteString(p.compactBody(body.String()))
		}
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
	measured        int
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
	p.measured = p.renderBudget(limit + 1)
	p.complete = p.measured <= limit
	return fitBudget(p.render(limit), limit)
}

func (p preparedRead) render(limit int) string {
	if p.outline {
		return renderOutline(p.prefix, p.lines, p.lo, p.hi, limit, p.notes, p.extra, p.complete, p.limited)
	}
	return p.renderBody(limit)
}

func (env Env) isWideRead() bool {
	return env.PageCap <= 0 && env.cap() == agent.ProgramOutputCap
}

func (env Env) buildPreparedRead(rel, content, pathNote string, a rangeArgs, base bool, extra []string) (preparedRead, error) {
	prefix := rel
	if base {
		prefix = "base version of " + rel
	}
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
	lines := env.cache.sourceLines(rel, base, content)
	total := len(lines)
	given := a.StartLine != nil || a.EndLine != nil
	wide := env.isWideRead()
	maxLines := defaultReadLines
	if wide {
		maxLines = wideDefaultReadLines
	}
	lo, hi, limited, err := readWindow(start, end, given, total, maxLines)
	if err != nil {
		if base && start > total && total > 0 {
			return preparedRead{}, fmt.Errorf("%w in the base version. Use base line numbers from grep(base=true) or omit the range", err)
		}
		return preparedRead{}, err
	}
	return preparedRead{
		wide:    wide,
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
	p, err := env.buildPreparedRead(rel, content, pathNote, a, false, extra)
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
	return env.buildPreparedRead(rel, content, pathNote, a, true, nil)
}

func (env Env) needsOversizeLineRawFallback(p preparedRead) bool {
	if env.Outputs == nil || env.PageCap <= 0 || env.rawCap() != agent.ProgramOutputCap || p.outline {
		return false
	}
	pageCap := env.cap()
	for no := p.lo; no <= p.hi; no++ {
		if len(p.lines[no-1]) > pageCap {
			return true
		}
	}
	return false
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
	if env.needsOversizeLineRawFallback(p) {
		p.wide = true
		return p.renderSingle(env.rawCap()), nil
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
	if env.needsOversizeLineRawFallback(p) {
		p.wide = true
		return p.renderSingle(env.rawCap()), nil
	}
	return p.renderSingle(env.cap()), nil
}

// Count the complete section before water filling. A continuation footer is
// needed only when the allocated share cannot hold that section.
func (p preparedRead) renderBudget(limit int) int {
	size := len(notesText(p.notes))
	for _, note := range p.extra {
		size += len(note) + 1
	}
	prefix := p.prefix
	if p.outline {
		prefix += " [outline]"
	}
	total := len(p.lines)
	if total == 0 {
		return size + len(prefix) + len(" (0 lines)\n(End of file - total 0 lines)\n")
	}
	size += len(fmt.Sprintf("%s (lines %d-%d of %d)\n", prefix, p.lo, p.hi, total))
	if p.outline {
		matched := 0
		for no, line := range outlineLines(p.prefix, p.lines, p.lo, p.hi) {
			size += readLineBytes(no, line)
			matched++
			if size >= limit {
				return limit
			}
		}
		return size + len(outlineFooter(p.lo, p.hi, total, matched, p.hi, p.limited, false))
	}
	size += len(p.footer(p.hi))
	for no := p.lo; no <= p.hi && size < limit; no++ {
		if end, marker := p.foldAt(no); marker != "" {
			size += len(marker)
			no = end
			continue
		}
		text := p.lines[no-1]
		if !p.wide {
			text = clipLine(text)
		}
		size += readLineBytes(no, text)
	}
	return min(size, limit)
}
