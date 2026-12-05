package tools

import (
	"fmt"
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
			// Match `export const ...` (via hadMod) without matching every local `const`.
			continue
		}
		if strings.HasPrefix(rest, kw) {
			return true
		}
	}
	// Match Java/C#/Kotlin-style modified class methods like `public void save() {`.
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

// renderOutline renders a compact line-numbered skeleton of top-level
// declarations and headings in [lo..hi] without external AST dependencies.
func renderOutline(prefix string, lines []string, lo, hi, limit int, notes, extra []string) string {
	total := len(lines)
	relPath := strings.TrimPrefix(prefix, "base version of ")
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

	isMD := isMarkdownPath(relPath)
	inFence := false
	fenceChar := byte(0)
	if isMD {
		for no := 1; no < lo && no <= total; no++ {
			t := strings.TrimSpace(lines[no-1])
			if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
				ch := t[0]
				if !inFence {
					inFence = true
					fenceChar = ch
				} else if ch == fenceChar {
					inFence = false
					fenceChar = 0
				}
			}
		}
	}

	notesStr := notesText(notes)
	var extraBuf strings.Builder
	for _, n := range extra {
		extraBuf.WriteString(n + "\n")
	}
	extraStr := extraBuf.String()
	// Reserve budget for the final header + notes + extra lines.
	headerReserve := len(notesStr) + len(fmt.Sprintf("%s [outline] (lines %d-%d of %d)\n", prefix, lo, hi, total)) + len(extraStr)

	var body strings.Builder
	used := headerReserve
	matched := 0
	truncated := false
	lastShown := lo - 1
	for no := lo; no <= hi; no++ {
		line := lines[no-1]
		if isMD {
			t := strings.TrimSpace(line)
			if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
				ch := t[0]
				if !inFence {
					inFence = true
					fenceChar = ch
				} else if ch == fenceChar {
					inFence = false
					fenceChar = 0
				}
				continue
			}
		}
		if !isOutlineLine(line, isMD && !inFence) {
			continue
		}
		entry := fmt.Sprintf("%5d  %s\n", no, clipLine(line))
		if matched > 0 && used+len(entry)+readFooterReserve > limit {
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
	out.WriteString(fmt.Sprintf("%s [outline] (lines %d-%d of %d)\n", prefix, lo, headerEnd, total))
	out.WriteString(extraStr)
	out.WriteString(body.String())

	switch {
	case truncated:
		out.WriteString(fmt.Sprintf("Output capped. Outline shown through line %d of %d. Use start_line=%d to continue.\n", lastShown, total, lastShown+1))
	case limited && matched == 0:
		out.WriteString(fmt.Sprintf("(No matching outline declarations in lines %d-%d of %d. Use start_line=%d to continue.)\n", lo, hi, total, hi+1))
	case limited:
		out.WriteString(fmt.Sprintf("(Outline: %d entries in lines %d-%d of %d. Use start_line=%d to continue.)\n", matched, lo, hi, total, hi+1))
	case matched == 0:
		out.WriteString(fmt.Sprintf("(No matching outline declarations in lines %d-%d of %d)\n", lo, hi, total))
	default:
		out.WriteString(fmt.Sprintf("(Outline: %d entries in lines %d-%d of %d)\n", matched, lo, hi, total))
	}
	return out.String()
}
