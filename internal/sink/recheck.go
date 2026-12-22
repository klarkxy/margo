package sink

import (
	"fmt"
	"strings"

	"github.com/klarkxy/margo/internal/finding"
)

// RecheckReply renders a single thread reply. The original anchor may have
// moved, so current evidence stays in the verified recheck note.
func RecheckReply(language, head string, f finding.Finding, r finding.Recheck) string {
	withdrawn, fixed := "I withdraw this finding. My original assumption was wrong.", "The code change fixes this issue."
	open, unclear := "The issue still occurs.", "I need more evidence to verify this finding."
	switch language {
	case "zh":
		withdrawn, fixed = "我撤回这条意见，原先的判断前提有误。", "代码改动已修复这个问题。"
		open, unclear = "这个问题仍可触发。", "证据不足，暂时无法确认这条意见。"
	case "ja":
		withdrawn, fixed = "前提が誤っていたため、この指摘を撤回します。", "コードの変更で問題は解決しました。"
		open, unclear = "この問題は引き続き発生します。", "根拠が不足しているため、判断を保留します。"
	}
	result := unclear
	switch r.Status {
	case finding.RecheckRebutted:
		result = withdrawn
	case finding.RecheckResolved:
		result = fixed
	case finding.RecheckOpen:
		result = open
	}
	if note := escapeRecheckText(r.Note); note != "" {
		result += " " + note
	}
	anchor := githubLocation(strings.Join(strings.Fields(f.Path), " "), f.StartLine, f.EndLine)
	if anchor == "" {
		anchor = githubLocation(strings.Join(strings.Fields(r.Path), " "), r.StartLine, r.EndLine)
	}
	ref := codeSpan(shortSHA(head))
	if anchor != "" {
		ref += fmt.Sprintf(" · %s %s", labelsFor(language).originalComment, codeSpan(anchor))
	}
	return result + "\n\n" + ref
}
