package sink

import (
	"fmt"
	"sort"
	"strings"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
)

type Metadata struct {
	Model                string              `json:"model"`
	Effort               string              `json:"effort,omitempty"`
	Usage                llm.Usage           `json:"usage"`
	Assessment           *finding.Assessment `json:"assessment,omitempty"`
	Excluded             []ExcludedFile      `json:"excluded,omitempty"`
	IncompleteDirections []string            `json:"incomplete_directions,omitempty"`
	Warnings             []string            `json:"warnings,omitempty"`
	LogDir               string              `json:"log_dir,omitempty"`
	LiveInput            bool                `json:"live_input,omitempty"`
}

type ExcludedFile struct {
	Path   string               `json:"path"`
	Reason diff.ExclusionReason `json:"reason"`
}

func ExcludedFiles(set *diff.Set) []ExcludedFile {
	var out []ExcludedFile
	for _, f := range set.Excluded() {
		out = append(out, ExcludedFile{Path: f.Path, Reason: f.ExcludedReason})
	}
	return out
}

func SortFindings(findings []finding.Finding) {
	sort.SliceStable(findings, func(i, j int) bool {
		if findings[i].Severity.Rank() != findings[j].Severity.Rank() {
			return findings[i].Severity.Rank() > findings[j].Severity.Rank()
		}
		if findings[i].Path != findings[j].Path {
			return findings[i].Path < findings[j].Path
		}
		return findings[i].StartLine < findings[j].StartLine
	})
}

func AssessmentTerminal(a *finding.Assessment) string {
	if a == nil {
		return ""
	}
	summary := sanitizeAssessmentText(a.Summary, true, false)
	direction := SanitizeAssessmentDirectionText(a.Direction)
	verdict := strings.ToLower(strings.TrimSpace(a.Verdict))
	if verdict == "" && summary == "" && direction == "" {
		return ""
	}
	var b strings.Builder
	if verdict != "" {
		fmt.Fprintf(&b, "Direction verdict: %s\n", verdict)
	}
	if summary != "" {
		if strings.Contains(summary, "\n") {
			b.WriteString("Summary:\n")
			for _, line := range strings.Split(summary, "\n") {
				if line == "" {
					b.WriteByte('\n')
					continue
				}
				fmt.Fprintf(&b, "  %s\n", line)
			}
		} else {
			fmt.Fprintf(&b, "Summary: %s\n", summary)
		}
	}
	if direction != "" {
		b.WriteString("Direction assessment:\n")
		for _, line := range strings.Split(direction, "\n") {
			if line == "" {
				b.WriteByte('\n')
				continue
			}
			fmt.Fprintf(&b, "  %s\n", line)
		}
	}
	return b.String()
}

func Terminal(findings []finding.Finding, verbose bool, incompleteDirections ...string) string {
	SortFindings(findings)
	var b strings.Builder
	if len(findings) == 0 {
		b.WriteString("No findings.\n")
	} else {
		for _, f := range findings {
			fmt.Fprintf(&b, "[%s/%s] %s:%d", f.Kind, f.Severity, f.Path, f.StartLine)
			if f.EndLine != f.StartLine {
				fmt.Fprintf(&b, "-%d", f.EndLine)
			}
			fmt.Fprintf(&b, " %s\n", f.Title)
			fmt.Fprintf(&b, "  %s\n", f.Scenario)
			if verbose {
				for _, ev := range f.Evidence {
					fmt.Fprintf(&b, "  evidence: %s:%d-%d %s\n", ev.Path, ev.StartLine, ev.EndLine, ev.Note)
				}
				if f.Example != "" {
					fmt.Fprintf(&b, "  example: %s\n", f.Example)
				}
				if f.Fix != "" {
					fmt.Fprintf(&b, "  fix: %s\n", f.Fix)
				}
				fmt.Fprintf(&b, "  inline: %v\n", f.Inline)
			}
		}
	}
	if len(incompleteDirections) > 0 {
		b.WriteString("Incomplete directions:\n")
		for _, direction := range incompleteDirections {
			fmt.Fprintf(&b, "- %s\n", direction)
		}
	}
	return b.String()
}

func Markdown(findings []finding.Finding, meta Metadata) string {
	SortFindings(findings)
	var b strings.Builder
	b.WriteString("# Margo review\n\n")
	fmt.Fprintf(&b, "Model: `%s`  \n", meta.Model)
	if meta.Assessment != nil && strings.TrimSpace(meta.Assessment.Verdict) != "" {
		fmt.Fprintf(&b, "Direction verdict: `%s`  \n", strings.ToLower(strings.TrimSpace(meta.Assessment.Verdict)))
	}
	if meta.LiveInput {
		fmt.Fprintf(&b, "\n%s\n", source.LiveInputNotice)
	}
	if meta.Assessment != nil {
		if summary := SanitizeAssessmentSummary(meta.Assessment.Summary); summary != "" {
			fmt.Fprintf(&b, "\n%s\n", summary)
		}
		if direction := SanitizeAssessmentDirection(meta.Assessment.Direction); direction != "" {
			fmt.Fprintf(&b, "\n## Direction assessment\n\n%s\n", direction)
		}
	}
	if len(findings) == 0 {
		b.WriteString("\nNo findings.\n")
	} else {
		for _, f := range findings {
			fmt.Fprintf(&b, "\n## [%s/%s] %s\n\n", f.Kind, f.Severity, f.Title)
			fmt.Fprintf(&b, "`%s:%d", f.Path, f.StartLine)
			if f.EndLine != f.StartLine {
				fmt.Fprintf(&b, "-%d", f.EndLine)
			}
			b.WriteString("`\n\n")
			fmt.Fprintf(&b, "%s\n", f.Scenario)
			if len(f.Evidence) > 0 {
				b.WriteString("\nEvidence:\n")
				for _, ev := range f.Evidence {
					fmt.Fprintf(&b, "- `%s:%d-%d` %s\n", ev.Path, ev.StartLine, ev.EndLine, ev.Note)
				}
			}
			if f.Example != "" {
				fmt.Fprintf(&b, "\nExample: %s\n", f.Example)
			}
			if f.Fix != "" {
				fmt.Fprintf(&b, "\nFix: %s\n", f.Fix)
			}
		}
	}
	if len(meta.IncompleteDirections) > 0 {
		b.WriteString("\n## Incomplete directions\n\n")
		for _, d := range meta.IncompleteDirections {
			fmt.Fprintf(&b, "- %s\n", d)
		}
	}
	if len(meta.Warnings) > 0 {
		b.WriteString("\n## Warnings\n\n")
		for _, w := range meta.Warnings {
			fmt.Fprintf(&b, "- %s\n", w)
		}
	}
	if len(meta.Excluded) > 0 {
		b.WriteString("\n## Not reviewed\n\n")
		for _, f := range meta.Excluded {
			if f.Reason == diff.ExclusionAgentFailed {
				fmt.Fprintf(&b, "Not reviewed (agent failed): `%s`\n", f.Path)
			} else {
				fmt.Fprintf(&b, "- `%s`: %s\n", f.Path, f.Reason)
			}
		}
	}
	return b.String()
}
