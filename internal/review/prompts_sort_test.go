package review

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/finding"
)

func TestRenderKnownFindingsMultiKeyAndStability(t *testing.T) {
	known := []finding.Finding{
		{ID: "f2", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "b.go", StartLine: 10, EndLine: 10, Title: "b-10"},
		{ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "a.go", StartLine: 20, EndLine: 20, Title: "a-20"},
		{ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "a.go", StartLine: 10, EndLine: 10, Title: "a-10-first"},
		{ID: "f0", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "a.go", StartLine: 10, EndLine: 10, Title: "a-10-id0"},
		{ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "a.go", StartLine: 10, EndLine: 10, Title: "a-10-second"},
	}

	rendered := renderKnownFindings(known)
	wantOrder := []string{"a-10-id0", "a-10-first", "a-10-second", "a-20", "b-10"}
	prev := -1
	for _, title := range wantOrder {
		idx := strings.Index(rendered, title)
		if idx < 0 {
			t.Fatalf("missing %q in rendered output:\n%s", title, rendered)
		}
		if idx <= prev {
			t.Fatalf("expected %q after previous item in rendered output:\n%s", title, rendered)
		}
		prev = idx
	}
}
