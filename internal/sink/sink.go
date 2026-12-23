package sink

import (
	"fmt"
	"sort"
	"strings"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

type Metadata struct {
	Model                string                 `json:"model"`
	Effort               string                 `json:"effort,omitempty"`
	Usage                llm.Usage              `json:"usage"`
	Assessment           *finding.Assessment    `json:"assessment,omitempty"`
	Excluded             []ExcludedFile         `json:"excluded,omitempty"`
	IncompleteDirections []string               `json:"incomplete_directions,omitempty"`
	Coverage             *store.CoverageSummary `json:"coverage,omitempty"`
	Warnings             []string               `json:"warnings,omitempty"`
	LogDir               string                 `json:"log_dir,omitempty"`
	LiveInput            bool                   `json:"live_input,omitempty"`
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

func coverageCountsText(cov *store.CoverageSummary) string {
	parts := []string{fmt.Sprintf("%d/%d files", cov.ReviewedFiles(), cov.SelectedFiles)}
	if cov.ReusedFiles > 0 {
		parts = append(parts, fmt.Sprintf("%d reused", cov.ReusedFiles))
	}
	if cov.SkippedFiles > 0 {
		parts = append(parts, fmt.Sprintf("%d skipped", cov.SkippedFiles))
	}
	if cov.SelectedDirections > 0 {
		dirPart := fmt.Sprintf("%d/%d directions", cov.ReviewedDirections(), cov.SelectedDirections)
		if cov.ReusedDirections > 0 {
			dirPart += fmt.Sprintf(" (%d reused)", cov.ReusedDirections)
		}
		parts = append(parts, dirPart)
	}
	return strings.Join(parts, ", ")
}

func unreviewedReasonByPath(cov *store.CoverageSummary) map[string]string {
	if cov == nil {
		return nil
	}
	byPath := make(map[string]string, len(cov.Failures)+len(cov.SkipReasons))
	for p, reason := range cov.SkipReasons {
		if p != "" && reason != "" {
			byPath[p] = reason
		}
	}
	for _, f := range cov.Failures {
		if f.Path != "" && f.Classification != "" {
			byPath[f.Path] = string(f.Classification)
		}
	}
	return byPath
}

func mergedIncompleteDirections(legacy []string, cov *store.CoverageSummary) []string {
	var out []string
	seen := map[string]bool{}
	add := func(items []string) {
		for _, item := range items {
			item = strings.TrimSpace(item)
			if item == "" || seen[item] {
				continue
			}
			seen[item] = true
			out = append(out, item)
		}
	}
	add(legacy)
	if cov != nil {
		add(cov.IncompleteDirections)
	}
	return out
}

func filterExcludedAgainstCoverage(excluded []ExcludedFile, cov *store.CoverageSummary) []ExcludedFile {
	if cov == nil || len(excluded) == 0 {
		return excluded
	}
	coveredReasons := unreviewedReasonByPath(cov)
	if len(coveredReasons) == 0 {
		return excluded
	}
	out := make([]ExcludedFile, 0, len(excluded))
	for _, item := range excluded {
		if coveredReasons[item.Path] != "" {
			continue
		}
		out = append(out, item)
	}
	return out
}

func CoverageTerminal(cov *store.CoverageSummary) string {
	if cov == nil {
		return ""
	}
	cov = cov.Sanitized()
	var b strings.Builder
	fmt.Fprintf(&b, "Coverage: %s (%s)\n", cov.Status, coverageCountsText(cov))
	if cov.RunFailure != nil {
		if cov.RunFailure.Reason != "" {
			fmt.Fprintf(&b, "Run failure (%s): %s\n", cov.RunFailure.Classification, cov.RunFailure.Reason)
		} else {
			fmt.Fprintf(&b, "Run failure: %s\n", cov.RunFailure.Classification)
		}
	}
	if len(cov.UnreviewedFiles) > 0 {
		reasons := unreviewedReasonByPath(cov)
		b.WriteString("Unreviewed files:\n")
		for _, p := range cov.UnreviewedFiles {
			if reason := reasons[p]; reason != "" {
				fmt.Fprintf(&b, "- %s (%s)\n", p, reason)
			} else {
				fmt.Fprintf(&b, "- %s\n", p)
			}
		}
	}
	if len(cov.IncompleteDirections) > 0 {
		b.WriteString("Incomplete directions:\n")
		for _, d := range cov.IncompleteDirections {
			fmt.Fprintf(&b, "- %s\n", d)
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
	var cov *store.CoverageSummary
	if meta.Coverage != nil {
		cov = meta.Coverage.Sanitized()
		fmt.Fprintf(&b, "Coverage: `%s` (%s)  \n", cov.Status, coverageCountsText(cov))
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
	if cov != nil && (cov.IsIncomplete() || len(cov.UnreviewedFiles) > 0 || cov.RunFailure != nil) {
		b.WriteString("\n## Coverage\n\n")
		fmt.Fprintf(&b, "Status: `%s` (%s)\n", cov.Status, coverageCountsText(cov))
		if cov.RunFailure != nil {
			if cov.RunFailure.Reason != "" {
				fmt.Fprintf(&b, "\nRun failure (`%s`): %s\n", cov.RunFailure.Classification, cov.RunFailure.Reason)
			} else {
				fmt.Fprintf(&b, "\nRun failure: `%s`\n", cov.RunFailure.Classification)
			}
		}
		if len(cov.UnreviewedFiles) > 0 {
			reasons := unreviewedReasonByPath(cov)
			b.WriteString("\nUnreviewed files:\n\n")
			for _, p := range cov.UnreviewedFiles {
				if reason := reasons[p]; reason != "" {
					fmt.Fprintf(&b, "- `%s` (`%s`)\n", p, reason)
				} else {
					fmt.Fprintf(&b, "- `%s`\n", p)
				}
			}
		}
	}
	incompleteDirs := mergedIncompleteDirections(meta.IncompleteDirections, cov)
	if len(incompleteDirs) > 0 {
		b.WriteString("\n## Incomplete directions\n\n")
		for _, d := range incompleteDirs {
			fmt.Fprintf(&b, "- %s\n", d)
		}
	}
	if len(meta.Warnings) > 0 {
		b.WriteString("\n## Warnings\n\n")
		for _, w := range meta.Warnings {
			fmt.Fprintf(&b, "- %s\n", w)
		}
	}
	excluded := filterExcludedAgainstCoverage(meta.Excluded, cov)
	if len(excluded) > 0 {
		b.WriteString("\n## Not reviewed\n\n")
		for _, f := range excluded {
			if f.Reason == diff.ExclusionAgentFailed {
				fmt.Fprintf(&b, "Not reviewed (agent failed): `%s`\n", f.Path)
			} else {
				fmt.Fprintf(&b, "- `%s`: %s\n", f.Path, f.Reason)
			}
		}
	}
	return b.String()
}
