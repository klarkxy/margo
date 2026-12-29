package tray

import (
	"github.com/ELY-Open-Source/CrychicUI/display"
	"github.com/ELY-Open-Source/CrychicUI/feedback"
	"github.com/ELY-Open-Source/CrychicUI/sound"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func init() {
	// Desktop workbench stays silent by default.
	sound.SetEnabled(false)
}

// palette holds every color the window uses. Views take colors only from
// here (through s.Palette, col* adaptive tokens, or pal), never from literals.
type palette struct {
	Bg, Surface, SurfaceHover, Sidebar s.Color
	Border, Divider                    s.Color
	Text, Muted, Faint                 s.Color
	Accent, AccentHover, AccentText    s.Color
	AccentSoft, AccentInk              s.Color
	Success, Warning, Danger, Info     s.Color
	DangerFill                         s.Color
	SuccessSoft, WarningSoft           s.Color
	DangerSoft, InfoSoft, NeutralSoft  s.Color
}

var (
	lightPalette = palette{
		Bg:           s.Hex("#ffffff"),
		Surface:      s.Hex("#f7f8fc"),
		SurfaceHover: s.Hex("#eef0f7"),
		Sidebar:      s.Hex("#f5f6fa"),
		Border:       s.Hex("#d6dbe6"),
		Divider:      s.Hex("#e4e7ef"),
		Text:         s.Hex("#192338"),
		Muted:        s.Hex("#536079"),
		Faint:        s.Hex("#66718a"),
		Accent:       s.Hex("#584bce"),
		AccentHover:  s.Hex("#493cbd"),
		AccentText:   s.Hex("#ffffff"),
		AccentSoft:   s.Hex("#eae9fd"),
		AccentInk:    s.Hex("#4736ba"),
		Success:      s.Hex("#116842"),
		Warning:      s.Hex("#8a5104"),
		Danger:       s.Hex("#af2639"),
		DangerFill:   s.Hex("#af2639"),
		Info:         s.Hex("#2357a7"),
		SuccessSoft:  s.Hex("#e5f4ea"),
		WarningSoft:  s.Hex("#fbf0dc"),
		DangerSoft:   s.Hex("#fbe7e7"),
		InfoSoft:     s.Hex("#e6effb"),
		NeutralSoft:  s.Hex("#eeeef2"),
	}
	darkPalette = palette{
		Bg:           s.Hex("#171921"),
		Surface:      s.Hex("#222632"),
		SurfaceHover: s.Hex("#2a3040"),
		Sidebar:      s.Hex("#1c1f29"),
		Border:       s.Hex("#3e4456"),
		Divider:      s.Hex("#303545"),
		Text:         s.Hex("#edf0f8"),
		Muted:        s.Hex("#b1bacf"),
		Faint:        s.Hex("#97a3bb"),
		Accent:       s.Hex("#6758d1"),
		AccentHover:  s.Hex("#6654d0"),
		AccentText:   s.Hex("#ffffff"),
		AccentSoft:   s.Hex("#302e51"),
		AccentInk:    s.Hex("#c1baff"),
		Success:      s.Hex("#4cc27e"),
		Warning:      s.Hex("#e0a23a"),
		Danger:       s.Hex("#ff9299"),
		DangerFill:   s.Hex("#be2f43"),
		Info:         s.Hex("#8cbcff"),
		SuccessSoft:  s.Hex("#1d3326"),
		WarningSoft:  s.Hex("#3a2f1a"),
		DangerSoft:   s.Hex("#3d2224"),
		InfoSoft:     s.Hex("#1d2b40"),
		NeutralSoft:  s.Hex("#2a2a31"),
	}
)

// Adaptive tokens for semantic colors outside ui.Theme.
var (
	colDrawerShade = s.LightDark(lightPalette.Text.Alpha(0.23), darkPalette.Bg.Alpha(0.58))
	colSidebar     = s.LightDark(lightPalette.Sidebar, darkPalette.Sidebar)
	colDivider     = s.LightDark(lightPalette.Divider, darkPalette.Divider)
	colFaint       = s.LightDark(lightPalette.Faint, darkPalette.Faint)
	colAccentSoft  = s.LightDark(lightPalette.AccentSoft, darkPalette.AccentSoft)
	colAccentInk   = s.LightDark(lightPalette.AccentInk, darkPalette.AccentInk)
	colDangerInk   = s.LightDark(lightPalette.Danger, darkPalette.Danger)
	colInfo        = s.LightDark(lightPalette.Info, darkPalette.Info)
	colSuccessSoft = s.LightDark(lightPalette.SuccessSoft, darkPalette.SuccessSoft)
	colWarningSoft = s.LightDark(lightPalette.WarningSoft, darkPalette.WarningSoft)
	colDangerSoft  = s.LightDark(lightPalette.DangerSoft, darkPalette.DangerSoft)
	colInfoSoft    = s.LightDark(lightPalette.InfoSoft, darkPalette.InfoSoft)
	colNeutralSoft = s.LightDark(lightPalette.NeutralSoft, darkPalette.NeutralSoft)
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

// pal returns the palette for the current theme. Only call inside a binding,
// effect, or Draw callback (or use s.Palette / col* directly in styles).
func pal() *palette {
	if ui.Current().Theme().Dark {
		return &darkPalette
	}
	return &lightPalette
}

// buildTheme maps margo's semantic palette onto MyGo's Theme so all CrychicUI
// and mygo/ui widgets inherit margo's exact light and dark palettes.
func buildTheme(dark bool, prefs ui.Preferences) *ui.Theme {
	var t ui.Theme
	p := &lightPalette
	if dark {
		t = *ui.DarkTheme()
		p = &darkPalette
	} else {
		t = *ui.LightTheme()
	}
	t = *t.WithPreferences(prefs)
	t = *t.WithAccent(p.Accent)
	t.Background = p.Bg
	t.Surface = p.Surface
	t.SurfaceHover = p.SurfaceHover
	t.SurfacePressed = p.AccentSoft
	t.AccentHover = p.AccentHover
	t.AccentText = p.AccentText
	t.Border = p.Border
	t.Text = p.Text
	t.TextMuted = p.Muted
	t.Danger = p.DangerFill
	t.Warning = p.Warning
	t.Success = p.Success
	t.InactiveAccent = p.Accent
	t.Radius = radius
	t.Spacing = 4
	t.FontSize = fsBody
	return &t
}

type themeState struct {
	mode  int
	prefs ui.Preferences
}

// applyTheme binds the window theme to the user's preference and desktop
// accessibility settings. Called once during View mount.
func (a *App) applyTheme() {
	c := ui.Current()
	ui.Watch(func() themeState {
		a.watch()
		return themeState{mode: a.theme, prefs: c.Preferences()}
	}, func(st, _ themeState) {
		switch st.mode {
		case 1:
			c.SetTheme(buildTheme(false, st.prefs))
		case 2:
			c.SetTheme(buildTheme(true, st.prefs))
		default:
			c.SetThemes(buildTheme(false, st.prefs), buildTheme(true, st.prefs))
		}
	})
}

// tone is a semantic color pair for chips, dots, badges, and alerts.
type tone int

const (
	toneNeutral tone = iota
	toneInfo
	toneSuccess
	toneWarning
	toneDanger
	toneAccent
)

// toneColors returns theme-adaptive foreground and soft background tokens.
func toneColors(t tone) (fg, bg s.Color) {
	switch t {
	case toneInfo:
		return colInfo, colInfoSoft
	case toneSuccess:
		return s.Palette.Success, colSuccessSoft
	case toneWarning:
		return s.Palette.Warning, colWarningSoft
	case toneDanger:
		return colDangerInk, colDangerSoft
	case toneAccent:
		return colAccentInk, colAccentSoft
	default:
		return s.Palette.TextMuted, colNeutralSoft
	}
}

func toneFeedback(t tone) feedback.Tone {
	switch t {
	case toneSuccess:
		return feedback.ToneSuccess
	case toneWarning:
		return feedback.ToneWarning
	case toneDanger:
		return feedback.ToneDanger
	default:
		return feedback.ToneInfo
	}
}

func toneBadge(t tone) display.BadgeVariant {
	switch t {
	case toneAccent, toneInfo:
		return display.BadgeAccent
	case toneSuccess:
		return display.BadgeSuccess
	case toneWarning:
		return display.BadgeWarning
	case toneDanger:
		return display.BadgeDanger
	default:
		return display.BadgeNeutral
	}
}

func (p *palette) tone(t tone) (fg, bg s.Color) {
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
		return p.AccentInk, p.AccentSoft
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
