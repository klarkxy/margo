package agent

import (
	"fmt"
	"strings"

	"github.com/klarkxy/margo/internal/llm"
)

type savedResult struct {
	name, head string
	windows    []ReadWindow
	copyID     string
}

type ReadPage struct {
	ID, Head   string
	Start, End int
	Windows    []ReadWindow
}

// Bounds contains the byte start of each complete numbered line and a final exclusive end.
type ReadWindow struct {
	Path   string
	First  int
	Bounds []int
}

// IsDependencySourceNote identifies reads served from a different source
// than the requested path in the reviewed head.
func IsDependencySourceNote(line string) bool {
	return strings.HasPrefix(line, "[dependency fallback:") || strings.HasPrefix(line, "[system cache:") ||
		strings.HasPrefix(line, "[dependency replace:")
}

func sourceWindows(call *llm.ToolUse, text string) []ReadWindow {
	var sections []ReadSection
	switch call.Name {
	case "read_file":
		path, first, last, ok := HeadReadWindow(call.Args, text)
		if !ok {
			return nil
		}
		sections = []ReadSection{{Path: path, First: first, Last: last, Output: text}}
	case "read_files":
		sections = BatchHeadReadWindows(call.Args, text)
	}
	var windows []ReadWindow
	for _, s := range sections {
		path := strings.Clone(s.Path)
		pos, no := s.Offset, s.First
		var bounds []int
		flush := func() {
			if len(bounds) > 0 {
				windows = append(windows, ReadWindow{Path: path, First: no - len(bounds), Bounds: append(bounds, pos)})
				bounds = nil
			}
		}
		for line := range strings.Lines(s.Output) {
			if IsDependencySourceNote(line) {
				break
			}
			if strings.HasPrefix(line, "[Same as diff: head lines ") {
				var first, last int
				if _, err := fmt.Sscanf(line, "[Same as diff: head lines %d-%d]", &first, &last); err != nil || first != no || last < first || last > s.Last || line != fmt.Sprintf("[Same as diff: head lines %d-%d]\n", first, last) {
					break
				}
				flush()
				no = last + 1
			} else if first, last, ok := parseInlineDedupLine(line, s.Path); ok && first == no && last >= first && last <= s.Last {
				flush()
				no = last + 1
			} else if strings.HasPrefix(line, fmt.Sprintf("%5d  ", no)) && strings.HasSuffix(line, "\n") {
				bounds = append(bounds, pos)
				no++
			} else if len(bounds) > 0 {
				break
			}
			pos += len(line)
			if no > s.Last {
				break
			}
		}
		flush()
	}
	return windows
}
