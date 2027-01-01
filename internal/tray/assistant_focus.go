package tray

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/assistant"
	"github.com/klarkxy/margo/internal/store"
)

func (a *App) resetAssistantFocus() {
	a.stopAssistantStream()
	as := &a.assistant
	as.focus, as.suggestionFocus = assistant.Focus{}, assistant.Focus{}
	as.suggestion = ""
	as.snap = assistant.Snapshot{}
	as.loaded = false
	as.expandedTools = nil
	as.streamErr = ""
	as.retryAfter = time.Time{}
	as.stickToBottom = true
}

func (as *assistantPage) replyAheadOf(ack assistant.Snapshot) bool {
	if len(ack.Messages) == 0 || len(ack.Messages) != len(as.snap.Messages) {
		return false
	}
	latest := as.snap.Messages[len(as.snap.Messages)-1]
	request := ack.Messages[len(ack.Messages)-1]
	return latest.ID == request.ID && (len(latest.Blocks) > len(request.Blocks) || ack.Running && !as.snap.Running)
}

func (a *App) currentFocus() assistant.Focus {
	switch Page(a.page) {
	case PageRules:
		switch a.rulesTab {
		case rulesTrial:
			return assistant.Focus{Area: "rules", Section: "trial"}
		case rulesAuthors:
			return assistant.Focus{Area: "rules", Section: "authors"}
		}
		return assistant.Focus{Area: "rules"}
	case PageRepos:
		f := assistant.Focus{Area: "repositories"}
		if name := a.repos.selected; store.ValidRepoName(name) {
			f.Repo = name
		} else if store.ValidOwner(name) {
			f.Section = name
		}
		return f
	case PageHistory:
		h := &a.prs.history
		for _, at := range h.attempts {
			if h.selected != "" && at.ID == h.selected {
				return assistant.Focus{Area: "history", PR: at.PR, Attempt: at.ID, Head: at.Head}
			}
		}
		return assistant.Focus{Area: "history"}
	case PageUsage:
		return assistant.Focus{Area: "usage", Window: metricWindows[clampFilter(a.usage.rangeIdx, len(metricWindows))]}
	case PageSettings:
		if strings.TrimSpace(a.settings.search) != "" {
			return assistant.Focus{Area: "settings"}
		}
		groups := a.sections()
		return assistant.Focus{Area: "settings", Section: groups[clampFilter(a.settings.section, len(groups))].id}
	case PagePRs:
		if it, ok := a.selectedPR(); ok {
			return reviewFocus(it)
		}
		return assistant.Focus{Area: "inbox"}
	}
	return assistant.Focus{}
}

func reviewFocus(it PRItem) assistant.Focus {
	f := assistant.Focus{Area: "review", PR: it.Key, Head: it.View.Head}
	if it.Draft != nil {
		f.DraftID = it.Draft.ID
	}
	if at := it.View.Running; at != nil {
		f.Attempt = at.ID
	} else if at := it.failureAttempt(); it.Attention == attnFailed && at != nil {
		f.Attempt = at.ID
	} else if it.View.Last != nil {
		f.Attempt = it.View.Last.ID
	}
	return f
}

func (a *App) focusLabel(f assistant.Focus) string {
	switch {
	case f.PR != "":
		label := f.PR
		if f.Finding != "" {
			label += "  ·  " + a.T("guide.finding")
		} else if f.Head != "" {
			label += "  ·  " + shortHead(f.Head)
		}
		return label
	case f.Repo != "":
		return f.Repo
	case f.Area == "usage":
		labels := []string{"usage.today", "usage.24h", "usage.7d", "usage.30d", "pr.all"}
		for i, k := range metricWindows {
			if f.Window == k {
				return a.T("nav.usage") + "  ·  " + a.T(labels[i])
			}
		}
		return a.T("nav.usage")
	case f.Area == "settings":
		if f.Section == "" || f.Section == "overview" {
			return a.T("scope.global")
		}
		key := "set." + f.Section
		for _, g := range a.sections() {
			if g.id == f.Section && g.title != "" {
				key = g.title
				break
			}
		}
		if _, ok := catalog[key]; ok {
			return a.T("scope.global") + "  ·  " + a.T(key)
		}
		return a.T("scope.global")
	case f.Area == "repositories":
		if f.Section != "" {
			return a.T("nav.repos") + "  ·  " + f.Section
		}
		return a.T("nav.repos")
	case f.Area == "rules":
		switch f.Section {
		case "trial":
			return a.T("nav.rules") + "  ·  " + a.T("rule.test")
		case "authors":
			return a.T("nav.rules") + "  ·  " + a.T("rule.people")
		}
		return a.T("nav.rules")
	case f.Area == "history":
		return a.T("nav.history")
	case f.Area == "setup":
		return a.T("setup.welcome")
	}
	return a.T("nav.prs")
}

// Capture the source before navigation clears its selection. An unsent draft
// owns its context, even when the user has deliberately removed that context.
func (a *App) captureAssistantFocus(setup bool) {
	as := &a.assistant
	if as.input != "" || (!setup && Page(a.page) == PageAssistant) {
		return
	}
	if setup {
		as.focus = assistant.Focus{Area: "setup"}
	} else {
		as.focus = a.currentFocus()
	}
}

func (a *App) focusBar() {
	as := &a.assistant
	ui.DynamicOn(func() assistant.Focus { a.watch(); return as.focus }, func(f assistant.Focus) {
		if f.Area == "" {
			return
		}
		ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp2)).Children(func() {
			dot(toneAccent)
			label := a.focusLabel(f)
			ui.Text(label).Tooltip(label).Style(grow1, s.SingleLine(true), s.FontWeight(s.Semibold), s.TextColor(colAccentInk))
			plainIcon(a.T("guide.clearFocus"), "x", func() { as.focus = assistant.Focus{}; a.bump() }).Tooltip(a.T("guide.clearFocus"))
		})
	})
}

func (a *App) focusWelcome() {
	as := &a.assistant
	ui.Show(func() bool { a.watch(); return a.snap.ProvidersLoaded && !a.modelReady() && as.snap.Model == "" }, func() {
		banner(toneWarning, a.T("asst.needModel"), a.T("asst.openModels"), func() { a.jumpSettings("models") })
	})
	ui.DynamicOn(func() assistant.Focus { a.watch(); return as.focus }, func(f assistant.Focus) {
		var prompts []string
		switch f.Area {
		case "usage":
			prompts = []string{"guide.cost", "guide.reduce"}
		case "inbox":
			prompts = []string{"asst.prompt3", "asst.prompt2", "asst.prompt1"}
		case "review", "history":
			prompts = []string{"guide.explain", "guide.effect", "guide.only"}
		case "setup":
			prompts = []string{"guide.setup", "guide.watchMine", "guide.noPost"}
		case "repositories", "rules":
			prompts = []string{"guide.repo", "guide.noPost"}
		default:
			prompts = []string{"guide.explainSettings", "guide.reduce"}
		}
		ui.Column().Style(fillW, s.Gap(sp2), s.Padding(sp3, 0)).Children(func() {
			label := "guide.ask"
			if f.Area == "setup" {
				label = "guide.setupTitle"
			}
			ui.Text(a.T(label)).Style(fillW, s.FontWeight(s.Semibold), s.FontSize(fsSection))
			for _, k := range prompts {
				text := a.T(k)
				ghostButton(text, func() {
					prompt := text
					if k == "guide.setup" {
						prompt = a.T("overview.plan")
					}
					a.suggestAssistant(prompt)
				}).Key(k).Style(s.AlignSelf(s.Start))
			}
		})
	})
}

func (a *App) assistantProposal() {
	as := &a.assistant
	ui.DynamicOn(func() string {
		a.watch()
		if p := as.snap.Proposal; p != nil {
			return p.ID
		}
		return ""
	}, func(id string) {
		p := as.snap.Proposal
		if id == "" || p == nil || id != p.ID {
			return
		}
		ui.Column().Style(fillW, s.Padding(sp3, 0, 0, 0), s.Gap(sp2), s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider)).Children(func() {
			ui.Text(a.Tf("guide.proposed", len(p.Changes))).Style(fillW, s.FontWeight(s.Semibold))
			a.showChanges(p.Changes)
			ui.Show(func() bool { a.watch(); return p.Revision != a.cfg.revision || a.cfg.remoteRev != "" }, func() {
				ui.Text(a.T("guide.changed")).Style(fillW, s.TextColor(colDangerInk))
			})
			ui.Row().Style(fillW, s.Gap(sp2), s.Wrap(true)).Children(func() {
				primaryButton(a.T("guide.take"), func() { a.resolveAssistant(id, true) }).Disabled(func() bool {
					a.watch()
					return !a.canAdoptProposal(p)
				})
				actionButton(a.T("guide.reject"), func() { a.resolveAssistant(id, false) }).Disabled(func() bool {
					a.watch()
					return a.isBusy("assistant.proposal") || !a.snap.Online
				})
			})
		})
	})
}

func (a *App) canAdoptProposal(p *assistant.Proposal) bool {
	return p != nil && p.Revision == a.cfg.revision && a.configReady() && a.snap.Status.AssistantDrafts &&
		!a.isBusy("assistant.proposal") && !a.isBusy("config.preview") && a.cfg.confirm == nil &&
		!a.repos.rule.edit && !a.repos.rule.person && !a.repos.discovery && !a.repos.adding && !a.models.provider.edit && !a.models.poolOpen && !a.models.individualOpen
}

func (a *App) resolveAssistant(id string, accept bool) {
	as := &a.assistant
	p := as.snap.Proposal
	if p == nil || p.ID != id || accept && !a.canAdoptProposal(p) || !a.snap.Online || a.isBusy("assistant.proposal") {
		return
	}
	req := assistant.ProposalDecision{ID: id, Accept: accept}
	if accept {
		draft := cloneConfig(a.cfg.work)
		req.Draft, req.Revision = &draft, a.cfg.revision
	}
	var out assistant.ProposalResult
	a.query("assistant.proposal", func(ctx context.Context) error {
		var err error
		out, err = a.client.ResolveAssistantProposal(ctx, req)
		return err
	}, func(err error) {
		if err != nil {
			var e *api.Error
			if errors.As(err, &e) && (e.Status == http.StatusConflict || e.Status == http.StatusNotFound) {
				if e.Status == http.StatusNotFound && as.snap.Proposal != nil && as.snap.Proposal.ID == id {
					as.snap.Proposal = nil
				}
				as.streamErr = a.T("guide.changed")
			} else {
				a.toastErr(err)
			}
			return
		}
		if as.snap.Proposal != nil && as.snap.Proposal.ID == id {
			as.snap.Proposal = nil
		}
		as.streamErr = ""
		if !accept {
			return
		}
		if out.Config == nil || !a.canAdoptProposal(p) || !reflect.DeepEqual(*req.Draft, cloneConfig(a.cfg.work)) {
			as.streamErr = a.T("guide.changed")
			return
		}
		a.repos.rule.result = nil
		a.repos.rule.showPreview = false
		a.changeSetting(func() { a.cfg.work = cloneConfig(*out.Config) })
	})
}

func (a *App) showChanges(changes []assistant.FieldChange) {
	var rows []assistant.FieldChange
	for _, ch := range changes {
		rows = append(rows, a.changeDisplay(ch)...)
	}
	for i, ch := range rows {
		ui.Column().Key(i).Style(fillW, s.Gap(sp1)).Children(func() {
			ui.Text(a.settingName(ch.Field)).Style(fillW, s.FontSize(fsSmall), s.TextColor(s.Palette.TextMuted)).Selectable()
			value := func(v string) string { return a.settingValue(store.EffectiveSetting{Key: ch.Field, Value: v}) }
			ui.Text(value(ch.Before)+"  →  "+value(ch.After)).Style(fillW, s.FontSize(fsBody)).Selectable()
		})
	}
}

func (a *App) queueSuggestion(q assistant.QueueSuggestion) {
	switch q.Action {
	case "pause_watch", "resume_watch":
		label := "service.pause"
		if q.Action == "resume_watch" {
			label = "service.resume"
		}
		actionButton(a.T(label), func() {
			if !a.canAct() || a.snap.Status.Paused != (q.Action == "resume_watch") {
				return
			}
			if q.Action == "pause_watch" {
				a.do("service.pause", a.Pause, a.toastErr)
			} else {
				a.do("service.pause", a.Resume, a.toastErr)
			}
		}).Disabled(func() bool {
			a.watch()
			return !a.canAct() || a.isBusy("service.pause") || a.snap.Status.Paused != (q.Action == "resume_watch")
		})
	case "refresh_watch":
		actionButton(a.T("repo.scan"), a.scanRepositories).Disabled(func() bool { a.watch(); return !a.canAct() || a.isBusy("scan") })
	case "batch_retry_failed":
		actionButton(a.T("guide.failures"), func() {
			a.navigate(PagePRs)
			a.prs.query = ""
			if q.Repo != "" {
				a.prs.query = q.Repo + "#"
			}
			a.prs.filter, a.prs.filterChosen, a.prs.scope = prFilterAttention, true, queueFailed
			a.bump()
		})
	default:
		repo, num, ok := pastedPR(q.PR)
		if !ok {
			return
		}
		label := "guide.openPR"
		if q.Action == "request_review" || q.Action == "retry_review" {
			label = "guide.options"
		}
		actionButton(a.Tf(label, prRef(repo, num)), func() {
			a.openPR(repo, num)
			if q.Action == "request_review" {
				a.prs.manual = manualForm{open: true, repo: repo, number: strconv.Itoa(num), params: q.Params}
			} else if q.Action == "retry_review" {
				if it, found := a.selectedPR(); found && it.Attention == attnFailed {
					a.reviewAgain(it)
					if a.prs.manual.open {
						p := &a.prs.manual.params
						p.Model = fallback(q.Params.Model, p.Model)
						p.Effort = fallback(q.Params.Effort, p.Effort)
						p.Intensity = fallback(q.Params.Intensity, p.Intensity)
						p.Plan = fallback(q.Params.Plan, p.Plan)
						p.Timeout = fallback(q.Params.Timeout, p.Timeout)
						p.Full, p.Fresh = p.Full || q.Params.Full, q.Params.Fresh
					}
				}
			}
			a.bump()
		})
	}
}

func (a *App) draftRequest(text string) assistant.ComposeRequest {
	as := &a.assistant
	req := assistant.ComposeRequest{Text: text, Model: as.snap.Model}
	if as.focus.Area != "" {
		focus := as.focus
		req.Focus = &focus
	}
	if a.cfg.loaded {
		req.Revision = a.cfg.revision
		if a.cfg.dirty() {
			draft := cloneConfig(a.cfg.work)
			req.Draft = &draft
		}
	}
	return req
}
