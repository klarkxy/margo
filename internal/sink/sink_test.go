package sink

import (
	"strings"
	"testing"
)

func TestIncompleteDirectionsInMarkdownAndTerminal(t *testing.T) {
	directions := []string{"1. data flow", "2. error paths"}
	markdown := Markdown(nil, Metadata{IncompleteDirections: directions})
	for _, part := range []string{"## Incomplete directions", "- 1. data flow", "- 2. error paths"} {
		if !strings.Contains(markdown, part) {
			t.Fatalf("markdown missing %q:\n%s", part, markdown)
		}
	}
	terminal := Terminal(nil, false, directions...)
	for _, part := range []string{"Incomplete directions:", "- 1. data flow", "- 2. error paths"} {
		if !strings.Contains(terminal, part) {
			t.Fatalf("terminal missing %q:\n%s", part, terminal)
		}
	}
}
