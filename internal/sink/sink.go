package sink

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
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

// Older drafts can still carry the planner's original approval.
func (m Metadata) MarshalJSON() ([]byte, error) {
	type wire Metadata
	m.Assessment = m.Coverage.ReportAssessment(m.Assessment)
	return json.Marshal(wire(m))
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
	return ReportLanguage("").AssessmentTerminal(a)
}

func (l ReportLanguage) AssessmentTerminal(a *finding.Assessment) string {
	labels := labelsFor(string(l))
	summaryLabel := l.Text("Summary", "摘要", "概要")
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
		fmt.Fprintf(&b, "%s: %s\n", l.directionVerdictLabel(), l.verdict(verdict))
	}
	if summary != "" {
		if strings.Contains(summary, "\n") {
			fmt.Fprintf(&b, "%s:\n", summaryLabel)
			for _, line := range strings.Split(summary, "\n") {
				if line == "" {
					b.WriteByte('\n')
					continue
				}
				fmt.Fprintf(&b, "  %s\n", line)
			}
		} else {
			fmt.Fprintf(&b, "%s: %s\n", summaryLabel, summary)
		}
	}
	if direction != "" {
		fmt.Fprintf(&b, "%s:\n", labels.directionAssessment)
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
	return ReportLanguage("").Terminal(findings, verbose, incompleteDirections...)
}

func (l ReportLanguage) Terminal(findings []finding.Finding, verbose bool, incompleteDirections ...string) string {
	labels := labelsFor(string(l))
	SortFindings(findings)
	var b strings.Builder
	if len(findings) == 0 {
		fmt.Fprintln(&b, l.noFindings())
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
					fmt.Fprintf(&b, "  %s: %s:%d-%d %s\n", l.Text("evidence", labels.evidence, labels.evidence), ev.Path, ev.StartLine, ev.EndLine, ev.Note)
				}
				if f.Example != "" {
					fmt.Fprintf(&b, "  %s: %s\n", l.Text("example", labels.example, labels.example), f.Example)
				}
				if f.Fix != "" {
					fmt.Fprintf(&b, "  %s: %s\n", l.Text("fix", labels.fix, labels.fix), f.Fix)
				}
				fmt.Fprintf(&b, "%s: %v\n", l.Text("  inline", "  行内意见", "  インライン指摘"), f.Inline)
			}
		}
	}
	if len(incompleteDirections) > 0 {
		fmt.Fprintf(&b, "%s:\n", labels.incompleteDirections)
		for _, direction := range incompleteDirections {
			fmt.Fprintf(&b, "- %s\n", direction)
		}
	}
	return b.String()
}

func coverageCountsText(cov *store.CoverageSummary, labels reportLabels, includeReusedDirections bool) string {
	parts := []string{fmt.Sprintf(labels.coverageFilesFormat, cov.ReviewedFiles(), cov.SelectedFiles)}
	if cov.ReusedFiles > 0 {
		parts = append(parts, fmt.Sprintf(labels.coverageReusedFormat, cov.ReusedFiles))
	}
	if cov.SkippedFiles > 0 {
		parts = append(parts, fmt.Sprintf(labels.coverageSkippedFormat, cov.SkippedFiles))
	}
	if cov.SelectedDirections > 0 {
		dirPart := fmt.Sprintf(labels.coverageDirsFormat, cov.ReviewedDirections(), cov.SelectedDirections)
		if includeReusedDirections && cov.ReusedDirections > 0 {
			dirPart += fmt.Sprintf(" ("+labels.coverageReusedFormat+")", cov.ReusedDirections)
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
	return ReportLanguage("").CoverageTerminal(cov)
}

func (l ReportLanguage) CoverageTerminal(cov *store.CoverageSummary) string {
	if cov == nil {
		return ""
	}
	cov = cov.Sanitized()
	labels := labelsFor(string(l))
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s (%s)\n", labels.coverage, l.coverageStatus(cov.Status), coverageCountsText(cov, labels, true))
	if cov.RunFailure != nil {
		if cov.RunFailure.Reason != "" {
			fmt.Fprintf(&b, "%s (%s): %s\n", labels.runFailure, cov.RunFailure.Classification, cov.RunFailure.Reason)
		} else {
			fmt.Fprintf(&b, "%s: %s\n", labels.runFailure, cov.RunFailure.Classification)
		}
	}
	if len(cov.UnreviewedFiles) > 0 {
		reasons := unreviewedReasonByPath(cov)
		fmt.Fprintf(&b, "%s:\n", labels.unreviewedFiles)
		for _, p := range cov.UnreviewedFiles {
			if reason := reasons[p]; reason != "" {
				fmt.Fprintf(&b, "- %s (%s)\n", p, reason)
			} else {
				fmt.Fprintf(&b, "- %s\n", p)
			}
		}
	}
	if len(cov.IncompleteDirections) > 0 {
		fmt.Fprintf(&b, "%s:\n", labels.incompleteDirections)
		for _, d := range cov.IncompleteDirections {
			fmt.Fprintf(&b, "- %s\n", d)
		}
	}
	return b.String()
}

func Markdown(findings []finding.Finding, meta Metadata) string {
	return ReportLanguage("").Markdown(findings, meta)
}

func (l ReportLanguage) Markdown(findings []finding.Finding, meta Metadata) string {
	meta.Assessment = meta.Coverage.ReportAssessment(meta.Assessment)
	labels := labelsFor(string(l))
	SortFindings(findings)
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", l.Text("Margo review", "Margo 审查报告", "Margo レビュー"))
	fmt.Fprintf(&b, "%s: `%s`  \n", l.Text("Model", "模型", "モデル"), meta.Model)
	if meta.Assessment != nil && strings.TrimSpace(meta.Assessment.Verdict) != "" {
		fmt.Fprintf(&b, "%s: `%s`  \n", l.directionVerdictLabel(), l.verdict(strings.ToLower(strings.TrimSpace(meta.Assessment.Verdict))))
	}
	var cov *store.CoverageSummary
	if meta.Coverage != nil {
		cov = meta.Coverage.Sanitized()
		fmt.Fprintf(&b, "%s: `%s` (%s)  \n", labels.coverage, l.coverageStatus(cov.Status), coverageCountsText(cov, labels, true))
	}
	if meta.LiveInput {
		fmt.Fprintf(&b, "\n%s\n", l.LiveInputNotice())
	}
	if meta.Assessment != nil {
		if summary := SanitizeAssessmentSummary(meta.Assessment.Summary); summary != "" {
			fmt.Fprintf(&b, "\n%s\n", summary)
		}
		if direction := SanitizeAssessmentDirection(meta.Assessment.Direction); direction != "" {
			fmt.Fprintf(&b, "\n## %s\n\n%s\n", labels.directionAssessment, direction)
		}
	}
	if len(findings) == 0 {
		fmt.Fprintf(&b, "\n%s\n", l.noFindings())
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
				fmt.Fprintf(&b, "\n%s:\n", labels.evidence)
				for _, ev := range f.Evidence {
					fmt.Fprintf(&b, "- `%s:%d-%d` %s\n", ev.Path, ev.StartLine, ev.EndLine, ev.Note)
				}
			}
			if f.Example != "" {
				fmt.Fprintf(&b, "\n%s: %s\n", labels.example, f.Example)
			}
			if f.Fix != "" {
				fmt.Fprintf(&b, "\n%s: %s\n", labels.fix, f.Fix)
			}
		}
	}
	if cov != nil && (cov.IsIncomplete() || len(cov.UnreviewedFiles) > 0 || cov.RunFailure != nil) {
		fmt.Fprintf(&b, "\n## %s\n\n", labels.coverage)
		fmt.Fprintf(&b, "%s: `%s` (%s)\n", l.Text("Status", "状态", "状態"), l.coverageStatus(cov.Status), coverageCountsText(cov, labels, true))
		if cov.RunFailure != nil {
			if cov.RunFailure.Reason != "" {
				fmt.Fprintf(&b, "\n%s (`%s`): %s\n", labels.runFailure, cov.RunFailure.Classification, cov.RunFailure.Reason)
			} else {
				fmt.Fprintf(&b, "\n%s: `%s`\n", labels.runFailure, cov.RunFailure.Classification)
			}
		}
		if len(cov.UnreviewedFiles) > 0 {
			reasons := unreviewedReasonByPath(cov)
			fmt.Fprintf(&b, "\n%s:\n\n", labels.unreviewedFiles)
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
		fmt.Fprintf(&b, "\n## %s\n\n", labels.incompleteDirections)
		for _, d := range incompleteDirs {
			fmt.Fprintf(&b, "- %s\n", d)
		}
	}
	if len(meta.Warnings) > 0 {
		fmt.Fprintf(&b, "\n## %s\n\n", labels.warnings)
		for _, w := range meta.Warnings {
			fmt.Fprintf(&b, "- %s\n", w)
		}
	}
	excluded := filterExcludedAgainstCoverage(meta.Excluded, cov)
	if len(excluded) > 0 {
		fmt.Fprintf(&b, "\n## %s\n\n", l.NotReviewed())
		for _, f := range excluded {
			if f.Reason == diff.ExclusionAgentFailed {
				fmt.Fprintf(&b, "%s: `%s`\n", l.AgentFailedExclusion(), f.Path)
			} else {
				fmt.Fprintf(&b, "- `%s`: %s\n", f.Path, f.Reason)
			}
		}
	}
	return b.String()
}
