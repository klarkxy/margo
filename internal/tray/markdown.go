package tray

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
)

var chatMarkdown = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
)

// renderMarkdown renders GFM Markdown using native mygo/ui widgets and palette colors.
func (a *App) renderMarkdown(c *ui.Context, src string) {
	if strings.TrimSpace(src) == "" {
		return
	}
	raw := []byte(src)
	doc := chatMarkdown.Parser().Parse(text.NewReader(raw))
	ui.Column(c).FillWidth().Gap(sp2).Children(func() {
		idx := 0
		for child := doc.FirstChild(); child != nil; child = child.NextSibling() {
			a.renderMDBlock(c.Key(idx), child, raw)
			idx++
		}
	})
}

func (a *App) renderMDBlock(c *ui.Context, node ast.Node, src []byte) {
	p := pal(c)
	switch n := node.(type) {
	case *ast.Heading:
		size := float32(fsBody)
		switch n.Level {
		case 1:
			size = fsTitle
		case 2:
			size = fsSection
		}
		spans := collectInlineSpans(n, src, p, spanStyle{weight: 700})
		if len(spans) > 0 {
			ui.RichText(c, spans...).FontSize(size).Bold().TextColor(p.Text).LineHeight(1.35).
				Margin(sp1, 0, 0, 0).Selectable().FillWidth()
		}

	case *ast.Paragraph:
		a.renderInlineParagraph(c, n, src)

	case *ast.TextBlock:
		a.renderInlineParagraph(c, n, src)

	case *ast.FencedCodeBlock:
		lang := strings.TrimSpace(string(n.Language(src)))
		code := extractLines(n, src)
		a.renderCodeBlock(c, lang, code)

	case *ast.CodeBlock:
		code := extractLines(n, src)
		a.renderCodeBlock(c, "", code)

	case *ast.Blockquote:
		ui.Column(c).FillWidth().Gap(sp1).Padding(sp1, 0, sp1, sp3).
			BorderWidth(0, 0, 0, 3).BorderColor(p.Accent).Children(func() {
			idx := 0
			for child := n.FirstChild(); child != nil; child = child.NextSibling() {
				a.renderMDBlock(c.Key(idx), child, src)
				idx++
			}
		})

	case *ast.List:
		ui.Column(c).FillWidth().Gap(sp1).Padding(0, 0, 0, sp1).Children(func() {
			num := n.Start
			if num <= 0 {
				num = 1
			}
			idx := 0
			for item := n.FirstChild(); item != nil; item = item.NextSibling() {
				marker := "•"
				if n.IsOrdered() {
					marker = fmt.Sprintf("%d.", num)
					num++
				}
				ui.Row(c.Key(idx)).FillWidth().Gap(sp2).AlignItems(ui.Start).Children(func() {
					ui.Text(c, marker).FontSize(fsBody).TextColor(p.Muted).Width(20).Shrink(0)
					ui.Column(c).Grow(1).Gap(sp1).Children(func() {
						ci := 0
						for sub := item.FirstChild(); sub != nil; sub = sub.NextSibling() {
							a.renderMDBlock(c.Key(ci), sub, src)
							ci++
						}
					})
				})
				idx++
			}
		})

	case *ast.ThematicBreak:
		ui.Divider(c).FillWidth()

	case *extast.Table:
		a.renderMDTable(c, n, src)

	default:
		if plain := strings.TrimSpace(extractPlainText(node, src)); plain != "" {
			ui.Text(c, plain).FontSize(fsBody).TextColor(p.Text).LineHeight(1.5).Selectable().FillWidth()
		}
	}
}

func (a *App) renderCodeBlock(c *ui.Context, lang, code string) {
	p := pal(c)
	code = strings.TrimRight(code, "\n")
	ui.Column(c).FillWidth().Gap(sp1).Padding(sp2, sp3).Radius(radius).
		Background(p.Surface).BorderWidth(1).BorderColor(p.Divider).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
			if lang != "" {
				muted(c, lang)
			}
			ui.Spacer(c)
			if ui.Button(c, a.T("asst.copy")).Clicked() {
				c.WriteClipboard(code)
				a.toast(a.T("common.copied"))
			}
		})
		ui.Text(c, code).Font("monospace").FontSize(fsSmall).TextColor(p.Text).LineHeight(1.45).Selectable().FillWidth()
	})
}

func (a *App) renderMDTable(c *ui.Context, table *extast.Table, src []byte) {
	p := pal(c)
	ui.Column(c).FillWidth().Radius(radius).BorderWidth(1).BorderColor(p.Divider).Children(func() {
		rowIdx := 0
		for row := table.FirstChild(); row != nil; row = row.NextSibling() {
			_, isHeader := row.(*extast.TableHeader)
			r := ui.Row(c.Key(rowIdx)).FillWidth().Gap(sp2).Padding(sp1+2, sp2).AlignItems(ui.Start)
			if isHeader {
				r.Background(p.Surface)
			}
			if rowIdx > 0 {
				r.BorderWidth(1, 0, 0, 0).BorderColor(p.Divider)
			}
			r.Children(func() {
				colIdx := 0
				for cell := row.FirstChild(); cell != nil; cell = cell.NextSibling() {
					textVal := strings.TrimSpace(extractPlainText(cell, src))
					el := ui.Text(c.Key(colIdx), textVal).FontSize(fsSmall).TextColor(p.Text).Grow(1).Selectable()
					if isHeader {
						el.FontWeight(600)
					}
					colIdx++
				}
			})
			rowIdx++
		}
	})
}

func (a *App) renderInlineParagraph(c *ui.Context, node ast.Node, src []byte) {
	p := pal(c)
	spans := collectInlineSpans(node, src, p, spanStyle{})
	if len(spans) == 0 {
		return
	}
	ui.RichText(c, spans...).FontSize(fsBody).TextColor(p.Text).LineHeight(1.5).Selectable().FillWidth()
}

type spanStyle struct {
	weight        int
	italic        bool
	strikethrough bool
	code          bool
	link          bool
}

func collectInlineSpans(node ast.Node, src []byte, p *palette, style spanStyle) []ui.Span {
	var spans []ui.Span
	appendSpan := func(s string, st spanStyle) {
		if s == "" {
			return
		}
		sp := ui.Span{
			Text:          s,
			Weight:        st.weight,
			Italic:        st.italic,
			Strikethrough: st.strikethrough,
		}
		if st.code {
			sp.Font = "monospace"
			sp.Size = fsSmall
			sp.Background = p.SurfaceHover
			sp.Radius = 4
			sp.PaddingX = 4
		}
		if st.link {
			sp.Color = p.Accent
			sp.Underline = true
		}
		spans = append(spans, sp)
	}

	var walk func(n ast.Node, st spanStyle)
	walk = func(n ast.Node, st spanStyle) {
		for child := n.FirstChild(); child != nil; child = child.NextSibling() {
			switch v := child.(type) {
			case *ast.Text:
				appendSpan(string(v.Segment.Value(src)), st)
				if v.HardLineBreak() {
					appendSpan("\n", st)
				} else if v.SoftLineBreak() {
					appendSpan("\n", st)
				}
			case *ast.String:
				appendSpan(string(v.Value), st)
			case *ast.CodeSpan:
				var sb strings.Builder
				for c := v.FirstChild(); c != nil; c = c.NextSibling() {
					if t, ok := c.(*ast.Text); ok {
						sb.Write(t.Segment.Value(src))
					}
				}
				cs := st
				cs.code = true
				appendSpan(sb.String(), cs)
			case *ast.Emphasis:
				es := st
				if v.Level >= 2 {
					es.weight = 600
				} else {
					es.italic = true
				}
				walk(v, es)
			case *extast.Strikethrough:
				ss := st
				ss.strikethrough = true
				walk(v, ss)
			case *ast.Link:
				ls := st
				ls.link = true
				walk(v, ls)
			case *ast.AutoLink:
				ls := st
				ls.link = true
				appendSpan(string(v.Label(src)), ls)
			default:
				walk(child, st)
			}
		}
	}
	walk(node, style)
	return spans
}

func extractLines(node ast.Node, src []byte) string {
	var sb strings.Builder
	lines := node.Lines()
	for i := 0; i < lines.Len(); i++ {
		seg := lines.At(i)
		sb.Write(seg.Value(src))
	}
	return sb.String()
}

func extractPlainText(node ast.Node, src []byte) string {
	var sb strings.Builder
	_ = ast.Walk(node, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch v := n.(type) {
		case *ast.Text:
			sb.Write(v.Segment.Value(src))
			if v.SoftLineBreak() || v.HardLineBreak() {
				sb.WriteByte(' ')
			}
		case *ast.String:
			sb.Write(v.Value)
		}
		return ast.WalkContinue, nil
	})
	return sb.String()
}
