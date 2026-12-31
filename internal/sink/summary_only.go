package sink

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/finding"
)

// Leave room for the publication marker. Reserve an ID and location for
// every finding before spending remaining space on full details, in severity
// order. Never cut through a metadata marker or an evidence block.
const summaryOnlyBudget = maxGitHubReviewBodyRunes - 256

func compactSummary(header, summary string, findings []finding.Finding, labels reportLabels, l ReportLanguage, base string, actions, history []string) string {
	notice := l.Text("Some details were shortened to fit the review limit.", "部分详情因审查正文长度限制已精简。", "文字数制限のため一部の詳細を省略しました。")
	title := l.Text("%d review findings", "%d 条审查意见", "%d 件のレビュー指摘")
	opening := fmt.Sprintf("<details><summary>"+title+"</summary>", len(findings))
	const closing = "</details>"
	footer := "> " + labels.disclaimer
	parts := []string{header, summary, notice}
	left := summaryOnlyBudget - utf8.RuneCountInString(strings.Join(parts, "\n\n")) - 1 - utf8.RuneCountInString(opening+closing+footer) - 6
	short := make([]string, len(findings))
	for i, f := range findings {
		short[i] = fmt.Sprintf("<!-- margo %s -->\n- [%s] %s %s", findingMetadata(f), f.Severity.Canonical(), githubLocationLink(base, f.Path, f.StartLine, f.EndLine), truncateRunesWithNotice(f.Title, 160, "…"))
		left -= utf8.RuneCountInString(short[i]) + 2
	}
	for _, s := range actions {
		if size := utf8.RuneCountInString(s) + 2; size <= left {
			parts = append(parts, s)
			left -= size
		}
	}
	for i, f := range findings {
		full := renderFinding(f, labels, base, true)
		if extra := utf8.RuneCountInString(full) - utf8.RuneCountInString(short[i]); extra <= left {
			short[i] = full
			left -= extra
		}
	}
	parts = append(parts, opening)
	parts = append(parts, short...)
	parts = append(parts, closing)
	// Never spend space on history at the expense of current findings.
	for _, s := range history {
		if size := utf8.RuneCountInString(s) + 2; size <= left {
			parts = append(parts, s)
			left -= size
		}
	}
	return strings.Join(append(parts, footer), "\n\n") + "\n"
}
