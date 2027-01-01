package tray

import "github.com/ELY-Open-Source/CrychicUI/icon"

var (
	historyIcon   = icon.Must("history")
	assistantIcon = icon.Must("message-square")
	pullIcon      = icon.Must("git-pull-request")
	repoIcon      = icon.Must("book-marked")
	rulesIcon     = icon.Must("list-checks")
	usageIcon     = icon.Must("bar-chart-2")
	settingsIcon  = icon.Must("sliders-horizontal")
)

func (a *App) MenuStatus() (string, string) {
	a.mu.Lock()
	s, lang, starting := a.summary, a.lang, a.starting
	a.mu.Unlock()
	key := "service.online"
	if !s.online && starting {
		key = "service.starting"
	} else if s.reconnecting {
		key = "service.reconnecting"
	} else if !s.online {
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
