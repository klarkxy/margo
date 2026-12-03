package tray

import (
	"math"
	"time"

	"github.com/egoist/mygo/ui"
)

// Static high-saturation Neo-Brutalist brand accents (shared across Light & Dark).
var (
	neoInk         = ui.Hex("#111111")
	neoPureWhite   = ui.Hex("#FFFFFF")
	neoYellow      = ui.Hex("#FFE500")
	neoYellowHover = ui.Hex("#FFF04D")
	neoPink        = ui.Hex("#FF8CE0")
	neoPinkHover   = ui.Hex("#FFA6E8")
	neoBlue        = ui.Hex("#5BA4F5")
	neoBlueHover   = ui.Hex("#78B6F8")
	neoMint        = ui.Hex("#7EE081")
	neoCoral       = ui.Hex("#FF5A5F")
	neoCoralHover  = ui.Hex("#FF787C")
)

type neoPalette struct {
	Dark         bool
	Canvas       ui.Color
	CanvasDim    ui.Color
	Surface      ui.Color
	SurfaceHover ui.Color
	Border       ui.Color
	Shadow       ui.Color
	Text         ui.Color
	Muted        ui.Color
	HeaderBg     ui.Color
	HeaderBorder ui.Color
	TickerBg     ui.Color
	TickerText   ui.Color
	TagBg        ui.Color
	TagText      ui.Color
	Ink          ui.Color
}

var lightPalette = neoPalette{
	Dark:         false,
	Canvas:       ui.Hex("#FFFDF5"),
	CanvasDim:    ui.Hex("#F3EFE0"),
	Surface:      ui.Hex("#FFFFFF"),
	SurfaceHover: ui.Hex("#F3EFE0"),
	Border:       ui.Hex("#111111"),
	Shadow:       ui.Hex("#111111"),
	Text:         ui.Hex("#111111"),
	Muted:        ui.Hex("#52525B"),
	HeaderBg:     ui.Hex("#FFE500"),
	HeaderBorder: ui.Hex("#111111"),
	TickerBg:     ui.Hex("#111111"),
	TickerText:   ui.Hex("#FFE500"),
	TagBg:        ui.Hex("#111111"),
	TagText:      ui.Hex("#FFE500"),
	Ink:          ui.Hex("#111111"),
}

var darkPalette = neoPalette{
	Dark:         true,
	Canvas:       ui.Hex("#181820"),
	CanvasDim:    ui.Hex("#20202B"),
	Surface:      ui.Hex("#262633"),
	SurfaceHover: ui.Hex("#313142"),
	Border:       ui.Hex("#F4F4EE"),
	Shadow:       ui.Hex("#050508"),
	Text:         ui.Hex("#F8F8F2"),
	Muted:        ui.Hex("#A8A8BD"),
	HeaderBg:     ui.Hex("#13131A"),
	HeaderBorder: ui.Hex("#FFE500"),
	TickerBg:     ui.Hex("#09090D"),
	TickerText:   ui.Hex("#FFE500"),
	TagBg:        ui.Hex("#09090D"),
	TagText:      ui.Hex("#FFE500"),
	Ink:          ui.Hex("#111111"),
}

func paletteFor(dark bool) neoPalette {
	if dark {
		return darkPalette
	}
	return lightPalette
}

func neoPal(c *ui.Context) neoPalette {
	if c != nil && c.Theme() != nil && c.Theme().Dark {
		return darkPalette
	}
	return lightPalette
}

var (
	neoCardTransition = ui.ElementTransition{
		Position:  true,
		Colors:    true,
		Shadows:   true,
		Animation: &ui.Snappy,
		Enter:     &ui.Motion{Y: 8, Opacity: 0},
	}
	neoShadowTransition = ui.ElementTransition{
		Colors:    true,
		Shadows:   true,
		Animation: &ui.Snappy,
	}
	neoDialogTransition = ui.ElementTransition{
		Animation: &ui.Bouncy,
		Enter:     &ui.Motion{Y: 16, Scale: 0.94, Opacity: 0},
	}
	neoPanelTransition = ui.ElementTransition{
		Animation: &ui.Snappy,
		Enter:     &ui.Motion{Y: 10, Opacity: 0},
	}
)

type neoVariant int

const (
	variantWhite neoVariant = iota
	variantYellow
	variantPink
	variantBlue
	variantCoral
	variantBlack
)

func neoTheme(dark bool) *ui.Theme {
	pal := paletteFor(dark)
	var t *ui.Theme
	if dark {
		t = ui.DarkTheme()
	} else {
		t = ui.LightTheme()
	}
	t.Dark = dark
	t.Background = pal.Canvas
	t.Surface = pal.Surface
	t.SurfaceHover = pal.SurfaceHover
	t.SurfacePressed = neoYellow
	t.Border = pal.Border
	t.Text = pal.Text
	t.TextMuted = pal.Muted
	t.Accent = neoYellow
	t.AccentHover = neoYellowHover
	t.AccentPressed = neoPink
	t.AccentText = neoInk
	t.InactiveAccent = neoYellow
	t.Danger = neoCoral
	t.Warning = neoYellow
	t.Success = neoMint
	t.Focus = pal.Border
	t.FocusRingWidth = 2
	t.FocusRingOffset = 2
	t.Inverse = pal.TickerBg
	t.InverseText = pal.TickerText
	t.Scrollbar = pal.Border
	t.ScrollbarWidth = 8
	t.Radius = 2
	t.FontSize = 13.5
	return t
}

func variantColors(pal neoPalette, v neoVariant) (bg, hover, fg ui.Color) {
	switch v {
	case variantYellow:
		return neoYellow, neoYellowHover, neoInk
	case variantPink:
		return neoPink, neoPinkHover, neoInk
	case variantBlue:
		return neoBlue, neoBlueHover, neoInk
	case variantCoral:
		return neoCoral, neoCoralHover, neoPureWhite
	case variantBlack:
		return pal.TagBg, ui.Hex("#27272A"), pal.TagText
	default:
		return pal.Surface, pal.SurfaceHover, pal.Text
	}
}

// neoButton builds a tactile Neo-Brutalist button with thick border,
// hard offset shadow, hover lift, and press-into-shadow spring animation.
func neoButton(c *ui.Context, label string, v neoVariant) ui.Element {
	return neoButtonStyled(c, label, v, 14, 7, 13)
}

func neoButtonSmall(c *ui.Context, label string, v neoVariant) ui.Element {
	return neoButtonStyled(c, label, v, 10, 5, 12)
}

func neoButtonStyled(c *ui.Context, label string, v neoVariant, padX, padY, fontSize float32) ui.Element {
	pal := neoPal(c)
	bg, hoverBg, fg := variantColors(pal, v)
	btn := ui.ButtonBase(c).
		PaddingX(padX).
		PaddingY(padY).
		Radius(2).
		Border(2, pal.Border).
		Cursor(ui.CursorPointer).
		Transition(neoShadowTransition)

	hovered := btn.Hovered()
	pressed := btn.Pressed()

	fill := bg
	var dx, dy float32
	var sx, sy float32 = 4, 4
	if pressed {
		fill = hoverBg
		dx, dy = 3, 3
		sx, sy = 1, 1
	} else if hovered {
		fill = hoverBg
		dx, dy = -1.5, -1.5
		sx, sy = 5.5, 5.5
	}

	btn.Background(fill).
		Shadow(sx, sy, 0, 0, pal.Shadow).
		AnimatePose(ui.Pose{X: dx, Y: dy}, ui.Snappy).
		Children(func() {
			ui.Text(c, label).FontSize(fontSize).Bold().TextColor(fg).NoWrap()
		})
	return btn
}

// neoSticker renders a bold, slightly tilted sticker badge with a hard shadow.
func neoSticker(c *ui.Context, label string, bg, fg ui.Color, tilt float32) ui.Element {
	pal := neoPal(c)
	el := ui.Row(c).
		PaddingX(8).
		PaddingY(3).
		Radius(2).
		Background(bg).
		Border(2, pal.Border).
		Shadow(2.5, 2.5, 0, 0, pal.Shadow).
		AlignItems(ui.Center).
		Shrink(0)
	if tilt != 0 {
		el.Rotate(tilt)
	}
	return el.Children(func() {
		ui.Text(c, label).FontSize(11).Bold().LetterSpacing(0.4).TextColor(fg).NoWrap()
	})
}

// neoBadgeColors maps a PR Badge to its Neo-Brutalist high-contrast colors.
func neoBadgeColors(pal neoPalette, b Badge) (bg, fg ui.Color) {
	switch b {
	case BadgeError:
		return neoCoral, neoPureWhite
	case BadgePending:
		return neoYellow, neoInk
	case BadgeRunning:
		return neoBlue, neoInk
	case BadgeQueued:
		return neoPink, neoInk
	case BadgeManual:
		return pal.CanvasDim, pal.Text
	default:
		return pal.Surface, pal.Text
	}
}

// neoWindowDots draws the three iconic Neo-Brutalist window chrome dots
// (ink/yellow, hot pink, mint green) with crisp outlines.
func neoWindowDots(c *ui.Context) ui.Element {
	pal := neoPal(c)
	firstDot := neoInk
	if pal.Dark {
		firstDot = neoYellow
	}
	return ui.Box(c).Size(54, 14).Shrink(0).Draw(func(p *ui.Painter, r ui.Rect) {
		dots := [3]ui.Color{firstDot, neoPink, neoMint}
		const d float32 = 12
		const gap float32 = 7
		cy := r.Y + (r.H-d)/2
		for i, col := range dots {
			rect := ui.Rect{X: r.X + float32(i)*(d+gap), Y: cy, W: d, H: d}
			p.Fill(rect, col, d/2)
			p.Stroke(rect, pal.Border, d/2, 1.8)
		}
	})
}

// neoStarIcon draws a sharp 5-point geometric star for the ticker ribbon.
func neoStarIcon(c *ui.Context, size float32, color ui.Color) ui.Element {
	return ui.Box(c).Size(size, size).Shrink(0).Draw(func(p *ui.Painter, r ui.Rect) {
		var path ui.Path
		cx, cy := r.X+r.W/2, r.Y+r.H/2
		outer, inner := r.W*0.48, r.W*0.21
		for i := range 10 {
			rad := outer
			if i%2 == 1 {
				rad = inner
			}
			a := float64(i)*math.Pi/5 - math.Pi/2
			x, y := cx+rad*float32(math.Cos(a)), cy+rad*float32(math.Sin(a))
			if i == 0 {
				path.MoveTo(x, y)
			} else {
				path.LineTo(x, y)
			}
		}
		path.Close()
		p.FillPath(&path, color)
	})
}

// neoStatusDot draws a ringed status indicator dot with a subtle pulse when active.
func neoStatusDot(c *ui.Context, color ui.Color, pulse bool) ui.Element {
	return ui.Box(c).Size(14, 14).Shrink(0).Draw(func(p *ui.Painter, r ui.Rect) {
		cx, cy := r.X+r.W/2, r.Y+r.H/2
		if pulse {
			const period = 1600
			ms := float64(p.Now().UnixMilli() % period)
			t := float32(ms / period)
			p.After(50 * time.Millisecond)
			ringR := 4 + t*3
			ringRect := ui.Rect{X: cx - ringR, Y: cy - ringR, W: ringR * 2, H: ringR * 2}
			p.Stroke(ringRect, color.Alpha(1-t), ringR, 1.8)
		}
		const d float32 = 9
		dotRect := ui.Rect{X: cx - d/2, Y: cy - d/2, W: d, H: d}
		p.Fill(dotRect, color, d/2)
		p.Stroke(dotRect, neoInk, d/2, 1.5)
	})
}

// neoCheckbox builds a thick-bordered Neo-Brutalist checkbox with a spring-animated checkmark.
func neoCheckbox(c *ui.Context, checked *bool, label string) ui.Element {
	pal := neoPal(c)
	cb := ui.CheckboxBase(c, checked).
		Gap(10).
		AlignItems(ui.Center).
		Cursor(ui.CursorPointer)
	target := float32(0)
	if *checked {
		target = 1
	}
	prog := cb.AnimateTo("tick", target, ui.Snappy)
	cb.Children(func() {
		boxFill := pal.Surface
		if *checked {
			boxFill = neoYellow
		}
		ui.Box(c).
			Size(20, 20).
			Radius(2).
			Background(boxFill).
			Border(2, pal.Border).
			Shadow(2, 2, 0, 0, pal.Shadow).
			Shrink(0).
			Transition(neoShadowTransition).
			Draw(func(p *ui.Painter, r ui.Rect) {
				if prog <= 0.02 {
					return
				}
				var path ui.Path
				x0, y0 := r.X+4.5, r.Y+10.5
				x1, y1 := r.X+8.5, r.Y+14.5
				x2, y2 := r.X+15.5, r.Y+5.5
				if prog < 0.45 {
					k := prog / 0.45
					path.MoveTo(x0, y0).LineTo(x0+(x1-x0)*k, y0+(y1-y0)*k)
				} else {
					k := (prog - 0.45) / 0.55
					if k > 1 {
						k = 1
					}
					path.MoveTo(x0, y0).LineTo(x1, y1).LineTo(x1+(x2-x1)*k, y1+(y2-y1)*k)
				}
				p.StrokePath(&path, 2.4, neoInk)
			})
		if label != "" {
			ui.Text(c, label).FontSize(13.5).Bold().TextColor(pal.Text)
		}
	})
	return cb
}

// neoChevron draws a sharp Neo-Brutalist disclosure arrow rotated by deg degrees.
func neoChevron(c *ui.Context, deg float32) ui.Element {
	pal := neoPal(c)
	return ui.Box(c).Size(16, 16).Shrink(0).Rotate(deg).Draw(func(p *ui.Painter, r ui.Rect) {
		var path ui.Path
		path.MoveTo(r.X+5.5, r.Y+3.5).LineTo(r.X+11.5, r.Y+8).LineTo(r.X+5.5, r.Y+12.5)
		p.StrokePath(&path, 2.2, pal.Text)
	})
}

// neoHighlightPill renders a yellow-highlighted inline code/path tag.
func neoHighlightPill(c *ui.Context, text string) ui.Element {
	pal := neoPal(c)
	return ui.Box(c).
		PaddingX(6).
		PaddingY(2).
		Radius(2).
		Background(neoYellow).
		Border(1.5, pal.Border).
		Shrink(0).
		Children(func() {
			ui.Text(c, text).FontSize(11.5).Bold().TextColor(neoInk).NoWrap()
		})
}

// neoSectionHeading renders a bold section header with a colored accent block.
func neoSectionHeading(c *ui.Context, title string, accent ui.Color) ui.Element {
	pal := neoPal(c)
	return ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Box(c).Size(10, 18).Background(accent).Border(2, pal.Border).Shrink(0)
		ui.Text(c, title).FontSize(14).Bold().LetterSpacing(0.5).TextColor(pal.Text)
	})
}

// neoSwitch builds a Neo-Brutalist toggle switch with spring-animated sliding thumb.
func neoSwitch(c *ui.Context, on *bool, label string) ui.Element {
	pal := neoPal(c)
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
		trackBg := pal.CanvasDim
		if *on {
			trackBg = neoMint
		}
		ui.Box(c).
			Size(44, 24).
			Radius(2).
			Background(trackBg).
			Border(2, pal.Border).
			Shadow(2.5, 2.5, 0, 0, pal.Shadow).
			Shrink(0).
			Transition(neoShadowTransition).
			Draw(func(p *ui.Painter, r ui.Rect) {
				thumbW := float32(16)
				thumbH := float32(16)
				travel := r.W - thumbW - 8
				tx := r.X + 4 + travel*pos
				ty := r.Y + (r.H-thumbH)/2
				thumb := ui.Rect{X: tx, Y: ty, W: thumbW, H: thumbH}
				p.Fill(thumb, neoPureWhite, 1)
				p.Stroke(thumb, neoInk, 1, 2)
			})
		if label != "" {
			ui.Text(c, label).FontSize(13).Bold().TextColor(pal.Text)
		}
	})
	return sw
}

// neoField renders a labelled Neo-Brutalist text input box and returns the
// inner TextInputBase element so callers can check Changed() accurately.
func neoField(c *ui.Context, label string, value *string, placeholder string) ui.Element {
	pal := neoPal(c)
	var input ui.Element
	ui.Column(c).Grow(1).MinWidth(140).Gap(4).Children(func() {
		if label != "" {
			ui.Text(c, label).FontSize(11.5).Bold().TextColor(pal.Text)
		}
		ui.Row(c).
			FillWidth().
			PaddingX(10).
			PaddingY(6).
			Radius(2).
			Background(pal.Surface).
			Border(2, pal.Border).
			Shadow(2.5, 2.5, 0, 0, pal.Shadow).
			AlignItems(ui.Center).
			Children(func() {
				input = ui.TextInputBase(c, value).
					Grow(1).
					Placeholder(placeholder).
					FontSize(12.5).
					TextColor(pal.Text)
			})
	})
	return input
}

// neoSegmented renders a Neo-Brutalist segmented control with sliding Match highlight.
func neoSegmented(c *ui.Context, selected *int, labels []string, matchKey string) ui.Element {
	pal := neoPal(c)
	tabs := ui.TabsBase(c, selected, len(labels))
	return tabs.List.
		Gap(4).
		Padding(3).
		Radius(2).
		Background(pal.Surface).
		Border(2, pal.Border).
		Shadow(2.5, 2.5, 0, 0, pal.Shadow).
		Children(func() {
			for i, lbl := range labels {
				active := *selected == i
				tab := tabs.Tab(i).
					PaddingX(10).
					PaddingY(5).
					Radius(2).
					Center().
					Cursor(ui.CursorPointer)
				fg := pal.Text
				if active {
					fg = neoInk
					tab.Background(neoYellow).
						Border(1.5, pal.Border).
						Transition(ui.ElementTransition{
							Match:     matchKey,
							Colors:    true,
							Animation: &ui.Snappy,
						})
				} else if tab.Hovered() {
					tab.Background(pal.SurfaceHover)
				}
				tab.Children(func() {
					ui.Text(c, lbl).FontSize(12).Bold().TextColor(fg).NoWrap()
				})
			}
		})
}

// neoKPICard renders a high-contrast Neo-Brutalist metric card.
func neoKPICard(c *ui.Context, title, value, sub string, accent ui.Color, onClick func()) ui.Element {
	pal := neoPal(c)
	var card ui.Element
	if onClick != nil {
		card = ui.ButtonBase(c).
			Grow(1).
			MinWidth(180).
			Radius(2).
			Background(pal.Surface).
			Border(2.5, pal.Border).
			Cursor(ui.CursorPointer).
			Transition(neoShadowTransition)
		var dx, dy float32
		sx, sy := float32(5), float32(5)
		if card.Pressed() {
			dx, dy = 3, 3
			sx, sy = 1.5, 1.5
		} else if card.Hovered() {
			dx, dy = -1.5, -1.5
			sx, sy = 6.5, 6.5
		}
		card.Shadow(sx, sy, 0, 0, pal.Shadow).AnimatePose(ui.Pose{X: dx, Y: dy}, ui.Snappy)
	} else {
		card = ui.Column(c).
			Grow(1).
			MinWidth(180).
			Radius(2).
			Background(pal.Surface).
			Border(2.5, pal.Border).
			Shadow(5, 5, 0, 0, pal.Shadow)
	}

	card.Children(func() {
		ui.Column(c).FillWidth().Children(func() {
			ui.Row(c).
				FillWidth().
				PaddingX(12).
				PaddingY(6).
				Background(accent).
				BorderWidth(0, 0, 2, 0).
				BorderColor(pal.Border).
				AlignItems(ui.Center).
				Children(func() {
					fg := neoInk
					if accent == neoCoral {
						fg = neoPureWhite
					}
					ui.Text(c, title).FontSize(11.5).Bold().LetterSpacing(0.5).TextColor(fg).NoWrap()
				})
			ui.Column(c).FillWidth().Padding(14).Gap(4).Children(func() {
				ui.Text(c, value).
					FontSize(26).
					Bold().
					TextColor(pal.Text).
					ContentTransition(ui.ContentTransition{Numeric: true})
				if sub != "" {
					ui.Text(c, sub).FontSize(11.5).Bold().TextColor(pal.Muted).MaxLines(1).Ellipsis("...")
				}
			})
		})
	})

	if onClick != nil && card.Clicked() {
		onClick()
	}
	return card
}

type neoSegment struct {
	Label string
	Value float64
	Color ui.Color
}

// neoStackedBar draws a Neo-Brutalist proportional stacked bar with thick borders.
func neoStackedBar(c *ui.Context, segments []neoSegment) ui.Element {
	pal := neoPal(c)
	total := 0.0
	for _, s := range segments {
		if s.Value > 0 {
			total += s.Value
		}
	}
	return ui.Box(c).
		FillWidth().
		Height(26).
		Radius(2).
		Background(pal.CanvasDim).
		Border(2, pal.Border).
		Shadow(3, 3, 0, 0, pal.Shadow).
		Clip().
		Draw(func(p *ui.Painter, r ui.Rect) {
			if total <= 0 {
				return
			}
			x := r.X
			for i, s := range segments {
				if s.Value <= 0 {
					continue
				}
				w := r.W * float32(s.Value/total)
				if i == len(segments)-1 {
					w = r.X + r.W - x
				}
				p.Fill(ui.Rect{X: x, Y: r.Y, W: w, H: r.H}, s.Color, 0)
				if x > r.X {
					p.Line(x, r.Y, x, r.Y+r.H, 2, neoInk)
				}
				x += w
			}
		})
}

type neoBarItem struct {
	Key     string
	Label   string
	Value   float64
	Tooltip string
	Color   ui.Color
}

// neoBarChart renders a Neo-Brutalist vertical bar chart with spring-animated bar heights.
func neoBarChart(c *ui.Context, items []neoBarItem, maxVal float64, height float32) ui.Element {
	pal := neoPal(c)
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
		Padding(12, 10, 6, 10).
		Radius(2).
		Background(pal.Canvas).
		Border(2, pal.Border).
		Gap(6).
		AlignItems(ui.End).
		Clip().
		Children(func() {
			availH := height - 42
			if availH < 40 {
				availH = 40
			}
			for _, it := range items {
				frac := float32(it.Value / maxVal)
				if frac < 0.04 && it.Value > 0 {
					frac = 0.04
				}
				if frac > 1 {
					frac = 1
				}
				col := ui.Column(c).Key(it.Key).Grow(1).MinWidth(0).AlignItems(ui.Center).Gap(4)
				if it.Tooltip != "" {
					col.Tooltip(it.Tooltip)
				}
				barH := col.AnimateTo("h", availH*frac, ui.Snappy)
				col.Children(func() {
					ui.Box(c).
						FillWidth().
						Height(barH).
						Radius(1).
						Background(it.Color).
						Border(2, pal.Border).
						Shadow(2, 2, 0, 0, pal.Shadow)
					ui.Text(c, it.Label).FontSize(10).Bold().TextColor(pal.Muted).MaxLines(1).Ellipsis("")
				})
			}
		})
}
