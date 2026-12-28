package tray

import (
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/button"
	"github.com/ELY-Open-Source/CrychicUI/code"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
)

// renderMarkdown renders GFM Markdown using MyGo's native markdown view
// with Margo's theme tokens and CrychicUI code blocks.
func (a *App) renderMarkdown(src func() string) {
	ui.Show(func() bool {
		return strings.TrimSpace(src()) != ""
	}, func() {
		markdown.View(src, a.chatMarkdownOptions()).Style(fillW)
	})
}

func (a *App) chatMarkdownOptions() *markdown.Options {
	return &markdown.Options{
		PreserveLineBreaks: true,
		WrapCode:           true,
		Theme: &markdown.Theme{
			FontSize:            fsBody,
			LineHeight:          1.5,
			Text:                s.Palette.Text,
			Muted:               s.Palette.TextMuted,
			Link:                s.Palette.Accent,
			Strong:              s.Palette.Text,
			StrongWeight:        s.Semibold,
			Code:                s.Palette.Text,
			CodeBackground:      s.Palette.SurfaceHover,
			CodeSize:            float32(fsSmall) / float32(fsBody),
			QuoteBar:            s.Palette.Accent,
			QuoteText:           s.Palette.Text,
			Alerts:              [5]s.Color{colInfo, s.Palette.Success, colAccentInk, s.Palette.Warning, colDangerInk},
			Rule:                colDivider,
			CodeBlockBackground: s.Palette.Surface,
			CodeBlockBorder:     colDivider,
			CodeBlockRadius:     radius,
			TableBorder:         colDivider,
			TableHeader:         s.Palette.Surface,
			Mark:                colWarningSoft,
			Checkbox:            s.Palette.Accent,
		},
		OnLink: func(url string) bool {
			if a.OpenURL != nil && (strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://")) {
				_ = a.OpenURL(url)
			}
			return true
		},
		CodeBlock: func(b *markdown.CodeBlockView) {
			lang := strings.TrimSpace(b.Language)
			ready := ui.NewMemo(func() bool {
				return !b.Open() && lang != "" && strings.TrimRight(b.Code(), "\n") != ""
			})
			ui.Show(ready, func() {
				ui.Dynamic(func() {
					raw := strings.TrimRight(b.Code(), "\n")
					if raw == "" {
						return
					}
					code.CodeBlock(lang, raw, code.CodeBlockOptions{
						Copy: a.T("asst.copy"),
						OnCopy: func() {
							a.toast(a.T("common.copied"))
						},
					}).Style(fillW)
				})
			}, func() {
				a.renderPlainCodeBlock(lang, b)
			})
		},
	}
}

func (a *App) renderPlainCodeBlock(lang string, b *markdown.CodeBlockView) {
	kit.Card().BaseStyle(s.Gap(sp1), s.Padding(sp2, sp3)).Style(
		fillW, s.Background(s.Palette.Surface), s.BorderColor(colDivider),
	).Children(func() {
		ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp2)).Children(func() {
			if lang != "" {
				muted(lang)
			}
			ui.Spacer()
			button.CopyButton(a.T("asst.copy"), func() string {
				return strings.TrimRight(b.Code(), "\n")
			}, button.CopyButtonOptions{
				OnCopy: func() {
					a.toast(a.T("common.copied"))
				},
			}).Disabled(b.Open)
		})
		b.Body()
	})
}
