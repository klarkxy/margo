package sink

import (
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

// ReportLanguage selects human-readable framing. Empty and unknown languages
// keep the legacy English output; input data and wire values stay unchanged.
type ReportLanguage string

func (l ReportLanguage) Text(en, zh, ja string) string {
	switch l {
	case "zh":
		return zh
	case "ja":
		return ja
	default:
		return en
	}
}

func (l ReportLanguage) LiveInputNotice() string {
	return l.Text(source.LiveInputNotice,
		"正在审查实时工作区：审查期间的编辑可能与已捕获的差异不一致。",
		"作業ツリーを直接レビューしています。レビュー中の編集により、取得済みの差分と内容が異なることがあります。")
}

func (l ReportLanguage) verdict(v string) string {
	switch v {
	case VerdictApproved:
		return l.Text(v, "通过", "承認")
	case VerdictChangesRequested:
		return l.Text(v, "需要修改", "変更を要請")
	case VerdictNeedsDecision:
		return l.Text(v, "需要人工判断", "判断が必要")
	default:
		return v
	}
}

func (l ReportLanguage) coverageStatus(status store.CoverageStatus) string {
	switch status {
	case store.CoverageComplete:
		return l.Text(string(status), "完整", "完了")
	case store.CoveragePartial:
		return l.Text(string(status), "部分完成", "一部完了")
	case store.CoverageFailed:
		return l.Text(string(status), "失败", "失敗")
	case store.CoverageSkipped:
		return l.Text(string(status), "已跳过", "スキップ")
	default:
		return string(status)
	}
}

func (l ReportLanguage) noFindings() string {
	return l.Text("No findings.", "未发现问题。", "指摘事項はありません。")
}

func (l ReportLanguage) directionVerdictLabel() string {
	return l.Text("Direction verdict", "方向结论", "方向性の判定")
}

func (l ReportLanguage) NotReviewed() string {
	return l.Text("Not reviewed", "未审查的文件", "未レビューのファイル")
}

func (l ReportLanguage) AgentFailedExclusion() string {
	return l.Text("Not reviewed (agent failed)", "未审查（审查代理失败）", "未レビュー（エージェントの実行失敗）")
}

func (l ReportLanguage) IncompleteDirections() string {
	return labelsFor(string(l)).incompleteDirections
}

func (l ReportLanguage) Warnings() string {
	return labelsFor(string(l)).warnings
}

// RecheckStatus returns a label for a report without changing the saved status.
func (l ReportLanguage) RecheckStatus(status string) string {
	if l != "zh" && l != "ja" {
		return status
	}
	labels := labelsFor(string(l))
	switch status {
	case finding.RecheckOpen:
		return labels.recheckOpen
	case finding.RecheckUnclear:
		return labels.recheckUnclear
	case finding.RecheckResolved:
		return labels.resolved
	case finding.RecheckRebutted:
		return l.Text(status, "反驳已核实", "反論を検証済み")
	default:
		return string(status)
	}
}
