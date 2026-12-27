package tray

import "github.com/egoist/mygo/ui"

// Sidebar glyphs inherit the native control's text and selection colors.
func navigationIcon(path string) *ui.SVG {
	return ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round">` + path + `</svg>`))
}

var (
	historyIcon   = navigationIcon(`<path d="M3 5v5h5M3.7 9a9 9 0 1 1 .2 6M12 7v5l3 2"/>`)
	assistantIcon = navigationIcon(`<path d="M21 15a2 2 0 0 1-2 2H7l-4 4V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2z"/>`)
	pullIcon      = navigationIcon(`<circle cx="5" cy="5" r="2.5"/><circle cx="5" cy="19" r="2.5"/><circle cx="19" cy="19" r="2.5"/><path d="M5 7.5v9M19 16.5V10a5 5 0 0 0-5-5h-3m3-3-3 3 3 3"/>`)
	repoIcon      = navigationIcon(`<path d="M4 18V5a2 2 0 0 1 2-2h14v18H6a2 2 0 0 1 0-4h14M9 3v8l3-2 3 2V3"/>`)
	usageIcon     = navigationIcon(`<path d="M3 4v16h18M7 15v-4m5 4V5m5 10V8"/>`)
	settingsIcon  = navigationIcon(`<path d="M3 6h3m5 0h10M3 12h11m5 0h2M3 18h5m5 0h8"/><circle cx="8.5" cy="6" r="2.4"/><circle cx="16.5" cy="12" r="2.4"/><circle cx="10.5" cy="18" r="2.4"/>`)
)

func (a *App) MenuStatus() (string, string) {
	a.mu.Lock()
	s, lang := a.summary, a.lang
	a.mu.Unlock()
	key := "service.online"
	if !s.online {
		key = "service.offline"
	} else if s.paused {
		key = "service.paused"
	}
	if !s.online || s.queueUnknown {
		return tr(lang, key), tr(lang, "tray.inboxUnknown")
	}
	return tr(lang, key), trf(lang, "tray.inbox", s.attention)
}

func (a *App) OpenInbox() {
	a.post(func() {
		a.setup.hidden = true
		a.setup.force = false
		a.navigate(PagePRs)
		a.prs.filter, a.prs.filterChosen, a.prs.query = prFilterAttention, true, ""
		a.prs.scrollToSelected = true
		a.prs.manual = manualForm{}
		a.prs.dialog = reviewDialog{}
	})
}

func init() {
	register(map[string]msg{
		"tray.inbox":        {"需处理 %d", "Needs attention %d", "要対応 %d 件"},
		"tray.inboxUnknown": {"需处理（数量未知）", "Needs attention (count unknown)", "要対応（件数不明）"},
	})
}
