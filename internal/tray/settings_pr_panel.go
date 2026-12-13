package tray

import (
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
)

func init() {
	for k, v := range map[string][3]string{
		"prCompare":        {"预览对 PR 的影响", "Preview PR impact", "PR への影響を確認"},
		"prSwitch":         {"切换 PR", "Switch PR", "PR を変更"},
		"prSample":         {"手填样例", "Try a sample", "手入力"},
		"prReturn":         {"返回所选 PR", "Use selected PR", "選択した PR に戻る"},
		"prEmpty":          {"当前 PR 不可用。可以手填样例。", "No current PR. Try a sample instead.", "現在の PR がありません。手入力で確認できます。"},
		"prPickSearch":     {"搜索仓库、编号、标题或作者", "Search by repo, number, title or author", "リポジトリ、番号、タイトル、作成者で検索"},
		"prCurrent":        {"当前决策", "Current decision", "現在の判定"},
		"prFilters":        {"自动初筛", "Auto filters", "自動選別"},
		"prUncertain":      {"未知，需服务重新判断", "Unknown · service must recheck", "不明・サービスの再判定が必要"},
		"prRepoExcluded":   {"仓库不在范围内", "Repo out of scope", "リポジトリが対象外"},
		"prRoleExcluded":   {"作者角色不符", "Author role excluded", "作成者の役割が対象外"},
		"prAuthorExcluded": {"作者账号不符", "Author account excluded", "作成者が対象外"},
		"prScopeMatch":     {"仓库和作者条件匹配", "Repo and author match", "リポジトリと作成者が一致"},
		"prApplied":        {"已应用", "Applied", "適用中"},
		"prDraft":          {"修改后", "After edits", "変更後"},
		"prConfigChanged":  {"配置版本不一致或服务不可用，无法对比。", "Config versions differ or the service is unavailable.", "設定の版が異なるか、サービスを利用できません。"},
		"prCaution":        {"仅对比参数和初筛条件。是否启动或发布由服务重新判断。", "Settings and filters only. The service decides whether to run or publish.", "設定と選別条件のみを比較します。開始と公開はサービスが再判定します。"},
	} {
		for i, lang := range []string{"zh", "en", "ja"} {
			stringTable[lang][k] = v[i]
		}
	}
}

func (m *Model) prPreviewPanel(c *ui.Context) {
	colors := pal(c)
	p := &m.prPreview
	s := m.prPreviewSnapshot()
	pr, ok := p.current(s)
	ui.Column(c).Key("pr-preview").FillWidth().Gap(9).Padding(14).Draw(func(p *ui.Painter, r ui.Rect) {
		drawPanel(p, r, colors.Surface, colors.Border)
	}).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Wrap().Children(func() {
			ui.Text(c, m.Text("prCompare")).FontSize(14).Bold().TextColor(colors.Text)
			ui.Spacer(c)
			if ok || p.picked != "" {
				if uiDisclosure(c, m.Text("prSwitch"), p.choosing).Clicked() {
					p.choosing = !p.choosing
				}
			}
		})
		if p.choosing {
			m.searchBox(c, &p.query, "prPickSearch")
			matches := recentExamples(s.pulls, p.query)
			if len(matches) == 0 {
				ui.Text(c, m.Text("noMatches")).FontSize(12).TextColor(colors.TextMuted)
			}
			for _, item := range matches[:min(len(matches), 6)] {
				id := item.Key.String()
				ui.Row(c).Key(id + ":" + item.Head).FillWidth().Children(func() {
					if uiButtonBasePR(c, id, item.Title, colors).Clicked() {
						p.picked, p.query, p.sample, p.choosing = id, "", false, false
						pr, ok = item, true
					}
				})
			}
		}
		if ok {
			button := "prSample"
			if p.sample {
				button = "prReturn"
			}
			if uiButtonSmall(c, m.Text(button), btnQuiet).Clicked() {
				p.sample = !p.sample
				p.choosing = false
			}
		} else {
			ui.Text(c, m.Text("prEmpty")).FontSize(12).TextColor(colors.TextMuted)
		}
		sample := !ok || p.sample
		if sample {
			m.runPreviewInputs(c, colors, "settings-example-role")
		} else {
			m.prCurrentDecision(c, pr)
		}
		ui.Text(c, m.Text("prCaution")).FontSize(12).TextColor(colors.TextMuted)
		m.renderPRComparison(c, m.comparePR(s, pr, sample))
	})
}

func uiButtonBasePR(c *ui.Context, id, title string, colors palette) ui.Element {
	b := ui.ButtonBase(c).Label(id).FillWidth().Padding(6, 8).Radius(5).Cursor(ui.CursorPointer)
	if b.Hovered() || b.Focused() {
		b.Background(colors.SurfaceHover)
	}
	b.Children(func() {
		ui.Text(c, id+" · "+title).FontSize(12).TextColor(colors.Accent).MaxLines(2).Ellipsis("...")
	})
	return b
}

func (m *Model) prCurrentDecision(c *ui.Context, pr engine.PRView) {
	colors := pal(c)
	ui.Text(c, pr.Key.String()+" · "+pr.Title).FontSize(13).Bold().TextColor(colors.Text).MaxLines(2).Ellipsis("...")
	author := m.Text("previewAuthor")
	if pr.Author != "" {
		author = "@" + pr.Author
	}
	role := m.Text("previewRole")
	if a := exampleScope(pr).AuthorAssociation; a != "" {
		role = m.roleLabel(a)
	}
	ui.Text(c, author+" · "+role+" · "+pr.Head[:min(len(pr.Head), 8)]).FontSize(12).TextColor(colors.TextMuted)
	var status []string
	if pr.Action != "" {
		status = append(status, m.discoveryLabel(string(pr.Action)))
	}
	if pr.Reason != "" {
		reason := m.discoveryLabel(string(pr.Reason))
		if ex, ok := reasonExplanations[pr.Reason]; ok {
			reason = m.Text(ex.key)
		}
		status = append(status, reason)
	}
	if !pr.At.IsZero() {
		status = append(status, pr.At.Local().Format(time.DateTime))
	}
	if len(status) > 0 {
		ui.Text(c, m.Text("prCurrent")+": "+strings.Join(status, " · ")).FontSize(12).TextColor(colors.Text)
	}
}

func (m *Model) renderPRComparison(c *ui.Context, result prCompareResult) {
	colors := pal(c)
	ui.Column(c).Key(result.key).FillWidth().Gap(7).Children(func() {
		if result.appliedErr != nil {
			ui.Text(c, m.Text("prApplied")+": "+firstLine(result.appliedErr.Error())).FontSize(12).TextColor(colors.Warning)
		}
		if result.draftErr != nil && (result.appliedErr == nil || result.appliedErr.Error() != result.draftErr.Error()) {
			ui.Text(c, m.Text("prDraft")+": "+firstLine(result.draftErr.Error())).FontSize(12).TextColor(colors.Danger)
		}
		if result.appliedErr != nil && result.draftErr != nil {
			return
		}
		applied, draft := m.runPreviewRows(result.applied), m.runPreviewRows(result.draft)
		if result.appliedScope != "" {
			applied = append([]previewRow{{label: m.Text("prFilters"), value: m.Text(result.appliedScope)}}, applied...)
			draft = append([]previewRow{{label: m.Text("prFilters"), value: m.Text(result.draftScope)}}, draft...)
		}
		cell := func(row previewRow, changed bool) {
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				fg := colors.Text
				if changed {
					fg = colors.Accent
				}
				ui.Text(c, row.value).FontSize(12).Bold().TextColor(fg)
				if row.source != "" {
					ui.Text(c, row.source).FontSize(11.5).TextColor(colors.TextMuted)
				}
			})
		}
		line := func(a, b previewRow, compare bool) {
			ui.Row(c).FillWidth().AlignItems(ui.Start).Gap(8).Children(func() {
				ui.Text(c, a.label).Width(82).FontSize(12).TextColor(colors.TextMuted)
				if result.appliedErr == nil {
					cell(a, false)
				}
				if result.draftErr == nil {
					cell(b, compare && a != b)
				}
			})
		}
		line(previewRow{value: m.Text("prApplied")}, previewRow{value: m.Text("prDraft")}, false)
		for i, a := range applied {
			ui.Box(c).FillWidth().Height(1).Background(colors.Border)
			line(a, draft[i], result.appliedErr == nil && result.draftErr == nil)
		}
	})
}
