package tools

import (
	"fmt"
	"iter"
	"path"
	"strings"
)

var outlineKeywords = []string{
	"func ",
	"type ",
	"package ",
	"def ",
	"class ",
	"struct ",
	"enum ",
	"interface ",
	"record ",
	"object ",
	"actor ",
	"trait ",
	"impl ",
	"impl<",
	"mod ",
	"fn ",
	"function ",
	"namespace ",
	"protocol ",
	"extension ",
	"fun ",
	"const ",
	"CREATE TABLE ",
	"CREATE INDEX ",
	"CREATE VIEW ",
	"CREATE FUNCTION ",
}

var outlineModifiers = []string{
	"pub ",
	"public ",
	"private ",
	"protected ",
	"internal ",
	"export ",
	"default ",
	"abstract ",
	"final ",
	"sealed ",
	"open ",
	"data ",
	"static ",
	"override ",
	"virtual ",
	"extern ",
	"unsafe ",
	"async ",
	"suspend ",
	"inline ",
	"readonly ",
}

func isMarkdownPath(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".md", ".markdown", ".mdx":
		return true
	default:
		return false
	}
}

func isTOMLSectionLine(trimmed string) bool {
	if !strings.HasPrefix(trimmed, "[") || len(trimmed) < 3 {
		return false
	}
	if strings.HasPrefix(trimmed, "[[") {
		end := strings.Index(trimmed[2:], "]]")
		if end <= 0 {
			return false
		}
		tail := strings.TrimSpace(trimmed[2+end+2:])
		return tail == "" || strings.HasPrefix(tail, "#")
	}
	end := strings.IndexByte(trimmed[1:], ']')
	if end <= 0 {
		return false
	}
	tail := strings.TrimSpace(trimmed[1+end+1:])
	return tail == "" || strings.HasPrefix(tail, "#")
}

func stripOutlineModifiers(s string) (rest string, stripped bool) {
	rest = s
	for {
		matched := false
		if strings.HasPrefix(rest, "pub(") {
			if end := strings.IndexByte(rest, ')'); end > 4 && end+1 < len(rest) && rest[end+1] == ' ' {
				rest = strings.TrimLeft(rest[end+2:], " \t")
				stripped = true
				matched = true
				continue
			}
		}
		for _, mod := range outlineModifiers {
			if strings.HasPrefix(rest, mod) {
				rest = strings.TrimLeft(rest[len(mod):], " \t")
				stripped = true
				matched = true
				break
			}
		}
		if !matched {
			break
		}
	}
	return rest, stripped
}

func isOutlineLine(line string, allowMarkdownHeading bool) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "/*") || strings.HasPrefix(trimmed, "*") {
		return false
	}
	indent := len(line) - len(strings.TrimLeft(line, " \t"))
	if allowMarkdownHeading && indent == 0 && strings.HasPrefix(trimmed, "#") {
		hashes := 0
		for hashes < len(trimmed) && trimmed[hashes] == '#' {
			hashes++
		}
		if hashes >= 1 && hashes <= 4 && hashes < len(trimmed) && trimmed[hashes] == ' ' {
			return true
		}
	}
	if indent == 0 && isTOMLSectionLine(trimmed) {
		return true
	}
	if indent > 4 {
		return false
	}
	rest, hadMod := stripOutlineModifiers(trimmed)
	for _, kw := range outlineKeywords {
		if kw == "const " && !hadMod {
			continue
		}
		if strings.HasPrefix(rest, kw) {
			return true
		}
	}
	if hadMod && strings.Contains(rest, "(") &&
		(strings.HasSuffix(rest, "{") || strings.HasSuffix(rest, "}") || strings.HasSuffix(rest, ")")) &&
		!strings.HasPrefix(rest, "if ") && !strings.HasPrefix(rest, "if(") &&
		!strings.HasPrefix(rest, "for ") && !strings.HasPrefix(rest, "for(") &&
		!strings.HasPrefix(rest, "while ") && !strings.HasPrefix(rest, "while(") &&
		!strings.HasPrefix(rest, "switch ") && !strings.HasPrefix(rest, "switch(") &&
		!strings.HasPrefix(rest, "return ") {
		return true
	}
	return false
}

func renderOutline(prefix string, lines []string, lo, hi, limit int, notes, extra []string, complete bool) string {
	total := len(lines)
	limited := hi < total && hi-lo+1 >= defaultReadLines
	if total == 0 {
		var out strings.Builder
		out.WriteString(notesText(notes))
		out.WriteString(prefix + " [outline] (0 lines)\n")
		for _, n := range extra {
			out.WriteString(n + "\n")
		}
		out.WriteString("(End of file - total 0 lines)\n")
		return out.String()
	}

	notesStr := notesText(notes)
	var extraBuf strings.Builder
	for _, n := range extra {
		extraBuf.WriteString(n + "\n")
	}
	extraStr := extraBuf.String()
	header := func(last int) string {
		return fmt.Sprintf("%s [outline] (lines %d-%d of %d)\n", prefix, lo, last, total)
	}

	var body strings.Builder
	used := len(notesStr) + len(extraStr)
	matched := 0
	truncated := false
	lastShown := lo - 1
	for no, line := range outlineLines(prefix, lines, lo, hi) {
		entry := fmt.Sprintf("%5d  %s\n", no, line)
		if !complete && matched > 0 && used+len(entry)+len(header(no))+len(outlineFooter(lo, hi, total, matched+1, no, limited, true)) > limit {
			truncated = true
			break
		}
		body.WriteString(entry)
		used += len(entry)
		matched++
		lastShown = no
	}

	headerEnd := hi
	if truncated && lastShown >= lo {
		headerEnd = lastShown
	}

	var out strings.Builder
	out.WriteString(notesStr)
	out.WriteString(header(headerEnd))
	out.WriteString(extraStr)
	out.WriteString(body.String())

	out.WriteString(outlineFooter(lo, hi, total, matched, lastShown, limited, truncated))
	return out.String()
}

func outlineLines(prefix string, lines []string, lo, hi int) iter.Seq2[int, string] {
	return func(yield func(int, string) bool) {
		isMD := isMarkdownPath(strings.TrimPrefix(prefix, "base version of "))
		start := lo
		if isMD {
			start = 1
		} // A fence can begin before the requested range.
		var fence byte
		for no := start; no <= hi; no++ {
			line := lines[no-1]
			if isMD {
				t := strings.TrimSpace(line)
				if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
					if fence == 0 {
						fence = t[0]
					} else if fence == t[0] {
						fence = 0
					}
					continue
				}
			}
			if no >= lo && isOutlineLine(line, isMD && fence == 0) && !yield(no, clipLine(line)) {
				return
			}
		}
	}
}

func outlineFooter(lo, hi, total, matched, lastShown int, limited, truncated bool) string {
	switch {
	case truncated:
		return fmt.Sprintf("Output capped. Outline shown through line %d of %d. Use start_line=%d to continue.\n", lastShown, total, lastShown+1)
	case limited && matched == 0:
		return fmt.Sprintf("(No matching outline declarations in lines %d-%d of %d. Use start_line=%d to continue.)\n", lo, hi, total, hi+1)
	case limited:
		return fmt.Sprintf("(Outline: %d entries in lines %d-%d of %d. Use start_line=%d to continue.)\n", matched, lo, hi, total, hi+1)
	case matched == 0:
		return fmt.Sprintf("(No matching outline declarations in lines %d-%d of %d)\n", lo, hi, total)
	default:
		return fmt.Sprintf("(Outline: %d entries in lines %d-%d of %d)\n", matched, lo, hi, total)
	}
}
