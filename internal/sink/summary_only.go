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

func compactSummary(header, summary string, findings []finding.Finding, labels reportLabels, l ReportLanguage, base string, actions, rechecks, background []string) string {
	notice := l.Text("Some details were shortened to fit the review limit.", "部分详情因审查正文长度限制已精简。", "文字数制限のため一部の詳細を省略しました。")
	title := l.Text("%d review findings", "%d 条审查意见", "%d 件のレビュー指摘")
	opening := fmt.Sprintf("<details><summary>"+title+"</summary>", len(findings))
	closing := "</details>"
	if len(findings) == 0 {
		opening = ""
		closing = ""
	}
	footer := reviewContext(l, labels, summary, nil)
	parts := []string{header, notice}
	left := summaryOnlyBudget - utf8.RuneCountInString(strings.Join(parts, "\n\n")) - 1 - utf8.RuneCountInString(opening+closing+footer) - 6
	short := make([]string, len(findings))
	for i, f := range findings {
		short[i] = fmt.Sprintf("<!-- margo %s -->\n- [%s] %s %s", findingMetadata(f), f.Severity.Canonical(), githubLocationLink(base, f.Path, f.StartLine, f.EndLine), truncateRunesWithNotice(f.Title, 160, "…"))
		left -= utf8.RuneCountInString(short[i]) + 2
	}
	// Give pending and resolved rows priority over optional details.
	// Each rendered recheck is a single line. Keep its status and title
	// before spending space on long notes or the assessment background.
	reserved := append(append([]string{}, actions...), rechecks...)
	for _, s := range reserved {
		left -= utf8.RuneCountInString(s) + 2
	}
	if left < 0 {
		for _, limit := range []int{240, 120, 64, 32} {
			if left >= 0 {
				break
			}
			for i, s := range reserved {
				lines := strings.Split(s, "\n")
				for j, line := range lines {
					if !strings.HasPrefix(line, "- ") {
						continue
					}
					if utf8.RuneCountInString(line) > limit {
						lines[j] = compactRecheckLine(line, limit)
					}
				}
				reserved[i] = strings.Join(lines, "\n")
				left += utf8.RuneCountInString(s) - utf8.RuneCountInString(reserved[i])
			}
		}
		// If even the minimum list will not fit, let publication preflight
		// refuse it rather than silently omitting outstanding decisions.
	}
	parts = append(parts, reserved[:len(actions)]...)
	for i, f := range findings {
		full := renderFinding(f, labels, base, true)
		if extra := utf8.RuneCountInString(full) - utf8.RuneCountInString(short[i]); extra <= left {
			short[i] = full
			left -= extra
		}
	}
	if len(short) > 0 {
		parts = append(parts, opening)
		parts = append(parts, short...)
		parts = append(parts, closing)
	}
	// Never spend space on history at the expense of current findings.
	kept := reserved[len(actions):]
	for _, s := range background {
		if size := utf8.RuneCountInString(s) + 2; size <= left {
			kept = append(kept, s)
			left -= size
		}
	}
	footer = reviewContext(l, labels, summary, kept)
	return strings.Join(append(parts, footer), "\n\n") + "\n"
}

// Trim the optional note and link before the title. Do not split a link
// destination or leave an unmatched emphasis marker in compact output.
func compactRecheckLine(line string, limit int) string {
	head, _, _ := strings.Cut(line, " — ")
	if utf8.RuneCountInString(head) <= limit {
		return head
	}
	head, _, _ = strings.Cut(head, " · [")
	if utf8.RuneCountInString(head) <= limit {
		return head
	}
	plain := strings.NewReplacer("**", "", "`", "").Replace(head)
	return truncateRunesWithNotice(plain, limit, "…")
}

func decisionLead(direction string) (string, string) {
	lines := strings.Split(direction, "\n")
	for i, line := range lines {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "- ") {
			continue
		}
		if strings.HasSuffix(s, "?") || strings.HasSuffix(s, "？") || strings.HasPrefix(strings.ToLower(s), "confirm ") || strings.HasPrefix(s, "请确认") || strings.HasSuffix(s, "確認してください。") {
			return s, strings.TrimSpace(strings.Join(append(lines[:i], lines[i+1:]...), "\n"))
		}
	}
	return "", direction
}
