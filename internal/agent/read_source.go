package agent

import (
	"fmt"
	"strings"

	"github.com/klarkxy/margo/internal/llm"
)

type savedResult struct {
	name, head string
	windows    []ReadWindow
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

func sourceWindows(call *llm.ToolUse, text string) []ReadWindow {
	var sections []HeadReadSection
	switch call.Name {
	case "read_file":
		path, first, last, ok := HeadReadWindow(call.Args, text)
		if !ok {
			return nil
		}
		sections = []HeadReadSection{{Path: path, First: first, Last: last, Output: text}}
	case "read_files":
		sections = BatchHeadReadWindows(call.Args, text)
	}
	var windows []ReadWindow
	for _, s := range sections {
		w := ReadWindow{Path: strings.Clone(s.Path), First: s.First}
		pos, no := s.Offset, s.First
		for line := range strings.Lines(s.Output) {
			if strings.HasPrefix(line, "[dependency fallback:") {
				break
			}
			if strings.HasPrefix(line, fmt.Sprintf("%5d  ", no)) && strings.HasSuffix(line, "\n") {
				w.Bounds = append(w.Bounds, pos)
				no++
			} else if len(w.Bounds) > 0 {
				break
			}
			pos += len(line)
			if no > s.Last {
				break
			}
		}
		if len(w.Bounds) > 0 {
			w.Bounds = append(w.Bounds, pos)
			windows = append(windows, w)
		}
	}
	return windows
}
