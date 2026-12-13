package tray

import (
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
)

type palette struct {
	Dark         bool
	Canvas       ui.Color
	Surface      ui.Color
	SurfaceMuted ui.Color
	SurfaceHover ui.Color
	Border       ui.Color
	BorderStrong ui.Color
	Text         ui.Color
	TextMuted    ui.Color
	TextDim      ui.Color
	Accent       ui.Color
	AccentHover  ui.Color
	AccentText   ui.Color
	AccentSoft   ui.Color
	Danger       ui.Color
	Warning      ui.Color
	Success      ui.Color
	Info         ui.Color
}

func tinted(color ui.Color, dark bool) ui.Color {
	if dark {
		return color.Alpha(0.18)
	}
	return color.Alpha(0.12)
}

func makePalette(dark bool, canvas, surface, surfaceMuted, surfaceHover, border, borderStrong, text, textMuted, textDim, accent, accentHover, accentText, danger, warning, success, info string) palette {
	p := palette{
		Dark:         dark,
		Canvas:       ui.Hex(canvas),
		Surface:      ui.Hex(surface),
		SurfaceMuted: ui.Hex(surfaceMuted),
		SurfaceHover: ui.Hex(surfaceHover),
		Border:       ui.Hex(border),
		BorderStrong: ui.Hex(borderStrong),
		Text:         ui.Hex(text),
		TextMuted:    ui.Hex(textMuted),
		TextDim:      ui.Hex(textDim),
		Accent:       ui.Hex(accent),
		AccentHover:  ui.Hex(accentHover),
		AccentText:   ui.Hex(accentText),
		Danger:       ui.Hex(danger),
		Warning:      ui.Hex(warning),
		Success:      ui.Hex(success),
		Info:         ui.Hex(info),
	}
	p.AccentSoft = tinted(p.Accent, dark)
	return p
}

var darkPalette = makePalette(true,
	"#15171B", "#1C1F24", "#181A1E", "#23272D", "#2C3138", "#3D434C",
	"#E6E8EB", "#A1A8B2", "#6F7782",
	"#9D8BFF", "#B0A1FF", "#16131F",
	"#F07A7A", "#E2A947", "#57C690", "#73A9FF",
)

var lightPalette = makePalette(false,
	"#F5F6F8", "#FFFFFF", "#EFF1F4", "#F2F4F7", "#DFE3E8", "#C5CCD5",
	"#1C2026", "#5B6470", "#8C95A1",
	"#5B3FD9", "#4C31C4", "#FFFFFF",
	"#C53030", "#A86100", "#1E7F46", "#2563C9",
)

func paletteFor(dark bool) palette {
	if dark {
		return darkPalette
	}
	return lightPalette
}

func pal(c *ui.Context) palette {
	if c != nil && c.Theme() != nil && c.Theme().Dark {
		return darkPalette
	}
	return lightPalette
}

func dialogShadow(dark bool) ui.Color {
	if dark {
		return ui.Hex("#000000").Alpha(0.35)
	}
	return ui.Hex("#000000").Alpha(0.12)
}

var (
	uiCardTransition = ui.ElementTransition{
		Position:  true,
		Colors:    true,
		Shadows:   true,
		Animation: &ui.Snappy,
	}
	uiShadowTransition = ui.ElementTransition{
		Colors:    true,
		Shadows:   true,
		Animation: &ui.Snappy,
	}
	uiDialogTransition = ui.ElementTransition{
		Animation: &ui.Snappy,
		Enter:     &ui.Motion{Scale: 0.98, Opacity: 0},
	}
	uiPanelTransition = ui.ElementTransition{
		Colors:    true,
		Animation: &ui.Snappy,
	}
	uiColorTransition = ui.ElementTransition{
		Colors:    true,
		Animation: &ui.Snappy,
	}
)

func applyDialogChrome(backdrop, panel ui.Element, colors palette) {
	scrim := ui.Hex("#000000").Alpha(0.32)
	if colors.Dark {
		scrim = ui.Hex("#000000").Alpha(0.48)
	}
	backdrop.Background(scrim)
	panel.
		Background(colors.Surface).
		Border(1, colors.Border).
		Radius(10).
		Shadow(0, 8, 24, 0, dialogShadow(colors.Dark)).
		Transition(uiDialogTransition)
}

func uiTheme(dark bool) *ui.Theme {
	colors := paletteFor(dark)
	var t *ui.Theme
	if dark {
		t = ui.DarkTheme()
	} else {
		t = ui.LightTheme()
	}
	t.Dark = dark
	t.Background = colors.Canvas
	t.Surface = colors.Surface
	t.SurfaceHover = colors.SurfaceHover
	t.SurfacePressed = colors.SurfaceHover
	t.Border = colors.BorderStrong
	t.Text = colors.Text
	t.TextMuted = colors.TextMuted
	t.Accent = colors.Accent
	t.AccentHover = colors.AccentHover
	t.AccentPressed = colors.AccentHover
	t.AccentText = colors.AccentText
	t.InactiveAccent = colors.Accent
	t.Danger = colors.Danger
	t.Warning = colors.Warning
	t.Success = colors.Success
	t.Focus = colors.Accent
	t.FocusRingWidth = 1.5
	t.FocusRingOffset = 1
	t.Scrollbar = colors.BorderStrong
	t.ScrollbarWidth = 6
	t.Radius = 6
	t.FontSize = 13
	return t
}

func drawRoundedSurface(p *ui.Painter, r ui.Rect, bg, border ui.Color, radius float32) {
	if r.W <= 0 || r.H <= 0 {
		return
	}
	p.Fill(r, bg, radius)
	if border != ui.Transparent {
		p.Stroke(r, border, radius, 1)
	}
}

func drawPanel(p *ui.Painter, r ui.Rect, bg, border ui.Color) {
	drawRoundedSurface(p, r, bg, border, 8)
}

func drawListRow(p *ui.Painter, r ui.Rect, colors palette, hovered, selected bool) {
	bg, border := colors.Surface, colors.Border
	if hovered {
		bg = colors.SurfaceHover
	}
	if selected {
		bg, border = colors.AccentSoft, colors.Accent
	}
	drawRoundedSurface(p, r, bg, border, 6)
}

func uiPanel(c *ui.Context) ui.Element {
	colors := pal(c)
	return ui.Column(c).Background(colors.Surface).Border(1, colors.Border).Radius(8)
}

type btnVariant int

const (
	btnPrimary btnVariant = iota
	btnSecondary
	btnQuiet
	btnDanger
	btnDangerSolid
)

func uiButton(c *ui.Context, label string, v btnVariant) ui.Element {
	return uiButtonStyled(c, label, v, 12, 6, 13)
}

func uiButtonSmall(c *ui.Context, label string, v btnVariant) ui.Element {
	return uiButtonStyled(c, label, v, 9, 3.5, 12.5)
}

func uiButtonStyled(c *ui.Context, label string, v btnVariant, padX, padY, fontSize float32) ui.Element {
	colors := pal(c)
	btn := ui.ButtonBase(c).
		PaddingX(padX).
		PaddingY(padY).
		Cursor(ui.CursorPointer).
		Transition(uiColorTransition).
		Shrink(0)
	hovered := btn.Hovered()
	pressed := btn.Pressed()

	bg, hoverBg, fg, hoverFg, border := buttonColors(colors, v)
	fill := bg
	textCol := fg
	borderCol := border
	if hovered || pressed {
		fill = hoverBg
		textCol = hoverFg
	}

	btn.Draw(func(p *ui.Painter, r ui.Rect) {
		drawFill, drawBorder := fill, borderCol
		if btn.IsDisabled() {
			drawFill = colors.SurfaceMuted
			drawBorder = colors.Border
		}
		drawRoundedSurface(p, r, drawFill, drawBorder, 6)
	}).Children(func() {
		textColor := textCol
		if btn.IsDisabled() {
			textColor = colors.TextDim
		}
		ui.Text(c, label).FontSize(fontSize).TextColor(textColor).NoWrap()
	})
	return btn
}

func buttonColors(colors palette, v btnVariant) (bg, hoverBg, fg, hoverFg, border ui.Color) {
	switch v {
	case btnPrimary:
		return colors.Accent, colors.AccentHover, colors.AccentText, colors.AccentText, colors.Accent
	case btnQuiet:
		return ui.Transparent, colors.SurfaceHover, colors.TextMuted, colors.Text, ui.Transparent
	case btnDanger:
		return colors.Surface, tinted(colors.Danger, colors.Dark), colors.Danger, colors.Danger, colors.Danger.Alpha(0.5)
	case btnDangerSolid:
		return colors.Danger, colors.Danger.Alpha(0.86), ui.Hex("#FFFFFF"), ui.Hex("#FFFFFF"), colors.Danger
	default:
		return colors.Surface, colors.SurfaceHover, colors.Text, colors.Text, colors.BorderStrong
	}
}

func uiButtonSmallText(c *ui.Context, label string, v btnVariant, text ui.Color) ui.Element {
	colors := pal(c)
	btn := ui.ButtonBase(c).
		PaddingX(9).
		PaddingY(3.5).
		Cursor(ui.CursorPointer).
		Transition(uiColorTransition).
		Shrink(0)
	bg, hoverBg, _, _, border := buttonColors(colors, v)
	fill := bg
	if btn.Hovered() || btn.Pressed() {
		fill = hoverBg
	}
	btn.Draw(func(p *ui.Painter, r ui.Rect) {
		drawFill, drawBorder := fill, border
		if btn.IsDisabled() {
			drawFill = colors.SurfaceMuted
			drawBorder = colors.Border
		}
		drawRoundedSurface(p, r, drawFill, drawBorder, 6)
	}).Children(func() {
		textColor := text
		if btn.IsDisabled() {
			textColor = colors.TextDim
		}
		ui.Text(c, label).FontSize(12.5).TextColor(textColor).NoWrap()
	})
	return btn
}

func uiButtonChoice(c *ui.Context, label string, selected bool) ui.Element {
	colors := pal(c)
	btn := ui.ButtonBase(c).
		PaddingX(9).
		PaddingY(3.5).
		Cursor(ui.CursorPointer).
		Transition(uiColorTransition).
		Shrink(0)
	btn.Draw(func(p *ui.Painter, r ui.Rect) {
		bg, border := colors.Surface, colors.BorderStrong
		if selected {
			bg, border = colors.AccentSoft, colors.Accent
		} else if btn.Hovered() || btn.Pressed() {
			bg = colors.SurfaceHover
		}
		if btn.IsDisabled() {
			bg, border = colors.SurfaceMuted, colors.Border
		}
		drawRoundedSurface(p, r, bg, border, 6)
	}).Children(func() {
		fg := colors.Text
		if btn.IsDisabled() {
			fg = colors.TextDim
		}
		text := ui.Text(c, label).FontSize(12.5).TextColor(fg).NoWrap()
		if selected {
			text.Bold()
		}
	})
	return btn
}

type tone int

const (
	toneNeutral tone = iota
	toneInfo
	toneSuccess
	toneWarning
	toneDanger
	toneAccent
)

func toneColor(colors palette, t tone) ui.Color {
	switch t {
	case toneInfo:
		return colors.Info
	case toneSuccess:
		return colors.Success
	case toneWarning:
		return colors.Warning
	case toneDanger:
		return colors.Danger
	case toneAccent:
		return colors.Accent
	default:
		return colors.TextMuted
	}
}

func toneBackground(colors palette, t tone) ui.Color {
	if t == toneNeutral {
		return colors.SurfaceMuted
	}
	return tinted(toneColor(colors, t), colors.Dark)
}

func uiBadge(c *ui.Context, text string, t tone) ui.Element {
	colors := pal(c)
	return ui.Row(c).
		PaddingX(6).
		PaddingY(1.5).
		AlignItems(ui.Center).
		Shrink(0).
		Background(toneBackground(colors, t)).
		Radius(4).
		Children(func() {
			ui.Text(c, text).FontSize(11.5).Bold().TextColor(toneColor(colors, t)).NoWrap()
		})
}

func badgeTone(b Badge) tone {
	switch b {
	case BadgeError:
		return toneDanger
	case BadgePending:
		return toneWarning
	case BadgeRunning:
		return toneInfo
	case BadgeQueued, BadgeManual:
		return toneNeutral
	default:
		return toneNeutral
	}
}

func uiStatusDot(c *ui.Context, color ui.Color, pulse bool) ui.Element {
	return ui.Box(c).Size(12, 12).Shrink(0).Draw(func(p *ui.Painter, r ui.Rect) {
		cx, cy := r.X+r.W/2, r.Y+r.H/2
		if pulse {
			const period = 1600
			ms := float64(p.Now().UnixMilli() % period)
			t := float32(ms / period)
			p.After(120 * time.Millisecond)
			ringR := 4 + t*3
			ringRect := ui.Rect{X: cx - ringR, Y: cy - ringR, W: ringR * 2, H: ringR * 2}
			p.Stroke(ringRect, color.Alpha(1-t), ringR, 1.4)
		}
		const d float32 = 8
		dotRect := ui.Rect{X: cx - d/2, Y: cy - d/2, W: d, H: d}
		p.Fill(dotRect, color, d/2)
	})
}

func uiMeter(c *ui.Context, ratio float32, width, height float32) ui.Element {
	colors := pal(c)
	clamped := max(float32(0), min(float32(1), ratio))
	return ui.Box(c).Size(width, height).Shrink(0).Draw(func(p *ui.Painter, r ui.Rect) {
		p.Fill(r, colors.SurfaceMuted, 2)
		fillW := r.W * clamped
		if fillW > 0 {
			fill := colors.Accent
			if clamped >= 1 {
				fill = colors.Danger
			} else if clamped > 0.75 {
				fill = colors.Warning
			}
			p.Fill(ui.Rect{X: r.X, Y: r.Y, W: fillW, H: r.H}, fill, 2)
		}
	})
}

func uiPageBar(c *ui.Context, leading, actions func()) {
	colors := pal(c)
	ui.Row(c).
		FillWidth().
		Padding(0, 0, 12, 0).
		BorderWidth(0, 0, 1, 0).
		BorderColor(colors.Border).
		AlignItems(ui.Center).
		Gap(12).
		Wrap().
		Shrink(0).
		Children(func() {
			if leading != nil {
				ui.Row(c).Gap(10).AlignItems(ui.Center).Wrap().Children(leading)
			}
			ui.Spacer(c)
			if actions != nil {
				ui.Row(c).Gap(10).AlignItems(ui.Center).Wrap().Children(actions)
			}
		})
}

func uiSectionHeader(c *ui.Context, title, count string) {
	colors := pal(c)
	ui.Row(c).FillWidth().Gap(7).AlignItems(ui.Center).Children(func() {
		ui.Text(c, title).FontSize(15).Bold().TextColor(colors.Text).NoWrap()
		if count != "" {
			ui.Text(c, count).FontSize(12).TextColor(colors.TextDim).NoWrap()
		}
	})
}

func uiChevron(c *ui.Context, deg float32) ui.Element {
	colors := pal(c)
	return ui.Box(c).Size(14, 14).Shrink(0).Rotate(deg).Draw(func(p *ui.Painter, r ui.Rect) {
		var path ui.Path
		path.MoveTo(r.X+4.5, r.Y+3).LineTo(r.X+10, r.Y+7).LineTo(r.X+4.5, r.Y+11)
		p.StrokePath(&path, 1.6, colors.TextMuted)
	})
}

func uiCodeChip(c *ui.Context, text string) ui.Element {
	colors := pal(c)
	return ui.Box(c).
		PaddingX(6).
		PaddingY(1.5).
		Radius(4).
		Background(colors.SurfaceMuted).
		Border(1, colors.Border).
		Shrink(0).
		Children(func() {
			ui.Text(c, text).FontSize(12).TextColor(colors.TextMuted).NoWrap()
		})
}

func uiSwitch(c *ui.Context, on *bool, label string) ui.Element {
	colors := pal(c)
	sw := ui.SwitchBase(c, on).
		Gap(10).
		AlignItems(ui.Center).
		Cursor(ui.CursorPointer)
	target := float32(0)
	if *on {
		target = 1
	}
	pos := sw.AnimateTo("sw", target, ui.Snappy)
	sw.Children(func() {
		ui.Box(c).
			Size(34, 18).
			Shrink(0).
			Draw(func(p *ui.Painter, r ui.Rect) {
				track := colors.SurfaceMuted
				if *on {
					track = colors.Accent
				}
				p.Fill(r, track, 9)
				if !*on {
					p.Stroke(r, colors.BorderStrong, 9, 1)
				}
				const thumb = float32(14)
				travel := r.W - thumb - 4
				tx := r.X + 2 + travel*pos
				ty := r.Y + (r.H-thumb)/2
				p.Fill(ui.Rect{X: tx, Y: ty, W: thumb, H: thumb}, ui.Hex("#FFFFFF"), thumb/2)
			})
		if label != "" {
			ui.Text(c, label).FontSize(13).TextColor(colors.Text)
		}
	})
	return sw
}

func uiField(c *ui.Context, label string, value *string, placeholder string) ui.Element {
	colors := pal(c)
	var input ui.Element
	ui.Column(c).Grow(1).MinWidth(130).Gap(5).Children(func() {
		if label != "" {
			ui.Text(c, label).FontSize(12).Bold().TextColor(colors.TextMuted)
		}
		ui.Row(c).
			FillWidth().
			PaddingX(10).
			PaddingY(6).
			AlignItems(ui.Center).
			Background(colors.Surface).
			Border(1, colors.BorderStrong).
			Radius(6).
			Children(func() {
				input = ui.TextInputBase(c, value).
					Grow(1).
					Placeholder(placeholder).
					FontSize(13).
					TextColor(colors.Text)
			})
	})
	return input
}

func uiSegmented(c *ui.Context, selected *int, labels []string, matchKey string) ui.Element {
	return uiSegmentedStyled(c, selected, labels, matchKey, 10, 4, 12.5)
}

func uiSegmentedCompact(c *ui.Context, selected *int, labels []string, matchKey string) ui.Element {
	return uiSegmentedStyled(c, selected, labels, matchKey, 6.5, 3.5, 12)
}

func uiSegmentedStyled(c *ui.Context, selected *int, labels []string, matchKey string, padX, padY, fontSize float32) ui.Element {
	colors := pal(c)
	tabs := ui.TabsBase(c, selected, len(labels))
	return tabs.List.
		Gap(2).
		Wrap().
		Padding(2).
		Background(colors.SurfaceMuted).
		Border(1, colors.Border).
		Radius(7).
		Children(func() {
			for i, lbl := range labels {
				active := *selected == i
				tab := tabs.Tab(i).
					PaddingX(padX).
					PaddingY(padY).
					Center().
					Cursor(ui.CursorPointer).
					Radius(5)
				fg := colors.TextMuted
				if active {
					fg = colors.Text
					tab.Background(colors.Surface).Border(1, colors.BorderStrong)
					tab.Transition(ui.ElementTransition{
						Match:     matchKey,
						Colors:    true,
						Animation: &ui.Snappy,
					})
				} else if tab.Hovered() {
					fg = colors.Text
				}
				tab.Children(func() {
					text := ui.Text(c, lbl).FontSize(fontSize).TextColor(fg).NoWrap()
					if active {
						text.Bold()
					}
				})
			}
		})
}

func uiKPICard(c *ui.Context, title, value, sub string, onClick func()) ui.Element {
	colors := pal(c)
	var card ui.Element
	if onClick != nil {
		card = ui.ButtonBase(c).
			Grow(1).
			MinWidth(180).
			Padding(13, 14, 13, 14).
			Cursor(ui.CursorPointer)
	} else {
		card = ui.Column(c).
			Grow(1).
			MinWidth(180).
			Padding(13, 14, 13, 14)
	}

	card.Draw(func(p *ui.Painter, r ui.Rect) {
		bg := colors.Surface
		if onClick != nil && card.Hovered() {
			bg = colors.SurfaceHover
		}
		drawPanel(p, r, bg, colors.Border)
	}).Children(func() {
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			ui.Text(c, title).FontSize(12).TextColor(colors.TextMuted).NoWrap()
			ui.Text(c, value).
				FontSize(24).
				Bold().
				TextColor(colors.Text).
				ContentTransition(ui.ContentTransition{Numeric: true})
			if sub != "" {
				ui.Text(c, sub).FontSize(12).TextColor(colors.TextDim).MaxLines(1).Ellipsis("...")
			}
		})
	})

	if onClick != nil && card.Clicked() {
		onClick()
	}
	return card
}

type uiSegment struct {
	Label string
	Value float64
	Color ui.Color
}

func uiStackedBar(c *ui.Context, segments []uiSegment) ui.Element {
	colors := pal(c)
	var active []uiSegment
	total := 0.0
	for _, seg := range segments {
		if seg.Value > 0 {
			active = append(active, seg)
			total += seg.Value
		}
	}
	return ui.Box(c).
		FillWidth().
		Height(10).
		Draw(func(p *ui.Painter, r ui.Rect) {
			p.Fill(r, colors.SurfaceMuted, 4)
			if total <= 0 || len(active) == 0 {
				return
			}
			p.Clip(r, 4, func() {
				x := r.X
				for i, seg := range active {
					w := r.W * float32(seg.Value/total)
					if i == len(active)-1 || x+w > r.X+r.W {
						w = r.X + r.W - x
					}
					if w > 0 {
						p.Fill(ui.Rect{X: x, Y: r.Y, W: w, H: r.H}, seg.Color, 0)
					}
					x += w
				}
			})
		})
}

type uiBarItem struct {
	Key     string
	Label   string
	Value   float64
	Tooltip string
	Color   ui.Color
}

func uiBarChart(c *ui.Context, items []uiBarItem, maxVal float64, height float32) ui.Element {
	colors := pal(c)
	if maxVal <= 0 {
		for _, it := range items {
			if it.Value > maxVal {
				maxVal = it.Value
			}
		}
	}
	if maxVal <= 0 {
		maxVal = 1
	}
	return ui.Row(c).
		FillWidth().
		Height(height).
		Padding(12, 8, 4, 8).
		Gap(6).
		AlignItems(ui.End).
		Clip().
		Children(func() {
			availH := max(float32(40), height-40)
			for _, it := range items {
				frac := float32(it.Value / maxVal)
				if frac < 0.05 && it.Value > 0 {
					frac = 0.05
				}
				frac = min(float32(1), frac)
				col := ui.Column(c).Key(it.Key).Grow(1).MinWidth(0).AlignItems(ui.Center).Gap(4)
				if it.Tooltip != "" {
					col.Tooltip(it.Tooltip)
				}
				barH := col.AnimateTo("h", availH*frac, ui.Snappy)
				col.Children(func() {
					ui.Box(c).
						FillWidth().
						Height(barH).
						Background(it.Color).
						Radius(2)
					ui.Text(c, it.Label).FontSize(12).TextColor(colors.TextDim).MaxLines(1).Ellipsis("")
				})
			}
		})
}

func uiDisclosure(c *ui.Context, label string, open bool) ui.Element {
	colors := pal(c)
	btn := ui.ButtonBase(c).
		Role(ui.RoleDisclosure).
		Label(label).
		Expanded(open).
		PaddingX(8).
		PaddingY(3).
		Gap(5).
		AlignItems(ui.Center).
		Cursor(ui.CursorPointer).
		Radius(5)
	if btn.Hovered() {
		btn.Background(colors.SurfaceHover)
	}
	btn.Children(func() {
		deg := float32(0)
		if open {
			deg = 90
		}
		uiChevron(c, deg)
		ui.Text(c, label).FontSize(12).Bold().TextColor(colors.TextMuted).NoWrap()
	})
	return btn
}

func uiChoiceCurrentSegment(c *ui.Context, label string) {
	colors := pal(c)
	ui.Row(c).
		PaddingX(9).
		PaddingY(3.5).
		AlignItems(ui.Center).
		Background(colors.Surface).
		Border(1, colors.BorderStrong).
		Radius(5).
		Children(func() {
			ui.Text(c, label).FontSize(12.5).Bold().TextColor(colors.Text).NoWrap()
		})
}

func uiChoiceTile(c *ui.Context, label string, value *string, fallback, subtitle string, options [][2]string, feedback ...func()) bool {
	return uiChoiceTileSubtitle(c, label, value, fallback, subtitle, false, options, feedback...)
}

func uiChoiceTileDesc(c *ui.Context, label string, value *string, fallback, subtitle string, options [][2]string, feedback ...func()) bool {
	return uiChoiceTileSubtitle(c, label, value, fallback, subtitle, true, options, feedback...)
}

func uiChoiceTileSubtitle(c *ui.Context, label string, value *string, fallback, subtitle string, alwaysSubtitle bool, options [][2]string, feedback ...func()) bool {
	colors := pal(c)
	explicit := strings.TrimSpace(*value)
	cur := explicit
	if cur == "" {
		cur = fallback
	}
	changed := false
	ui.Column(c).
		Grow(1).
		MinWidth(210).
		Padding(12, 14, 12, 14).
		Gap(8).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, colors.Surface, colors.Border)
		}).
		Children(func() {
			ui.Text(c, label).FontSize(12).Bold().TextColor(colors.TextMuted).NoWrap()
			if (alwaysSubtitle || explicit == "") && subtitle != "" {
				ui.Text(c, subtitle).FontSize(12).TextColor(colors.TextDim).MaxLines(2).Ellipsis("...")
			}
			matched := false
			for _, opt := range options {
				if choiceValuesEqual(cur, opt[0]) {
					matched = true
					break
				}
			}
			ui.Row(c).FillWidth().Wrap().Gap(4).Padding(2).Background(colors.SurfaceMuted).Border(1, colors.Border).Radius(7).Children(func() {
				for _, opt := range options {
					optVal, optLbl := opt[0], opt[1]
					selected := choiceValuesEqual(cur, optVal)
					choice := ui.ButtonBase(c).PaddingX(9).PaddingY(3.5).Cursor(ui.CursorPointer).Radius(5)
					fg := colors.TextMuted
					if selected {
						fg = colors.Text
						choice.Background(colors.Surface).Border(1, colors.BorderStrong)
					} else if choice.Hovered() {
						fg = colors.Text
					}
					choice.Children(func() {
						text := ui.Text(c, optLbl).FontSize(12.5).TextColor(fg).NoWrap()
						if selected {
							text.Bold()
						}
					})
					if choice.Clicked() && !selected {
						*value = optVal
						changed = true
					}
				}
				if !matched && cur != "" {
					uiChoiceCurrentSegment(c, cur)
				}
			})
			for _, render := range feedback {
				render()
			}
		})
	return changed
}

func choiceValuesEqual(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if ad, err := time.ParseDuration(a); err == nil {
		if bd, err := time.ParseDuration(b); err == nil {
			return ad == bd
		}
	}
	return a == b
}
