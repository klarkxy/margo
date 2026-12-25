package tray

import "github.com/egoist/mygo/ui"

// palette holds every color the window uses. Views take colors only from
// here (through pal), never from literals.
type palette struct {
	Bg, Surface, SurfaceHover, Sidebar ui.Color
	Border, Divider                    ui.Color
	Text, Muted, Faint                 ui.Color
	Accent, AccentHover, AccentText    ui.Color
	AccentSoft                         ui.Color
	Success, Warning, Danger, Info     ui.Color
	SuccessSoft, WarningSoft           ui.Color
	DangerSoft, InfoSoft, NeutralSoft  ui.Color
}

var (
	lightPalette = palette{
		Bg:           ui.Hex("#ffffff"),
		Surface:      ui.Hex("#f6f6f8"),
		SurfaceHover: ui.Hex("#ececf1"),
		Sidebar:      ui.Hex("#f4f4f6"),
		Border:       ui.Hex("#dcdce3"),
		Divider:      ui.Hex("#e8e8ee"),
		Text:         ui.Hex("#1d1d22"),
		Muted:        ui.Hex("#62626e"),
		Faint:        ui.Hex("#9a9aa6"),
		Accent:       ui.Hex("#6d5ae6"),
		AccentHover:  ui.Hex("#5e4bd6"),
		AccentText:   ui.Hex("#ffffff"),
		AccentSoft:   ui.Hex("#eeebfd"),
		Success:      ui.Hex("#1f8a4c"),
		Warning:      ui.Hex("#b26b00"),
		Danger:       ui.Hex("#c93434"),
		Info:         ui.Hex("#2f6fd0"),
		SuccessSoft:  ui.Hex("#e5f4ea"),
		WarningSoft:  ui.Hex("#fbf0dc"),
		DangerSoft:   ui.Hex("#fbe7e7"),
		InfoSoft:     ui.Hex("#e6effb"),
		NeutralSoft:  ui.Hex("#eeeef2"),
	}
	darkPalette = palette{
		Bg:           ui.Hex("#18181c"),
		Surface:      ui.Hex("#222228"),
		SurfaceHover: ui.Hex("#2b2b33"),
		Sidebar:      ui.Hex("#1e1e23"),
		Border:       ui.Hex("#34343d"),
		Divider:      ui.Hex("#2a2a31"),
		Text:         ui.Hex("#ececf1"),
		Muted:        ui.Hex("#a3a3b0"),
		Faint:        ui.Hex("#6f6f7c"),
		Accent:       ui.Hex("#8b7cf6"),
		AccentHover:  ui.Hex("#9a8df8"),
		AccentText:   ui.Hex("#ffffff"),
		AccentSoft:   ui.Hex("#2c2847"),
		Success:      ui.Hex("#4cc27e"),
		Warning:      ui.Hex("#e0a23a"),
		Danger:       ui.Hex("#ef6b6b"),
		Info:         ui.Hex("#6aa3f0"),
		SuccessSoft:  ui.Hex("#1d3326"),
		WarningSoft:  ui.Hex("#3a2f1a"),
		DangerSoft:   ui.Hex("#3d2224"),
		InfoSoft:     ui.Hex("#1d2b40"),
		NeutralSoft:  ui.Hex("#2a2a31"),
	}
)

// Type scale and spacing, in DIPs.
const (
	fsSmall   = 12
	fsBody    = 13
	fsSection = 15
	fsTitle   = 18
	fsBig     = 24

	sp1 = 4
	sp2 = 8
	sp3 = 12
	sp4 = 16
	sp5 = 24

	radius = 6
)

// pal returns the palette of the theme the view is built with.
func pal(c *ui.Context) *palette {
	if c.Theme().Dark {
		return &darkPalette
	}
	return &lightPalette
}

// applyTheme sets the window theme from the user's preference. UI thread.
func (a *App) applyTheme(c *ui.Context) {
	dark := c.Theme().Dark // the system appearance: the theme resets every frame
	switch a.theme {
	case 1:
		dark = false
	case 2:
		dark = true
	}
	var t ui.Theme
	p := &lightPalette
	if dark {
		t = *ui.DarkTheme()
		p = &darkPalette
	} else {
		t = *ui.LightTheme()
	}
	t = *t.WithPreferences(c.Preferences())
	t = *t.WithAccent(p.Accent)
	t.Background = p.Bg
	t.Surface = p.Surface
	t.SurfaceHover = p.SurfaceHover
	t.Border = p.Border
	t.Text = p.Text
	t.TextMuted = p.Muted
	t.Danger = p.Danger
	t.Warning = p.Warning
	t.Success = p.Success
	t.InactiveAccent = p.Accent
	t.Radius = radius
	t.Spacing = 4
	t.FontSize = fsBody
	c.SetTheme(&t)
}

// tone is a semantic color pair for chips and dots.
type tone int

const (
	toneNeutral tone = iota
	toneInfo
	toneSuccess
	toneWarning
	toneDanger
	toneAccent
)

func (p *palette) tone(t tone) (fg, bg ui.Color) {
	switch t {
	case toneInfo:
		return p.Info, p.InfoSoft
	case toneSuccess:
		return p.Success, p.SuccessSoft
	case toneWarning:
		return p.Warning, p.WarningSoft
	case toneDanger:
		return p.Danger, p.DangerSoft
	case toneAccent:
		return p.Accent, p.AccentSoft
	default:
		return p.Muted, p.NeutralSoft
	}
}

func kindTone(k prKind) tone {
	switch k {
	case kindRunning:
		return toneInfo
	case kindDraft:
		return toneAccent
	case kindDone:
		return toneSuccess
	case kindFailed:
		return toneDanger
	case kindCI, kindQueued:
		return toneWarning
	default:
		return toneNeutral
	}
}

func kindKey(k prKind) string {
	switch k {
	case kindQueued:
		return "kind.queued"
	case kindCI:
		return "kind.ci"
	case kindRunning:
		return "kind.running"
	case kindDraft:
		return "kind.draft"
	case kindDone:
		return "kind.done"
	case kindFailed:
		return "kind.failed"
	case kindClosed:
		return "kind.closed"
	default:
		return "kind.skipped"
	}
}

func attnKey(r attnReason) string {
	switch r {
	case attnFailed:
		return "attn.failed"
	case attnPublishErr:
		return "attn.publishErr"
	case attnDraft:
		return "attn.draft"
	case attnReconcile:
		return "attn.reconcile"
	}
	return ""
}
