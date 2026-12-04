package tray

import (
	"math"
	"time"

	"github.com/egoist/mygo/ui"
)

// Dohna Dohna Cyber-Pop brand accents (shared across Dohna Dark & Pop Light).
var (
	dohnaInk          = ui.Hex("#090812")
	dohnaPureWhite    = ui.Hex("#F7F6FF")
	dohnaMagenta      = ui.Hex("#FF1E7E")
	dohnaMagentaHover = ui.Hex("#FF4796")
	dohnaYellow       = ui.Hex("#FCEE0A")
	dohnaYellowHover  = ui.Hex("#FFF352")
	dohnaCyan         = ui.Hex("#00E5FF")
	dohnaCyanHover    = ui.Hex("#4DF0FF")
	dohnaLime         = ui.Hex("#2BFF88")
	dohnaCoral        = ui.Hex("#FF2E55")
	dohnaCoralHover   = ui.Hex("#FF5978")
)

type dohnaPalette struct {
	Dark         bool
	Canvas       ui.Color
	CanvasDim    ui.Color
	Surface      ui.Color
	SurfaceHover ui.Color
	InputBg      ui.Color
	Border       ui.Color
	BorderStrong ui.Color
	Shadow       ui.Color
	Text         ui.Color
	Muted        ui.Color
	Dim          ui.Color
	HeaderBg     ui.Color
	HeaderBorder ui.Color
	TickerBg     ui.Color
	TickerText   ui.Color
	TagBg        ui.Color
	TagText      ui.Color
	GhostText    ui.Color
	StripeA      ui.Color
	StripeB      ui.Color
	HalftoneDot  ui.Color
}

var darkPalette = dohnaPalette{
	Dark:         true,
	Canvas:       ui.Hex("#090812"),
	CanvasDim:    ui.Hex("#131124"),
	Surface:      ui.Hex("#17142B"),
	SurfaceHover: ui.Hex("#221E3D"),
	InputBg:      ui.Hex("#1C1934"),
	Border:       ui.Hex("#FFFFFF").Alpha(0.12),
	BorderStrong: ui.Hex("#FFFFFF").Alpha(0.26),
	Shadow:       ui.Hex("#04030A"),
	Text:         ui.Hex("#F7F6FF"),
	Muted:        ui.Hex("#A4A0C4"),
	Dim:          ui.Hex("#6C688F"),
	HeaderBg:     ui.Hex("#07060E"),
	HeaderBorder: ui.Hex("#FF1E7E"),
	TickerBg:     ui.Hex("#0E0C1D"),
	TickerText:   ui.Hex("#C7C2E2"),
	TagBg:        ui.Hex("#1D1A34"),
	TagText:      ui.Hex("#00E5FF"),
	GhostText:    ui.Hex("#FFFFFF").Alpha(0.055),
	StripeA:      ui.Hex("#FCEE0A").Alpha(0.13),
	StripeB:      ui.Hex("#FF1E7E").Alpha(0.13),
	HalftoneDot:  ui.Hex("#FF1E7E").Alpha(0.14),
}

var lightPalette = dohnaPalette{
	Dark:         false,
	Canvas:       ui.Hex("#F3F0E8"),
	CanvasDim:    ui.Hex("#E7E2D5"),
	Surface:      ui.Hex("#FFFFFF"),
	SurfaceHover: ui.Hex("#FAF8F2"),
	InputBg:      ui.Hex("#F7F4EC"),
	Border:       ui.Hex("#131124").Alpha(0.14),
	BorderStrong: ui.Hex("#131124").Alpha(0.32),
	Shadow:       ui.Hex("#11101D"),
	Text:         ui.Hex("#131124"),
	Muted:        ui.Hex("#534F6E"),
	Dim:          ui.Hex("#84809E"),
	HeaderBg:     ui.Hex("#11101D"),
	HeaderBorder: ui.Hex("#E8126E"),
	TickerBg:     ui.Hex("#19172B"),
	TickerText:   ui.Hex("#D8D4EE"),
	TagBg:        ui.Hex("#211E38"),
	TagText:      ui.Hex("#00E5FF"),
	GhostText:    ui.Hex("#131124").Alpha(0.06),
	StripeA:      ui.Hex("#131124").Alpha(0.06),
	StripeB:      ui.Hex("#E8126E").Alpha(0.09),
	HalftoneDot:  ui.Hex("#E8126E").Alpha(0.11),
}

func paletteFor(dark bool) dohnaPalette {
	if dark {
		return darkPalette
	}
	return lightPalette
}

func dohnaPal(c *ui.Context) dohnaPalette {
	if c != nil && c.Theme() != nil && c.Theme().Dark {
		return darkPalette
	}
	return lightPalette
}

var (
	dohnaCardTransition = ui.ElementTransition{
		Position:  true,
		Colors:    true,
		Shadows:   true,
		Animation: &ui.Snappy,
		Enter:     &ui.Motion{Y: 6, Opacity: 0},
	}
	dohnaShadowTransition = ui.ElementTransition{
		Colors:    true,
		Shadows:   true,
		Animation: &ui.Snappy,
	}
	dohnaDialogTransition = ui.ElementTransition{
		Animation: &ui.Bouncy,
		Enter:     &ui.Motion{Y: 14, Scale: 0.95, Opacity: 0},
	}
	dohnaPanelTransition = ui.ElementTransition{
		Animation: &ui.Snappy,
		Enter:     &ui.Motion{Y: 8, Opacity: 0},
	}
)

type dohnaVariant int

const (
	variantSecondary dohnaVariant = iota
	variantPrimary
	variantMagenta
	variantCyan
	variantDanger
	variantConsole
)

func dohnaTheme(dark bool) *ui.Theme {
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
	t.SurfacePressed = dohnaMagenta
	t.Border = pal.BorderStrong
	t.Text = pal.Text
	t.TextMuted = pal.Muted
	t.Accent = dohnaMagenta
	t.AccentHover = dohnaMagentaHover
	t.AccentPressed = dohnaYellow
	t.AccentText = dohnaPureWhite
	t.InactiveAccent = dohnaCyan
	t.Danger = dohnaCoral
	t.Warning = dohnaYellow
	t.Success = dohnaLime
	t.Focus = dohnaCyan
	t.FocusRingWidth = 1.5
	t.FocusRingOffset = 1
	t.Inverse = pal.TickerBg
	t.InverseText = pal.TickerText
	t.Scrollbar = pal.BorderStrong
	t.ScrollbarWidth = 7
	t.Radius = 2
	t.FontSize = 13.5
	return t
}

func slantPath(r ui.Rect, slant float32) ui.Path {
	var path ui.Path
	s := min(slant, r.W*0.32)
	path.MoveTo(r.X+s, r.Y)
	path.LineTo(r.X+r.W, r.Y)
	path.LineTo(r.X+r.W-s, r.Y+r.H)
	path.LineTo(r.X, r.Y+r.H)
	path.Close()
	return path
}

func drawSlantBox(p *ui.Painter, r ui.Rect, slant float32, bg, borderCol ui.Color, borderW float32, shadowCol ui.Color, sx, sy float32) {
	if r.W <= 2 || r.H <= 2 {
		return
	}
	if sx != 0 || sy != 0 {
		sp := slantPath(ui.Rect{X: r.X + sx, Y: r.Y + sy, W: r.W, H: r.H}, slant)
		p.FillPath(&sp, shadowCol)
	}
	mainPath := slantPath(r, slant)
	p.FillPath(&mainPath, bg)
	if borderW > 0 {
		p.StrokePath(&mainPath, borderW, borderCol)
	}
}

func chamferTopRightPath(r ui.Rect, cut float32) ui.Path {
	var path ui.Path
	c := min(cut, min(r.W*0.35, r.H*0.45))
	path.MoveTo(r.X, r.Y)
	path.LineTo(r.X+r.W-c, r.Y)
	path.LineTo(r.X+r.W, r.Y+c)
	path.LineTo(r.X+r.W, r.Y+r.H)
	path.LineTo(r.X, r.Y+r.H)
	path.Close()
	return path
}

func chamferBottomRightPath(r ui.Rect, cut float32) ui.Path {
	var path ui.Path
	c := min(cut, min(r.W*0.35, r.H*0.35))
	path.MoveTo(r.X, r.Y)
	path.LineTo(r.X+r.W, r.Y)
	path.LineTo(r.X+r.W, r.Y+r.H-c)
	path.LineTo(r.X+r.W-c, r.Y+r.H)
	path.LineTo(r.X, r.Y+r.H)
	path.Close()
	return path
}

type cardAccentEdge int

const (
	accentLeft cardAccentEdge = iota
	accentTop
)

// drawChamferSurface renders a sleek box-free Dohna card with subtle 1px border,
// chamfered corner, and a crisp neon edge bar (zero heavy double-framing).
func drawChamferSurface(p *ui.Painter, r ui.Rect, cut float32, bg, borderCol, accent ui.Color, edge cardAccentEdge, accentW float32, bottomRight bool, stripes bool, stripeCol ui.Color) {
	if r.W <= 2 || r.H <= 2 {
		return
	}
	var poly ui.Path
	if bottomRight {
		poly = chamferBottomRightPath(r, cut)
	} else {
		poly = chamferTopRightPath(r, cut)
	}
	p.FillPath(&poly, bg)

	if stripes {
		bandH := min(float32(9), r.H)
		step := float32(14)
		for x := r.X - bandH; x < r.X+r.W; x += step {
			x0 := max(r.X, x)
			x1 := min(r.X+r.W-cut, x+6)
			if x1 > x0 {
				p.Line(x0, r.Y+bandH, min(r.X+r.W-cut, x0+bandH*0.8), r.Y+1, 3, stripeCol)
			}
		}
	}

	p.StrokePath(&poly, 1, borderCol)

	if accentW > 0 {
		switch edge {
		case accentTop:
			w := r.W - cut
			if bottomRight {
				w = r.W
			}
			if w > 0 {
				p.Fill(ui.Rect{X: r.X, Y: r.Y, W: w, H: accentW}, accent, 0)
			}
		default:
			p.Fill(ui.Rect{X: r.X, Y: r.Y, W: accentW, H: r.H}, accent, 0)
		}
	}
}

func variantSpec(pal dohnaPalette, v dohnaVariant) (bg, hoverBg, fg, borderCol, shadowCol ui.Color) {
	switch v {
	case variantPrimary:
		return dohnaYellow, dohnaYellowHover, dohnaInk, dohnaYellow, dohnaMagenta
	case variantMagenta:
		return dohnaMagenta, dohnaMagentaHover, dohnaPureWhite, dohnaMagenta, dohnaYellow
	case variantCyan:
		return dohnaCyan, dohnaCyanHover, dohnaInk, dohnaCyan, dohnaMagenta
	case variantDanger:
		return pal.InputBg, dohnaCoral, pal.Text, dohnaCoral, dohnaCoral
	case variantConsole:
		return ui.Hex("#1B1830"), ui.Hex("#262244"), dohnaPureWhite, ui.Hex("#FFFFFF").Alpha(0.28), dohnaCyan
	default:
		return pal.Surface, pal.SurfaceHover, pal.Text, pal.BorderStrong, dohnaCyan
	}
}

// dohnaButton builds a slanted Cyber-Pop parallelogram button with neon offset shadow.
func dohnaButton(c *ui.Context, label string, v dohnaVariant) ui.Element {
	return dohnaButtonStyled(c, label, v, 15, 7, 12.5)
}

func dohnaButtonSmall(c *ui.Context, label string, v dohnaVariant) ui.Element {
	return dohnaButtonStyled(c, label, v, 11, 4.5, 11.5)
}

func dohnaButtonStyled(c *ui.Context, label string, v dohnaVariant, padX, padY, fontSize float32) ui.Element {
	pal := dohnaPal(c)
	bg, hoverBg, fg, borderCol, shadowCol := variantSpec(pal, v)
	btn := ui.ButtonBase(c).
		PaddingX(padX).
		PaddingY(padY).
		Cursor(ui.CursorPointer).
		Shrink(0)

	hovered := btn.Hovered()
	pressed := btn.Pressed()

	fill := bg
	textCol := fg
	var dx, dy float32
	var sx, sy float32
	if v == variantPrimary || v == variantMagenta {
		sx, sy = 3.5, 3.5
	}
	if pressed {
		fill = hoverBg
		if v == variantDanger {
			textCol = dohnaPureWhite
		}
		dx, dy = 1.5, 1.5
		sx, sy = 1.5, 1.5
	} else if hovered {
		fill = hoverBg
		if v == variantDanger {
			textCol = dohnaPureWhite
		}
		dx, dy = -1, -1
		sx, sy = 4, 4
	}

	bCol := borderCol
	if hovered && v == variantSecondary {
		bCol = dohnaCyan
	}

	btn.AnimatePose(ui.Pose{X: dx, Y: dy}, ui.Snappy).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawSlantBox(p, r, 6, fill, bCol, 1.5, shadowCol, sx, sy)
		}).
		Children(func() {
			ui.Text(c, label).FontSize(fontSize).Bold().LetterSpacing(0.4).TextColor(textCol).NoWrap()
		})
	return btn
}

// dohnaSticker renders a slanted pop sticker tag with optional tilt and hard shadow.
func dohnaSticker(c *ui.Context, label string, bg, fg ui.Color, tilt float32) ui.Element {
	return dohnaStickerShadow(c, label, bg, fg, ui.Transparent, tilt)
}

func dohnaStickerShadow(c *ui.Context, label string, bg, fg, shadowCol ui.Color, tilt float32) ui.Element {
	var sx, sy float32
	if shadowCol != ui.Transparent {
		sx, sy = 2.5, 2.5
	}
	el := ui.Row(c).
		PaddingX(9).
		PaddingY(2.5).
		AlignItems(ui.Center).
		Shrink(0).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawSlantBox(p, r, 5, bg, ui.Transparent, 0, shadowCol, sx, sy)
		})
	if tilt != 0 {
		el.Rotate(tilt)
	}
	return el.Children(func() {
		ui.Text(c, label).FontSize(10.5).Bold().LetterSpacing(0.6).TextColor(fg).NoWrap()
	})
}

func dohnaBadgeColors(pal dohnaPalette, b Badge) (bg, fg ui.Color) {
	switch b {
	case BadgeError:
		return dohnaCoral, dohnaPureWhite
	case BadgePending:
		return dohnaYellow, dohnaInk
	case BadgeRunning:
		return dohnaCyan, dohnaInk
	case BadgeQueued:
		return dohnaMagenta, dohnaPureWhite
	case BadgeManual:
		return pal.InputBg, pal.Muted
	default:
		return pal.Surface, pal.Text
	}
}

// dohnaStarIcon draws a sharp 5-point Cyber-Pop star for the status ticker.
func dohnaStarIcon(c *ui.Context, size float32, color ui.Color) ui.Element {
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

// dohnaStatusDot draws a glowing neon indicator dot with subtle pulse when online.
func dohnaStatusDot(c *ui.Context, color ui.Color, pulse bool) ui.Element {
	return ui.Box(c).Size(13, 13).Shrink(0).Draw(func(p *ui.Painter, r ui.Rect) {
		cx, cy := r.X+r.W/2, r.Y+r.H/2
		if pulse {
			const period = 1600
			ms := float64(p.Now().UnixMilli() % period)
			t := float32(ms / period)
			p.After(50 * time.Millisecond)
			ringR := 3.5 + t*3
			ringRect := ui.Rect{X: cx - ringR, Y: cy - ringR, W: ringR * 2, H: ringR * 2}
			p.Stroke(ringRect, color.Alpha(1-t), ringR, 1.5)
		}
		const d float32 = 7.5
		dotRect := ui.Rect{X: cx - d/2, Y: cy - d/2, W: d, H: d}
		p.Fill(dotRect, color, d/2)
	})
}

// dohnaSlantMeter renders a slanted arcade progress bar (magenta->yellow or cyan->lime).
func dohnaSlantMeter(c *ui.Context, ratio float32, width, height float32, accentA, accentB ui.Color) ui.Element {
	pal := dohnaPal(c)
	clamped := max(float32(0), min(float32(1), ratio))
	return ui.Box(c).Size(width, height).Shrink(0).Draw(func(p *ui.Painter, r ui.Rect) {
		slant := float32(4)
		track := slantPath(r, slant)
		p.FillPath(&track, pal.InputBg)
		p.StrokePath(&track, 1, pal.BorderStrong)
		if clamped > 0 {
			fillW := max(slant+3, r.W*clamped)
			fillW = min(r.W, fillW)
			fr := ui.Rect{X: r.X, Y: r.Y, W: fillW, H: r.H}
			fp := slantPath(fr, min(slant, fillW*0.4))
			col := accentA
			if clamped > 0.75 {
				col = accentB
			}
			p.FillPath(&fp, col)
		}
	})
}

// dohnaPageHero builds a magazine-poster page header with tilted sticker, bold title,
// ghost watermark word, and an optional right-side action group.
func dohnaPageHero(c *ui.Context, sticker, title, ghost string, actions func()) {
	pal := dohnaPal(c)
	ui.Row(c).
		FillWidth().
		Padding(0, 0, 14, 0).
		BorderWidth(0, 0, 1, 0).
		BorderColor(pal.Border).
		AlignItems(ui.End).
		Gap(14).
		Wrap().
		Shrink(0).
		Children(func() {
			ui.Column(c).Gap(6).Shrink(0).Children(func() {
				dohnaStickerShadow(c, sticker, dohnaYellow, dohnaInk, dohnaMagenta, -1.8)
				ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Text(c, title).FontSize(26).Bold().LetterSpacing(-0.3).TextColor(pal.Text)
					ui.Text(c, "//").FontSize(24).Bold().TextColor(dohnaMagenta)
				})
			})
			ui.Spacer(c)
			if ghost != "" {
				ui.Text(c, ghost).FontSize(42).Bold().LetterSpacing(2).TextColor(pal.GhostText).NoWrap()
			}
			if actions != nil {
				ui.Row(c).Gap(10).AlignItems(ui.Center).Wrap().Children(actions)
			}
		})
}

// dohnaSectionHeader renders a slanted numbered badge + bold title + Dohna neon connector line.
func dohnaSectionHeader(c *ui.Context, num, title string, cyanVariant bool) {
	pal := dohnaPal(c)
	badgeBg, badgeFg, shadowCol := dohnaMagenta, dohnaPureWhite, dohnaYellow
	lineAccent := dohnaMagenta
	if cyanVariant {
		badgeBg, badgeFg, shadowCol = dohnaCyan, dohnaInk, dohnaMagenta
		lineAccent = dohnaCyan
	}
	ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
		dohnaStickerShadow(c, num, badgeBg, badgeFg, shadowCol, 0)
		ui.Text(c, title).FontSize(17).Bold().LetterSpacing(0.2).TextColor(pal.Text).NoWrap()
		ui.Box(c).Grow(1).Height(8).Draw(func(p *ui.Painter, r ui.Rect) {
			cy := r.Y + r.H/2
			p.Line(r.X, cy, r.X+r.W, cy, 1.5, pal.Border)
			accentW := min(float32(96), r.W*0.45)
			if accentW > 0 {
				p.Line(r.X, cy, r.X+accentW, cy, 2, lineAccent)
			}
			if r.W > 24 {
				tick := slantPath(ui.Rect{X: r.X, Y: cy - 2.5, W: 20, H: 5}, 3)
				p.FillPath(&tick, dohnaYellow)
			}
		})
	})
}

// dohnaCheckbox builds a clean Cyber-Pop checkbox with animated neon tick.
func dohnaCheckbox(c *ui.Context, checked *bool, label string) ui.Element {
	pal := dohnaPal(c)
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
		boxFill := pal.InputBg
		borderCol := pal.BorderStrong
		if *checked {
			boxFill = dohnaYellow
			borderCol = dohnaYellow
		}
		ui.Box(c).
			Size(19, 19).
			Shrink(0).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawSlantBox(p, r, 3, boxFill, borderCol, 1.5, dohnaMagenta, 2*prog, 2*prog)
				if prog <= 0.02 {
					return
				}
				var path ui.Path
				x0, y0 := r.X+4.5, r.Y+9.8
				x1, y1 := r.X+8.2, r.Y+13.8
				x2, y2 := r.X+15.0, r.Y+5.2
				if prog < 0.45 {
					k := prog / 0.45
					path.MoveTo(x0, y0).LineTo(x0+(x1-x0)*k, y0+(y1-y0)*k)
				} else {
					k := min(float32(1), (prog-0.45)/0.55)
					path.MoveTo(x0, y0).LineTo(x1, y1).LineTo(x1+(x2-x1)*k, y1+(y2-y1)*k)
				}
				p.StrokePath(&path, 2.3, dohnaInk)
			})
		if label != "" {
			ui.Text(c, label).FontSize(13.5).Bold().TextColor(pal.Text)
		}
	})
	return cb
}

// dohnaChevron draws a clean disclosure arrow rotated by deg degrees.
func dohnaChevron(c *ui.Context, deg float32) ui.Element {
	pal := dohnaPal(c)
	return ui.Box(c).Size(14, 14).Shrink(0).Rotate(deg).Draw(func(p *ui.Painter, r ui.Rect) {
		var path ui.Path
		path.MoveTo(r.X+4.5, r.Y+3).LineTo(r.X+10, r.Y+7).LineTo(r.X+4.5, r.Y+11)
		p.StrokePath(&path, 2, pal.Text)
	})
}

// dohnaCodePill renders an acid-yellow code/location badge (high legibility on dark & light).
func dohnaCodePill(c *ui.Context, text string) ui.Element {
	pal := dohnaPal(c)
	bg := dohnaYellow.Alpha(0.16)
	fg := dohnaYellow
	bCol := dohnaYellow.Alpha(0.45)
	if !pal.Dark {
		bg = ui.Hex("#FFF59D")
		fg = dohnaInk
		bCol = dohnaInk.Alpha(0.5)
	}
	return ui.Box(c).
		PaddingX(7).
		PaddingY(2).
		Radius(2).
		Background(bg).
		Border(1, bCol).
		Shrink(0).
		Children(func() {
			ui.Text(c, text).FontSize(11).Bold().TextColor(fg).NoWrap()
		})
}

// dohnaSwitch builds a slanted arcade toggle switch with neon lime active track.
func dohnaSwitch(c *ui.Context, on *bool, label string) ui.Element {
	pal := dohnaPal(c)
	sw := ui.SwitchBase(c, on).
		Gap(12).
		AlignItems(ui.Center).
		Cursor(ui.CursorPointer)
	target := float32(0)
	if *on {
		target = 1
	}
	pos := sw.AnimateTo("sw", target, ui.Snappy)
	sw.Children(func() {
		trackBg := pal.InputBg
		borderCol := pal.BorderStrong
		thumbCol := dohnaPureWhite
		if *on {
			trackBg = dohnaLime
			borderCol = dohnaLime
			thumbCol = dohnaInk
		}
		ui.Box(c).
			Size(48, 24).
			Shrink(0).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawSlantBox(p, r, 5, trackBg, borderCol, 1.5, pal.Shadow, 2.5*pos, 2.5*pos)
				thumbW := float32(16)
				thumbH := float32(16)
				travel := r.W - thumbW - 10
				tx := r.X + 5 + travel*pos
				ty := r.Y + (r.H-thumbH)/2
				tp := slantPath(ui.Rect{X: tx, Y: ty, W: thumbW, H: thumbH}, 3)
				p.FillPath(&tp, thumbCol)
			})
		if label != "" {
			ui.Text(c, label).FontSize(13.5).Bold().TextColor(pal.Text)
		}
	})
	return sw
}

// dohnaField renders a clean chamfered text input without heavy outer boxes.
func dohnaField(c *ui.Context, label string, value *string, placeholder string) ui.Element {
	pal := dohnaPal(c)
	var input ui.Element
	ui.Column(c).Grow(1).MinWidth(130).Gap(5).Children(func() {
		if label != "" {
			ui.Text(c, label).FontSize(11.5).Bold().LetterSpacing(0.3).TextColor(pal.Muted)
		}
		ui.Row(c).
			FillWidth().
			PaddingX(11).
			PaddingY(7).
			AlignItems(ui.Center).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawChamferSurface(p, r, 8, pal.InputBg, pal.BorderStrong, dohnaCyan, accentLeft, 3, false, false, ui.Transparent)
			}).
			Children(func() {
				input = ui.TextInputBase(c, value).
					Grow(1).
					Placeholder(placeholder).
					FontSize(13).
					TextColor(pal.Text)
			})
	})
	return input
}

// dohnaDialField renders a big-number arcade metric input tile with optional -/+ steppers.
func dohnaDialField(c *ui.Context, label string, value *string, placeholder string, onStep func(delta int)) bool {
	pal := dohnaPal(c)
	changed := false
	ui.Column(c).
		Grow(1).
		MinWidth(145).
		Padding(12, 14, 12, 14).
		Gap(6).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 10, pal.Surface, pal.Border, pal.BorderStrong, accentTop, 2, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Text(c, label).FontSize(11.5).Bold().LetterSpacing(0.3).TextColor(pal.Muted).NoWrap()
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
				in := ui.TextInputBase(c, value).
					Grow(1).
					Placeholder(placeholder).
					FontSize(20).
					Bold().
					TextColor(pal.Text)
				if in.Changed() {
					changed = true
				}
				if onStep != nil {
					ui.Row(c).Gap(4).Shrink(0).Children(func() {
						if dohnaButtonStyled(c, "-", variantSecondary, 7, 2, 12).Clicked() {
							onStep(-1)
							changed = true
						}
						if dohnaButtonStyled(c, "+", variantSecondary, 7, 2, 12).Clicked() {
							onStep(1)
							changed = true
						}
					})
				}
			})
		})
	return changed
}

// dohnaSegmented renders slanted Dohna skill-bar pills (active = magenta + yellow shadow).
func dohnaSegmented(c *ui.Context, selected *int, labels []string, matchKey string) ui.Element {
	pal := dohnaPal(c)
	tabs := ui.TabsBase(c, selected, len(labels))
	return tabs.List.
		Gap(6).
		Wrap().
		Children(func() {
			for i, lbl := range labels {
				active := *selected == i
				tab := tabs.Tab(i).
					PaddingX(13).
					PaddingY(6).
					Center().
					Cursor(ui.CursorPointer)
				hovered := tab.Hovered()
				bg := pal.InputBg
				fg := pal.Muted
				bCol := pal.Border
				shadowCol := ui.Transparent
				var sx, sy float32
				if active {
					bg = dohnaMagenta
					fg = dohnaPureWhite
					bCol = dohnaMagenta
					shadowCol = dohnaYellow
					sx, sy = 3, 3
					tab.Transition(ui.ElementTransition{
						Match:     matchKey,
						Colors:    true,
						Animation: &ui.Snappy,
					})
				} else if hovered {
					bg = pal.SurfaceHover
					fg = pal.Text
					bCol = pal.BorderStrong
				}
				tab.Draw(func(p *ui.Painter, r ui.Rect) {
					drawSlantBox(p, r, 5, bg, bCol, 1, shadowCol, sx, sy)
				}).Children(func() {
					ui.Text(c, lbl).FontSize(12).Bold().TextColor(fg).NoWrap()
				})
			}
		})
}

// dohnaKPICard renders a high-impact chamfered telemetry metric tile.
func dohnaKPICard(c *ui.Context, title, value, sub string, accent ui.Color, onClick func()) ui.Element {
	pal := dohnaPal(c)
	var card ui.Element
	if onClick != nil {
		card = ui.ButtonBase(c).
			Grow(1).
			MinWidth(180).
			Padding(14, 16, 14, 16).
			Cursor(ui.CursorPointer)
		var dx, dy float32
		if card.Hovered() {
			dx, dy = -1, -1
		}
		card.AnimatePose(ui.Pose{X: dx, Y: dy}, ui.Snappy)
	} else {
		card = ui.Column(c).
			Grow(1).
			MinWidth(180).
			Padding(14, 16, 14, 16)
	}

	card.Draw(func(p *ui.Painter, r ui.Rect) {
		drawChamferSurface(p, r, 12, pal.Surface, pal.Border, accent, accentTop, 3, false, false, ui.Transparent)
	}).Children(func() {
		ui.Column(c).FillWidth().Gap(5).Children(func() {
			ui.Text(c, title).FontSize(11.5).Bold().LetterSpacing(0.4).TextColor(pal.Muted).NoWrap()
			ui.Text(c, value).
				FontSize(26).
				Bold().
				TextColor(pal.Text).
				ContentTransition(ui.ContentTransition{Numeric: true})
			if sub != "" {
				ui.Text(c, sub).FontSize(11).Bold().TextColor(pal.Dim).MaxLines(1).Ellipsis("...")
			}
		})
	})

	if onClick != nil && card.Clicked() {
		onClick()
	}
	return card
}

type dohnaSegment struct {
	Label string
	Value float64
	Color ui.Color
}

// dohnaStackedBar renders a slanted proportional token composition bar.
func dohnaStackedBar(c *ui.Context, segments []dohnaSegment) ui.Element {
	pal := dohnaPal(c)
	total := 0.0
	for _, s := range segments {
		if s.Value > 0 {
			total += s.Value
		}
	}
	return ui.Box(c).
		FillWidth().
		Height(16).
		Draw(func(p *ui.Painter, r ui.Rect) {
			slant := float32(6)
			bgPath := slantPath(r, slant)
			p.FillPath(&bgPath, pal.InputBg)
			p.StrokePath(&bgPath, 1, pal.BorderStrong)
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
				if w <= 1 {
					continue
				}
				segP := slantPath(ui.Rect{X: x, Y: r.Y, W: w, H: r.H}, min(slant, w*0.35))
				p.FillPath(&segP, s.Color)
				x += w
			}
		})
}

type dohnaBarItem struct {
	Key     string
	Label   string
	Value   float64
	Tooltip string
	Color   ui.Color
}

// dohnaBarChart renders a Cyber-Pop vertical bar chart with spring-animated heights.
func dohnaBarChart(c *ui.Context, items []dohnaBarItem, maxVal float64, height float32) ui.Element {
	pal := dohnaPal(c)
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
		Gap(6).
		AlignItems(ui.End).
		Clip().
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 10, pal.CanvasDim, pal.Border, dohnaMagenta, accentLeft, 2, false, false, ui.Transparent)
		}).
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
						Background(it.Color)
					ui.Text(c, it.Label).FontSize(10).Bold().TextColor(pal.Dim).MaxLines(1).Ellipsis("")
				})
			}
		})
}
