package tray

import (
	"fmt"
	"net/url"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

type postReceipt struct {
	id, head, identity string
	result             runner.PostResult
	err                error
}

func (a *App) postedLabel(d *store.DraftSummary) string {
	if d.PostedPartial {
		return a.T("delivery.partialLabel")
	}
	return a.T("pr.posted")
}

func reviewLink(target, ref string) bool {
	u, err := url.Parse(target)
	return err == nil && u.User == nil && u.Scheme == "https" && u.Host == "github.com" && strings.EqualFold(strings.Split(target, "#")[0], ref)
}

func (r postReceipt) matches(it PRItem, login string) bool {
	if r.id == "" || r.identity != login {
		return false
	}
	if d := it.Draft; d != nil {
		return r.id == d.ID && strings.EqualFold(r.head, d.HeadSHA)
	}
	if r.head == "" || !strings.EqualFold(r.head, it.View.Head) {
		return false
	}
	if last := it.View.Last; last != nil && strings.EqualFold(last.Head, r.head) && last.DraftID != "" {
		return last.DraftID == r.id
	}
	return true
}

func (a *App) showReceipt(it PRItem) {
	r, ok := a.prs.receipts[it.Key]
	var id int64
	var link string
	if it.Draft != nil {
		id, link = it.Draft.PostedReviewID, it.Draft.PostedHTMLURL
		if it.Draft.PublishError != "" {
			ui.Text(firstLine(it.Draft.PublishError)).Style(fillW, s.TextColor(colDangerInk))
		}
		for _, w := range it.Draft.PublishWarnings {
			muted(firstLine(w)).Style(fillW)
		}
	}
	if ok && r.matches(it, a.identity()) {
		if r.result.ReviewID != 0 {
			id, link = r.result.ReviewID, r.result.HTMLURL
		}
		if r.err != nil {
			ui.Text(firstLine(errText(r.err))).Style(fillW, s.TextColor(colDangerInk))
		}
		for _, w := range r.result.Warnings {
			ui.Text(firstLine(w)).Style(fillW, s.TextColor(s.Palette.Warning))
		}
	}
	if id == 0 {
		return
	}
	title := a.T("pr.receipt")
	if it.Draft != nil && it.Draft.PostedPartial {
		title = a.T("delivery.partialLabel")
	}
	label := fmt.Sprintf("%s #%d", title, id)
	if d := it.Draft; d != nil && d.HeadSHA != "" {
		label += " · " + shortHead(d.HeadSHA)
	}
	if a.OpenURL != nil && reviewLink(link, it.URL) {
		target := link
		actionButton(label, func() {
			a.toastErr(a.OpenURL(target))
		})
	} else {
		muted(label).Selectable()
	}
}

func init() {
	register(map[string]msg{
		"pr.receipt": {"发布回执", "Published review", "公開記録"},
	})
}
