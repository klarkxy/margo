package tools

import (
	"fmt"
	"strconv"
	"strings"
)

// Compact only after selecting a page. The next offset and the set of
// matches stay stable even if the same file spans multiple pages.
func compactGrepPage(page []grepUnit) string {
	var out strings.Builder
	for len(page) > 0 {
		path := page[0].path
		n, lines := 0, 0
		for n < len(page) && page[n].path == path {
			lines += len(page[n].entries)
			n++
		}
		group := page[:n]
		page = page[n:]
		header := "File " + strconv.Quote(path) + "\n"
		if lines*len(path)-len(header) >= 64 {
			out.WriteString(header)
			path = ""
		}
		for len(group) > 0 {
			// Keep context, snippets and short searches verbatim. Only a
			// file with an explicit header can use the head-line shorthand.
			n := 0
			if path == "" {
				for n < len(group) && len(group[n].entries) == 1 && group[n].entries[0].inDiff {
					n++
				}
			}
			if n >= 8 {
				var marker strings.Builder
				writeVisibleMatches(&marker, group[:n])
				rawBytes := 0
				for _, u := range group[:n] {
					rawBytes += len(strconv.Itoa(u.line)) + len(u.entries[0].text) + 3
				}
				if marker.Len() <= rawBytes {
					out.WriteString(marker.String())
					group = group[n:]
					continue
				}
			}
			unit := group[0]
			group = group[1:]
			for _, e := range unit.entries {
				sep := '-'
				if e.match {
					sep = ':'
				}
				fmt.Fprintf(&out, "%s%c%d%c%s\n", path, sep, e.line, sep, e.text)
			}
		}
	}
	return out.String()
}

func writeVisibleMatches(out *strings.Builder, matches []grepUnit) {
	out.WriteString("[Matches in diff at head lines ")
	for i := 0; i < len(matches); {
		first := matches[i].line
		if i > 0 {
			out.WriteByte(',')
		}
		out.WriteString(strconv.Itoa(first))
		i++
		for i < len(matches) && matches[i].line == matches[i-1].line+1 {
			i++
		}
		if last := matches[i-1].line; last > first {
			out.WriteByte('-')
			out.WriteString(strconv.Itoa(last))
		}
	}
	out.WriteString("]\n")
}

// Compare original lines before clipping. Only fold contiguous runs that
// are already visible in this agent's diff. Headers, range boundaries and
// continuation hints are independent of the compact representation.
func (p preparedRead) compactBody(body string) string {
	if len(p.visible) == 0 || len(body) < 256 {
		return body
	}
	var out strings.Builder
	start, offset, keep := p.lo, 0, 0
	flush := func(end int) {
		if offset-keep >= 256 {
			fmt.Fprintf(&out, "[Same as diff: head lines %d-%d]\n", start, end)
		} else {
			out.WriteString(body[keep:offset])
		}
	}
	no := p.lo
	for line := range strings.Lines(body) {
		if text, ok := p.visible[no]; !ok || text != p.lines[no-1] {
			flush(no - 1)
			out.WriteString(line)
			keep = offset + len(line)
			start = no + 1
		}
		offset += len(line)
		no++
	}
	flush(no - 1)
	return out.String()
}

// Wide reads charge a visible run once, at its rendered size, before pagination.
func (p preparedRead) foldAt(first int) (int, string) {
	if (!p.wide && !p.batch) || len(p.visible) == 0 {
		return first, ""
	}
	end, size := first-1, 0
	for no := first; no <= p.hi; no++ {
		text, ok := p.visible[no]
		if !ok || text != p.lines[no-1] {
			break
		}
		end = no
		if !p.wide {
			text = clipLine(text)
		}
		size += readLineBytes(no, text)
	}
	if size < 256 {
		return first, ""
	}
	return end, fmt.Sprintf("[Same as diff: head lines %d-%d]\n", first, end)
}
