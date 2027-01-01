package sink

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

// Leave room for the publication marker. Reserve an ID and location for
// every finding before spending remaining space on full details, in severity
// order. Never cut through a metadata marker or an evidence block.
const summaryOnlyBudget = maxGitHubReviewBodyRunes - 256

func compactSummary(header, summary string, findings []finding.Finding, labels reportLabels, l ReportLanguage, base string, actions []string, overview, background string, d store.Draft, ids map[string]int64, resolvedCount int) string {
	notice := l.Text("Some details were shortened to fit the review limit.", "部分详情因审查正文长度限制已精简。", "文字数制限のため一部の詳細を省略しました。")
	title := l.Text("%d review findings", "%d 条审查意见", "%d 件のレビュー指摘")
	n := visibleBlockers(findings)
	opening := fmt.Sprintf("<details><summary>"+title+"</summary>", len(findings)-n)
	closing := "</details>"
	if len(findings) == n {
		opening = ""
		closing = ""
	}
	parts := []string{header, notice}
	if summary != "" {
		parts = append(parts, summary)
	}
	left := summaryOnlyBudget - utf8.RuneCountInString(strings.Join(parts, "\n\n")) - 1 - utf8.RuneCountInString(opening+closing) - 4
	short := make([]string, len(findings))
	for i, f := range findings {
		short[i] = fmt.Sprintf("<!-- margo %s -->\n- [%s] %s %s", findingMetadata(f), f.Severity.Canonical(), githubLocationLink(base, f.Path, f.StartLine, f.EndLine), truncateRunesWithNotice(f.Title, 160, "…"))
		left -= utf8.RuneCountInString(short[i]) + 2
	}
	// Re-render from structured fields so punctuation in a title can
	// never be mistaken for a separator in a note or a source link.
	for _, s := range actions {
		parts = append(parts, s)
		left -= utf8.RuneCountInString(s) + 2
	}
	overviewAt := len(parts)
	var kept []string
	d.Rechecks = append([]finding.Recheck(nil), d.Rechecks...)
	for _, limit := range []int{0, 240, 120, 64, 32} {
		if limit > 0 {
			for i := range d.Rechecks {
				r := &d.Rechecks[i]
				r.Note = ""
				if limit <= 120 {
					r.Path = ""
				}
				r.Title = truncateRunesWithNotice(r.Title, limit, "…")
			}
		}
		pending, _ := renderRecheckBlockers(d, ids, labels)
		kept = recheckHistory(d, ids, labels, resolvedCount)
		cost := 0
		if pending != "" {
			cost = utf8.RuneCountInString(pending) + 2
		}
		for _, s := range kept {
			cost += utf8.RuneCountInString(s) + 2
		}
		if cost <= left || limit == 32 {
			if pending != "" {
				parts = append(parts, pending)
			}
			left -= cost
			break
		}
	}
	for i, f := range findings {
		full := renderFinding(f, labels, base, true)
		if extra := utf8.RuneCountInString(full) - utf8.RuneCountInString(short[i]); extra <= left {
			short[i] = full
			left -= extra
		}
	}
	parts = append(parts, short[:n]...)
	if len(short) > n {
		parts = append(parts, opening)
		parts = append(parts, short[n:]...)
		parts = append(parts, closing)
	}
	// Optional context must not displace findings or pending rechecks.
	if size := utf8.RuneCountInString(overview) + 2; overview != "" && size <= left {
		parts = append(parts, "")
		copy(parts[overviewAt+1:], parts[overviewAt:])
		parts[overviewAt] = overview
		left -= size
	}
	if background != "" && utf8.RuneCountInString(background)+2 <= left {
		kept = append(kept, background)
	}
	return strings.Join(append(parts, kept...), "\n\n") + "\n"
}

func decisionLead(direction string) (string, string) {
	lines := strings.Split(direction, "\n")
	conflict := -1
	for i, line := range lines {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "- ") {
			continue
		}
		lower := strings.ToLower(s)
		// Legacy drafts may describe the conflict instead of asking a question.
		if conflict < 0 && legacyConflict(lower) {
			conflict = i
		}
		if strings.HasSuffix(s, "か。") || strings.HasSuffix(s, "?") || strings.HasSuffix(s, "？") || strings.HasPrefix(lower, "confirm ") || strings.HasPrefix(s, "请确认") || strings.HasSuffix(s, "確認してください。") {
			return s, strings.TrimSpace(strings.Join(append(lines[:i], lines[i+1:]...), "\n"))
		}
	}
	if conflict >= 0 {
		lead := lines[conflict]
		return lead, strings.TrimSpace(strings.Join(append(lines[:conflict], lines[conflict+1:]...), "\n"))
	}
	return "", direction
}
func legacyConflict(text string) bool {
	for _, negative := range []string{"no conflict", "does not conflict", "does not violate", "already fixed", "already fixes", "已修复", "无冲突", "不违反", "矛盾しない"} {
		if strings.Contains(text, negative) {
			return false
		}
	}
	for _, term := range []string{"conflict", "violat", "contradict", "inconsistent with", "冲突", "违反", "矛盾", "違反", "不一致", "不符合", "反する", "反しています"} {
		if strings.Contains(text, term) {
			return true
		}
	}
	return false
}
