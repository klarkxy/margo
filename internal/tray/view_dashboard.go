package tray

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func formatTokens(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fK", float64(n)/1_000)
	default:
		return fmt.Sprint(n)
	}
}

func formatDurationSec(sec float64) string {
	if sec <= 0 {
		return "--"
	}
	if sec < 60 {
		return fmt.Sprintf("%.1fs", sec)
	}
	mins := int(sec) / 60
	rem := int(sec) % 60
	return fmt.Sprintf("%dm%02ds", mins, rem)
}

func formatPercent(ratio float64) string {
	return fmt.Sprintf("%.1f%%", ratio*100)
}

func orDefault(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

func shortModelName(model string) string {
	m := strings.TrimSpace(model)
	if m == "" {
		return "auto"
	}
	if idx := strings.LastIndex(m, "/"); idx >= 0 && idx+1 < len(m) {
		return m[idx+1:]
	}
	return m
}

func (m *Model) queuePRCard(c *ui.Context, view engine.PRView, canInspect, selected bool) {
	m.queuePRCardWithDrafts(c, view, canInspect, selected, nil, nil)
}

func (m *Model) queuePRCardWithDrafts(c *ui.Context, view engine.PRView, canInspect, selected bool, draftByID map[string]store.DraftSummary, draftByPR map[string][]store.DraftSummary) {
	pal := pal(c)
	key := view.Key.String()
	state := queueState(view)
	var meta string
	if state == "done" {
		meta = m.queuePRDoneMeta(view, draftByID, draftByPR, time.Now())
	} else {
		meta = m.runNext(view)
		if view.Current != nil && (state == "verify" || state == "filtered" || state == "candidate") {
			if why := m.runReason(view.Current.Reason); why != "" {
				meta = why + " · " + meta
			}
		}
	}
	var open func()
	if latest := queueLatest(view); latest != nil {
		open = func() { m.openJob(*latest) }
	} else if canInspect {
		open = func() { m.openReview(view.Key.FullName(), view.Key.Number) }
	}
	var rest func()
	if view.Title != "" || meta != "" {
		rest = func() {
			if view.Title != "" {
				ui.Text(c, view.Title).FontSize(layoutBodySize).Bold().TextColor(pal.Text).MaxLines(1).Ellipsis("...")
			}
			if meta != "" {
				ui.Text(c, meta).FontSize(layoutMetaSize).TextColor(pal.TextDim).MaxLines(2).Ellipsis("...").Tooltip(meta)
			}
		}
	}
	var actions func()
	if state != "unknown" && prCanCancel(view) {
		actions = func() {
			if uiButtonSmall(c, m.Text("cancel"), btnQuiet).Shrink(0).Clicked() {
				m.Run(func(ctx context.Context) error { return m.Cancel(ctx, view.Key.FullName(), view.Key.Number) })
			}
		}
	} else if latest := queueLatest(view); state == "failed" && latest != nil && canRetryAttempt(*latest, view) {
		actions = func() { m.queueRetryButtons(c, view.Key.FullName(), view.Key.Number, latest.ID) }
	}
	uiListRow(c, "qpr:"+key+":"+view.Head, rowState{
		Selected: selected,
		Busy:     state == "running",
		Failed:   state == "failed" || state == "publish",
	}, open, func() {
		ui.Row(c).FillWidth().Gap(layoutRowGap).AlignItems(ui.Center).Children(func() {
			uiBadge(c, m.runStateLabel(state), queueTone(state))
			ui.Text(c, key).FontSize(layoutMetaSize).Bold().TextColor(pal.Accent).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
		})
	}, rest, actions)
}

func (m *Model) queueRetryButtons(c *ui.Context, repo string, number int, id string) {
	if uiButtonSmall(c, m.Text("jobRetryShort"), btnQuiet).Tooltip(m.Text("jobRetryOriginal")).Shrink(0).Clicked() {
		m.runRetry(repo, number, id)
	}
	if uiButtonSmall(c, m.Text("jobRerunShort"), btnQuiet).Tooltip(m.Text("jobRerunCurrent")).Shrink(0).Clicked() {
		m.Run(func(ctx context.Context) error { return m.Enqueue(ctx, repo, number, "") })
	}
}

func attemptDurationText(attempt engine.AttemptView, now time.Time) string {
	if attempt.StartedAt.IsZero() {
		return ""
	}
	if attempt.FinishedAt.After(attempt.StartedAt) {
		return formatDurationSec(attempt.FinishedAt.Sub(attempt.StartedAt).Seconds())
	}
	if attemptRunning(attempt) && !now.Before(attempt.StartedAt) {
		return formatDurationSec(now.Sub(attempt.StartedAt).Seconds())
	}
	return ""
}

func (m *Model) queueAttempt(c *ui.Context, attempt engine.AttemptView, title string, selected bool) {
	pal := pal(c)
	now := time.Now()
	repo, number := attemptPRParts(attempt)
	durText := attemptDurationText(attempt, now)
	ref := fmt.Sprintf("%s#%d", repo, number)
	metaParts := make([]string, 0, 3)
	if !attempt.StartedAt.IsZero() {
		metaParts = append(metaParts, attempt.StartedAt.Local().Format("01-02 15:04"))
	}
	if durText != "" {
		metaParts = append(metaParts, durText)
	}
	if attemptRunning(attempt) && attempt.Stage != "" {
		metaParts = append(metaParts, attempt.Stage)
	}
	meta := strings.Join(metaParts, " · ")

	// Each run row carries three lines: status and number, title, then either
	// the timing meta or a one-line failure summary.
	failure := ""
	if attemptError(attempt) {
		failure = firstLine(attempt.Error)
		if failure == "" {
			failure = m.runFailureLabel(attempt)
		}
	} else if publishFailed(attempt) {
		failure = m.Text("autoPostFailed")
		if attempt.Publish.Error != "" {
			failure += " · " + firstLine(attempt.Publish.Error)
		}
	}
	publicationOnly := failure == "" && meta == "" && attemptPublicationVisible(attempt)
	hasExtra := title != "" || failure != "" || meta != "" || publicationOnly
	var rest func()
	if hasExtra {
		rest = func() {
			if title != "" {
				ui.Text(c, title).FontSize(layoutBodySize).Bold().TextColor(pal.Text).MaxLines(1).Ellipsis("...")
			}
			switch {
			case failure != "":
				ui.Text(c, failure).FontSize(layoutMetaSize).Bold().TextColor(pal.Danger).MaxLines(1).Ellipsis("...")
			case meta != "":
				ui.Text(c, meta).FontSize(layoutMetaSize).TextColor(pal.TextDim).MaxLines(1).Ellipsis("...")
			case publicationOnly:
				m.attemptPublication(c, attempt)
			}
		}
	}
	uiListRow(c, "qattempt:"+attempt.ID, rowState{
		Selected: selected,
		Busy:     attemptRunning(attempt),
		Failed:   failure != "",
	}, func() { m.openJob(attempt) }, func() {
		ui.Row(c).FillWidth().Gap(layoutRowGap).AlignItems(ui.Center).Children(func() {
			uiBadge(c, attemptStatusText(m, attempt), attemptTone(attempt)).Tooltip(attempt.ID)
			if repo != "" {
				ui.Text(c, ref).FontSize(layoutMetaSize).Bold().TextColor(pal.Accent).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
			}
		})
	}, rest, nil)
}

func (m *Model) cfgField(c *ui.Context, key, label string, value *string, placeholder string, commit func()) ui.Element {
	if commit == nil {
		commit = func() {}
	}
	if m.cfgActiveFields == nil {
		m.cfgActiveFields = map[string]*cfgFieldEdit{}
	}
	var field ui.Element
	uiFormRow(c, label, func() {
		field = uiField(c, "", value, placeholder)
		if label != "" {
			// The visible label sits in the row, so the input carries the
			// same text as its accessible name: a screen reader and
			// AccessByRole can still tell several fields of one page apart.
			field = field.Label(label)
		}
		field = field.OnSubmit(func() {
			if entry := m.cfgActiveFields[key]; entry != nil {
				entry.start = *value
				entry.dirtyBefore = true
			}
			commit()
		})
	})
	m.focusConfigEditor(key, field)
	changed := field.Changed()
	focused := field.Focused()
	entry := m.cfgActiveFields[key]
	if focused {
		if entry == nil {
			entry = &cfgFieldEdit{key: key, start: *value, dirtyBefore: m.cfgDirty}
			m.cfgActiveFields[key] = entry
		}
		entry.value = value
		entry.commit = commit
		entry.seen = true
	}
	if changed {
		m.markConfigEdited()
		if entry != nil {
			entry.lastEditRev = m.cfgEditRev
		}
	}
	if !focused && entry != nil {
		delete(m.cfgActiveFields, key)
		m.finishCfgFieldEdit(entry, *value)
	}
	return field
}

func (m *Model) hasConfigSaveActions(dirty bool, savedMsg string) bool {
	return m.configSaveInFlight() || dirty || savedMsg != "" || m.canRepairConfigForm()
}

func (m *Model) hasConfigFieldError(key string) bool {
	var err *configFieldError
	return errors.As(m.configApplyError(), &err) && err.field == key
}

func (m *Model) configFieldError(c *ui.Context, key string) {
	colors := pal(c)
	var err *configFieldError
	if errors.As(m.configApplyError(), &err) && err.field == key {
		ui.Text(c, err.Error()).FontSize(12).TextColor(colors.Danger).MaxLines(3)
	}
}

func (m *Model) renderConfigSaveStatus(c *ui.Context, dirty bool, savedMsg string) {
	colors := pal(c)
	saving := m.configSaveInFlight()
	repair := m.canRepairConfigForm()
	err := m.configApplyError()
	switch {
	case saving:
		ui.Row(c).Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
			if m.WindowVisible() {
				ui.Spinner(c).Size(14, 14).TextColor(colors.Info)
			}
			uiBadge(c, m.Text("cfgApplying"), toneInfo)
		})
	case err != nil:
		conflict := watchConflict(err)
		var field *configFieldError
		var apiErr *api.Error
		validation := errors.As(err, &field) || errors.Is(err, store.ErrInvalidConfig) ||
			errors.As(err, &apiErr) && apiErr.Status == http.StatusBadRequest
		badge := m.Text("cfgStatePartial")
		if conflict {
			badge = m.Text("cfgStateConflict")
		} else if validation {
			badge = m.Text("cfgStateValidation")
		}
		ui.Column(c).Gap(4).Children(func() {
			ui.Row(c).Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
				uiBadge(c, badge, toneDanger)
				if conflict {
					if uiButtonSmall(c, m.Text("cfgReload"), btnSecondary).Disabled(saving).Clicked() {
						if action := m.requestConfigReload(); action != nil {
							m.Run(action)
						}
					}
				} else if field != nil && uiButtonSmall(c, m.Text("cfgLocate"), btnSecondary).Clicked() {
					m.jumpToConfigField(field.field)
				}
			})
			if conflict {
				ui.Text(c, m.Text("cfgApplyConflict")).FontSize(12).TextColor(colors.Danger).MaxLines(3).Ellipsis("...")
			} else {
				ui.Text(c, fmt.Sprintf(m.Text("cfgApplyFailed"), firstLine(err.Error()))).FontSize(12).TextColor(colors.Danger).MaxLines(3).Ellipsis("...")
			}
		})
	case repair:
		uiBadge(c, m.Text("cfgStateRepair"), toneWarning)
	case dirty:
		uiBadge(c, m.Text("cfgPendingChanges"), toneWarning)
	case savedMsg != "":
		uiBadge(c, savedMsg, toneSuccess)
	}
}

func (m *Model) renderConfigSaveActions(c *ui.Context, dirty, canSave bool, savedMsg string) {
	_ = savedMsg
	saving := m.configSaveInFlight()
	repair := m.canRepairConfigForm()
	if dirty {
		discardBtn := uiButton(c, m.Text("cfgDiscardReload"), btnSecondary)
		if discardBtn.Pressed() {
			m.cfgDiscardPressed = true
		}
		if discardBtn.Disabled(saving).Clicked() {
			if action := m.requestConfigReload(); action != nil {
				m.Run(action)
			}
		}
	}
	if repair || dirty {
		label := m.Text("cfgApplyChanges")
		if repair {
			label = m.Text("cfgSaveRepair")
		}
		if uiButton(c, label, btnPrimary).Disabled(!canSave || saving).Clicked() {
			m.saveForm()
		}
	}
}

func (m *Model) renderConfigLoadState(c *ui.Context, freshness panelFreshness, path string, ready bool) {
	warning := m.panelWarning("navConfig", freshness)
	if ready && freshness.err != nil && freshness.lastSuccess.IsZero() {
		warning = fmt.Sprintf(m.Text("cfgReadFailed"), firstLine(freshness.err.Error()))
	}
	pal := pal(c)
	ui.Column(c).
		FillWidth().
		Padding(28).
		Center().
		Gap(12).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			if warning != "" {
				ui.Text(c, warning).FontSize(13.5).Bold().TextColor(pal.Text).MaxLines(3).Ellipsis("...")
				if path != "" {
					ui.Text(c, m.Text("cfgPath")+": "+path).FontSize(12).TextColor(pal.TextMuted)
				}
			} else {
				if m.WindowVisible() {
					ui.Spinner(c).Size(20, 20).TextColor(pal.Info)
				}
				ui.Text(c, m.Text("cfgLoading")).FontSize(13.5).Bold().TextColor(pal.Text)
			}
			if !ready && uiButton(c, m.Text("cfgReload"), btnPrimary).Clicked() {
				if action := m.requestConfigReload(); action != nil {
					m.Run(action)
				}
			}
		})
}

func (m *Model) repoAccessText(status gh.RepoAccess) string {
	text := fmt.Sprintf(m.Text("repoAccessOperations"), m.Text("repoAccess_"+string(status.ReadPulls)), m.Text("repoAccess_"+string(status.WriteReview)))
	if status.Blocked {
		text += " · " + m.Text("repoAccessPaused")
	}
	return text
}

func repoAccessHeading(status gh.RepoAccess) string {
	heading := status.Repo
	if status.Reviewer != "" {
		heading += " · " + status.Reviewer
	}
	return heading
}

func noAccessOrPending(access gh.AccessState) bool {
	return access == gh.AccessNoAccess || access == gh.AccessPending
}

func repoAccessActionable(status gh.RepoAccess) bool {
	return status.Blocked || noAccessOrPending(status.ReadPulls) || noAccessOrPending(status.WriteReview)
}

func (m *Model) repoAccessPanel(c *ui.Context, statuses []gh.RepoAccess) {
	var actionable []gh.RepoAccess
	for _, status := range statuses {
		if repoAccessActionable(status) {
			actionable = append(actionable, status)
		}
	}
	if len(actionable) == 0 {
		return
	}
	pal := pal(c)
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		ui.Text(c, m.Text("repoAccessTitle")).Bold().TextColor(pal.Text)
		for _, status := range actionable {
			ui.Column(c).Key("repo-access:"+status.Repo).FillWidth().Padding(10, 12, 10, 12).Gap(4).Background(pal.Surface).Border(1, pal.Border).Radius(8).Children(func() {
				ui.Text(c, repoAccessHeading(status)).Bold().TextColor(pal.Text).Tooltip(status.CheckedAt.Local().Format(time.DateTime))
				ui.Text(c, m.repoAccessText(status)).TextColor(pal.Text)
				pending := status.WriteReview == gh.AccessPending || status.ReadPulls == gh.AccessPending || status.InviteURL != ""
				noAccess := status.WriteReview == gh.AccessNoAccess || status.ReadPulls == gh.AccessNoAccess
				ui.Row(c).Gap(10).Wrap().AlignItems(ui.Center).Children(func() {
					if status.Reviewer != "" && noAccess && !pending {
						m.copyReviewerButton(c, status.Reviewer)
					}
					ui.Link(c, m.Text("repoAccessSettings"), status.SettingsURL)
					if status.InviteURL != "" {
						ui.Link(c, m.Text("repoAccessInvite"), status.InviteURL)
					}
					if pending || noAccess {
						m.acceptInviteButton(c, status.Repo, status.Reviewer, pending)
					}
				})
				m.repoInviteFeedback(c, pal, status.Repo)
			})
		}
	})
}

// Legacy local-path notices collapse into one counted entry. Expanding it
// keeps each field name, the original explanation and a repair action.
func (m *Model) renderConfigNotices(c *ui.Context, pal palette, notices []store.ConfigNotice) {
	var legacy []store.ConfigNotice
	for _, notice := range notices {
		switch notice.Code {
		case store.NoticeLegacyPathOnlyRepo, store.NoticeRoutePathPattern:
			legacy = append(legacy, notice)
		case store.NoticeInvalidRepoPattern:
			ui.Text(c, fmt.Sprintf(m.Text("noticeInvalidRepoPattern"), notice.Field, notice.Value)).TextColor(pal.TextMuted).FontSize(12)
		case store.NoticeLegacyInheritExcluded:
			ui.Column(c).FillWidth().Gap(4).Children(func() {
				ui.Text(c, fmt.Sprintf(m.Text("noticeLegacyInheritExcluded"), notice.Value)).FontSize(12).TextColor(pal.Warning)
				ui.Row(c).Children(func() {
					if uiButtonSmall(c, m.Text("pickerLocate"), btnSecondary).Clicked() {
						m.openRepoList(notice.Value)
					}
				})
			})
		}
	}
	if len(legacy) == 0 {
		return
	}
	open := m.legacyNoticesOpen
	ui.Row(c).FillWidth().Children(func() {
		if uiDisclosure(c, fmt.Sprintf(m.Text("legacyNoticesFold"), len(legacy)), open).Clicked() {
			m.legacyNoticesOpen = !open
		}
	})
	if !open {
		return
	}
	ui.Column(c).FillWidth().Gap(6).Padding(2, 0, 4, 8).Children(func() {
		for _, notice := range legacy {
			ui.Column(c).FillWidth().Gap(2).Children(func() {
				ui.Text(c, notice.Field).FontSize(12).Bold().TextColor(pal.TextMuted)
				switch notice.Code {
				case store.NoticeLegacyPathOnlyRepo:
					ui.Text(c, fmt.Sprintf(m.Text("noticeLegacyPathOnlyRepo"), notice.Field, notice.Value)).FontSize(12).TextColor(pal.Warning)
					ui.Row(c).Children(func() {
						if uiButtonSmall(c, m.Text("noticeRepairAdd"), btnSecondary).Clicked() {
							m.openRepoList("")
							m.manualRepoOpen = true
						}
					})
				case store.NoticeRoutePathPattern:
					ui.Text(c, fmt.Sprintf(m.Text("noticeRoutePathPattern"), notice.Field, notice.Value)).FontSize(12).TextColor(pal.TextMuted)
					ui.Row(c).Children(func() {
						if uiButtonSmall(c, m.Text("noticeRepairRoutes"), btnSecondary).Clicked() {
							m.repoTab = reposRoutes
						}
					})
				}
			})
		}
	})
}

func (m *Model) repoTarget(name string, d discoveryRead, legacy []repoRow) (found, visible bool) {
	key := store.RepoKey(name)
	if missingWatchRoute(d.err) {
		found = slices.ContainsFunc(legacy, func(r repoRow) bool { return store.RepoKey(r.Name) == key })
		return found, found && strings.Contains(key, store.RepoKey(m.repoQuery))
	}
	for _, r := range d.inventory.Repos {
		if store.RepoKey(r.Name) == key {
			return true, len(selectInventory([]api.WatchRepo{r}, m.inventoryFilter, m.repoQuery).rows) > 0
		}
	}
	for _, r := range repoRows(m.cfgForm, nil) {
		if store.RepoKey(r.Name) == key {
			return true, stagedMatches(r, m.inventoryFilter) && strings.Contains(key, store.RepoKey(m.repoQuery))
		}
	}
	return false, false
}

func (m *Model) resumeRepoList(c *ui.Context, pal palette, d discoveryRead, legacy []repoRow) {
	if m.repoMissing != "" {
		if found, _ := m.repoTarget(m.repoMissing, d, legacy); found {
			m.repoMissing = ""
		}
	}
	back := m.repoResume
	if back == nil {
		return
	}
	if m.repoQuery != back.query || m.inventoryFilter != back.filter {
		m.repoResume = nil
		return
	}
	found, visible := m.repoTarget(back.name, d, legacy)
	if !missingWatchRoute(d.err) && (d.err != nil || !found && (d.inventory.State != "complete" || d.updating)) {
		return
	}
	if found && !visible && strings.HasPrefix(m.focusConfigKey, "repos") {
		m.openRepoList(back.name)
		return
	}
	m.SetExpanded("inventory:"+store.RepoKey(back.name), visible)
	if found && !visible {
		ui.Row(c).FillWidth().Wrap().Padding(6, 12, 6, 12).Gap(6).Children(func() {
			ui.Text(c, fmt.Sprintf(m.Text("repoFilteredTarget"), back.name)).FontSize(12).TextColor(pal.TextMuted)
			if uiButtonSmall(c, m.Text("repoShowTarget"), btnSecondary).Clicked() {
				m.openRepoList(back.name)
			}
		})
		return
	}
	m.repoResume = nil
	m.repoDetailScroll.Y = back.scrollY
	if !found {
		m.repoMissing = back.name
		m.repoScroll.Y = 0
		m.clearRepoQuery()
		m.inventoryFilter = inventoryAll
	}
}

func reposWithoutAccount(rows []api.WatchRepo) []api.WatchRepo {
	out := make([]api.WatchRepo, len(rows))
	for i, r := range rows {
		switch r.ScopeReason {
		case "invitation_only", "retained_blocked":
			r.ScopeReason = "pending_discovery"
		}
		sources := slices.DeleteFunc(slices.Clone(r.Sources), func(src string) bool { return src == "invitation" || src == "blocked" })
		out[i] = api.WatchRepo{Name: r.Name, WatchMode: r.WatchMode, InScope: r.InScope, Sources: sources, Flags: r.Flags, ScopeReason: r.ScopeReason, Scan: "pending_discovery"}
	}
	return out
}

func (m *Model) reposPage(c *ui.Context) {
	pal := pal(c)
	status, _, pulls, _, _, _ := m.Snapshot()
	ready, savedKey := m.syncConfigFormUI()
	freshness, path := m.configLoadState()
	canSave := ready && (freshness.err == nil || m.canRepairConfigForm())
	savedMsg := ""
	if savedKey != "" {
		savedMsg = m.Text("cfgApplied")
	}

	discovery := m.discoverySnapshot()
	discovery.inventory.Paused = discovery.inventory.Paused || status.Paused
	snap, _ := m.ConfigAndMetrics()
	var legacy []repoRow
	if missingWatchRoute(discovery.err) && (m.repoTab == reposList || m.repoReturn != nil) {
		legacy = m.previewRows(legacyRepoRows(snap.Config, status.WatchedRepos, pulls))
	}
	if back := m.repoReturn; back != nil {
		if m.repoTab != reposList {
			ui.Row(c).FillWidth().Padding(6, 12, 0, 12).Gap(8).AlignItems(ui.Center).Children(func() {
				if uiButtonSmall(c, m.Text("repoBackToList"), btnSecondary).Clicked() {
					m.repoTab = reposList
				}
				ui.Text(c, back.name).MinWidth(0).MaxLines(1).Ellipsis("...").FontSize(12).TextColor(pal.TextMuted)
			})
		}
		if m.repoTab == reposList {
			m.repoReturn, m.repoResume = nil, back
			m.routePreviewState = back.preview
			m.repoQuery, m.repoShortcutQuery, m.inventoryFilter = back.query, back.shortcut, back.filter
		}
	}
	if m.repoTab == reposList && ready {
		m.resumeRepoList(c, pal, discovery, legacy)
	} else if m.repoTab != reposList {
		m.repoMissing = ""
	}
	showConfigState := func() {
		notices := m.ConfigNotices()
		activeRevision := snap.ActiveRevision != "" && (snap.ActiveRevision != snap.Revision || len(snap.Issues) > 0)
		if activeRevision || len(snap.Issues) > 0 || len(notices) > 0 {
			ui.Column(c).FillWidth().Gap(4).Children(func() {
				if activeRevision {
					ui.Text(c, fmt.Sprintf(m.Text("repoActiveRevision"), snap.ActiveRevision)).TextColor(pal.TextMuted).FontSize(12)
				}
				for _, issue := range snap.Issues {
					ui.Text(c, issue.Field+": "+issue.Message).TextColor(pal.Danger).FontSize(12)
				}
				m.renderConfigNotices(c, pal, notices)
			})
		}

		if !ready || freshness.err != nil {
			m.renderConfigLoadState(c, freshness, path, ready)
		}
	}
	content := func(split bool) {
		ui.Column(c).Key("page:repos").Padding(24, 24, 24, 24).Gap(10).Transition(uiPanelTransition).Children(func() {
			if m.repoMissing != "" {
				ui.Text(c, fmt.Sprintf(m.Text("repoReturnMissing"), m.repoMissing)).FontSize(13).TextColor(pal.Warning)
			}
			showConfigState()
			if m.repoTab == reposList && missingWatchRoute(discovery.err) {
				ui.Text(c, m.discoveryState(discovery)).FontSize(12).TextColor(pal.TextMuted)
				if !split {
					m.repoAccessPanel(c, status.RepoAccess)
				}
			}
			if !ready {
				return
			}

			if m.repoShortcutQuery && m.repoTab != reposList {
				m.clearRepoQuery()
			}
			ui.Column(c).Key("repos:body").FillWidth().Gap(16).IgnoreInput(!canSave).AccessDisabled(!canSave).Children(func() {
				switch m.repoTab {
				case reposRoutes:
					m.configRepoExceptions(c, pal)
				default:
					m.renderPostAddRepoPrompt(c, pal, discovery)
					m.autoDiscoveryCard(c, pal, discovery)
					if missingWatchRoute(discovery.err) {
						m.repositoryList(c, pal, legacy)
					} else {
						m.inventoryList(c, pal, discovery, status.RepoAccess, split)
					}
				}
			})
		})
	}
	if m.repoTab == reposList && ready {
		login := discovery.inventory.Login
		fallback := missingWatchRoute(discovery.err)
		auth, loaded, _, busy, legacyAuth, _, loadErr := m.gitHubAuthSnapshot()
		// A transport failure leaves the previous identity response intact.
		configuredLogin := !fallback && login != "" && strings.EqualFold(snap.ActiveGitHubUser, login)
		hasIdentity := loaded && !legacyAuth && (configuredLogin || loadErr == "" || auth.VerifiedLogin != "" || auth.IdentityError != "" || auth.RestartRequired)
		if fallback {
			login = snap.ActiveGitHubUser
			if login == "" && !legacyAuth {
				if !loaded || loadErr != "" || auth.IdentityError != "" {
					m.refreshRepoIdentity("")
				} else {
					login = auth.VerifiedLogin
				}
			}
		}
		mismatch := hasIdentity && !strings.EqualFold(auth.VerifiedLogin, login)
		if hasIdentity && login != "" && !busy && (auth.IdentityError != "" || mismatch && (auth.VerifiedLogin != "" || configuredLogin)) {
			m.refreshRepoIdentity(login)
		}
		if busy || snap.RestartRequired || freshness.err != nil || status.Health != nil && status.Health.PollSummary != nil && status.Health.PollSummary.FailureKind == "identity" || snap.ActiveGitHubUser != "" && !strings.EqualFold(snap.ActiveGitHubUser, login) || hasIdentity && (auth.IdentityError != "" || auth.RestartRequired || mismatch) {
			login = ""
		}
		discovery.inventory.Login = login
		if login == "" {
			status.RepoAccess = nil
			discovery.inventory.Summary.Blocked = 0
			discovery.inventory.Repos = reposWithoutAccount(discovery.inventory.Repos)
		} else {
			var filtered []gh.RepoAccess
			for _, a := range status.RepoAccess {
				if strings.EqualFold(a.Reviewer, login) || (!fallback && a.Reviewer == "") {
					filtered = append(filtered, a)
				}
			}
			status.RepoAccess = filtered
		}
		m.repoPanes(c, pal, discovery, legacy, status.RepoAccess, canSave, content, showConfigState)
	} else {
		ui.Scroll(c).Key(fmt.Sprintf("repos:%d", m.repoTab)).Fill().Grow(1).MinHeight(0).Background(pal.Canvas).Children(func() { content(false) })
	}
	m.configActionBarSlot(c, ready, m.cfgDirty, canSave, savedMsg)
}

func (m *Model) repoWatchScope(c *ui.Context, pal palette, discovery discoveryRead) {
	ui.Column(c).
		FillWidth().
		Padding(14, 16, 14, 16).
		Gap(12).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			ui.Text(c, m.Text("repoScopeGlobal")).FillWidth().FontSize(14).Bold().TextColor(pal.Accent)
			ui.Column(c).FillWidth().Gap(6).Children(func() {
				ui.Text(c, m.Text("cfgWho")).FillWidth().FontSize(14).Bold().TextColor(pal.Text)
				account := m.Text("repoScopePending")
				if discovery.err != nil {
					account = m.Text("serviceUnknownVersion") + " · " + m.discoveryState(discovery)
				} else if login := strings.TrimSpace(discovery.inventory.Login); login != "" {
					account = "@" + login
				}
				ui.Text(c, fmt.Sprintf(m.Text("cfgGitHubActive"), account)).FillWidth().FontSize(12).TextColor(pal.TextMuted)
				ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
					for i, key := range []string{"whoMine", "whoReq", "discoveryAllAuthors"} {
						active := m.cfgForm.WatchWhoIdx == i
						if uiButtonChoice(c, m.Text(key), active).Clicked() && !active {
							m.cfgForm.WatchWhoIdx = i
							m.stageConfigEdit()
						}
					}
				})
				m.whoRoleNote(c, pal)
			})
			ui.Box(c).FillWidth().Height(1).Background(pal.Border)
			ui.Column(c).FillWidth().Gap(7).Children(func() {
				ui.Text(c, m.Text("cfgAuthors")).FillWidth().FontSize(14).Bold().TextColor(pal.Text)
				m.roleMode(c, pal)
				ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
					for _, role := range allDisplayRoles(m.cfgForm.WatchAuthors) {
						active := hasCSVRole(m.cfgForm.WatchAuthors, role)
						if uiButtonChoice(c, m.roleLabel(role), active).Clicked() {
							m.customAuthorSelection = false
							m.cfgForm.ConfirmRoleRepair = false
							m.cfgForm.WatchAuthors = toggleCSVRole(m.cfgForm.WatchAuthors, role)
							if m.cfgForm.usesDefaultAuthors() {
								m.cfgForm.WatchAuthors = strings.Join(store.DefaultWatchAuthors(), ", ")
							}
							m.stageConfigEdit()
						}
					}
				})
			})
			ui.Box(c).FillWidth().Height(1).Background(pal.Border)
			// Effective scope summary.
			ui.Column(c).FillWidth().Gap(4).Children(func() {
				ui.Text(c, m.Text("repoScopeSummaryLabel")).FontSize(12).Bold().TextColor(pal.TextMuted)
				ui.Text(c, m.repoScopeSummary()).FillWidth().FontSize(12).TextColor(pal.TextMuted)
			})
		})
}

func (m *Model) configRepoExceptions(c *ui.Context, pal palette) {
	hasInvalidRole := false
	for _, issue := range store.ConfigIssues(m.cfgBase) {
		if issue.Code == "invalid_role" {
			hasInvalidRole = true
			break
		}
	}
	if hasInvalidRole {
		m.repoWatchScope(c, pal, m.discoverySnapshot())
	}
	if m.previewOpen {
		m.runPreviewPanel(c, pal)
	}
	m.configRoutesSection(c, pal)
	if len(m.cfgForm.People) > 0 {
		ui.Column(c).
			FillWidth().
			Padding(14, 16, 14, 16).
			Gap(10).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawPanel(p, r, pal.Surface, pal.Border)
			}).
			Children(func() {
				m.configPeopleSection(c, pal)
			})
	}
}

func (m *Model) whoRoleNote(c *ui.Context, pal palette) {
	keys := []string{"whoMineHint", "whoReqHint", "whoAllHint"}
	idx := max(0, min(m.cfgForm.WatchWhoIdx, len(keys)-1))
	ui.Text(c, m.Text(keys[idx])).FillWidth().FontSize(12).TextColor(pal.TextMuted)
}

func (m *Model) repositoryList(c *ui.Context, pal palette, rows []repoRow) {
	empty := len(rows) == 0 && m.repoQuery == ""
	filteredRows := rows
	if !empty {
		filteredRows = filterRepoRows(rows, m.repoQuery)
	}
	savedCount, watchedCount := 0, 0
	for _, row := range filteredRows {
		if row.Preview {
			continue
		}
		savedCount++
		if row.Watched {
			watchedCount++
		}
	}
	ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Text(c, m.Text("cfgReposSec")).FontSize(13.5).Bold().TextColor(pal.Text)
		ui.Text(c, fmt.Sprintf(m.Text("repoListCount"), savedCount, watchedCount)).FontSize(12).TextColor(pal.TextMuted)
		ui.Spacer(c)
		if uiButtonSmall(c, m.Text("manualAddToggle"), btnSecondary).Clicked() {
			m.manualRepoOpen = !m.manualRepoOpen
		}
	})
	m.addRepository(c, pal)
	if !empty {
		before := m.repoQuery
		m.searchBox(c, &m.repoQuery, "searchRepos")
		if before != m.repoQuery {
			m.repoShortcutQuery = false
			c.Invalidate()
		}
		rows = filterRepoRows(rows, m.repoQuery)
	}
	if empty {
		m.sidebarEmpty(c, m.Text("emptyRepos"))
		return
	}
	if len(rows) == 0 {
		m.sidebarEmpty(c, m.Text("noMatches"))
		if m.repoQuery != "" && uiButtonSmall(c, m.Text("clearFilters"), btnSecondary).Clicked() {
			m.clearRepoQuery()
		}
		return
	}
	m.repoListRows(c, pal, rows)
}

func (m *Model) repoWatchSelector(c *ui.Context, pal palette, index *int, key string) {
	ui.Text(c, m.Text("repoWatchMode")).FontSize(12).Bold().TextColor(pal.TextMuted).NoWrap()
	labels := make([]string, len(repoWatchModes))
	for i, mode := range repoWatchModes {
		labels[i] = m.modeLabel(mode)
	}
	uiSegmentedCompact(c, index, labels, key)
}

func (m *Model) showRepoWatchImpact(c *ui.Context, pal palette, name, mode, reason string) {
	ui.Text(c, m.Text("discoveryAfter")+": "+m.repoWatchImpact(name, mode, reason)).FontSize(12).TextColor(pal.Accent)
}

func (m *Model) repoEditor(c *ui.Context, pal palette, row repoRow) func() {
	ids := store.RepoIndices(store.Config{Repos: m.cfgForm.Repos}, row.Name)
	if len(ids) > 1 {
		return m.conflictEditor(c, pal, row.Name, ids)
	}
	invalidName := !store.ValidRepoName(row.Name)
	if invalidName && len(ids) == 0 {
		// Do not resurrect a saved invalid row after its draft was renamed.
		return nil
	}
	var rename func()
	row.Index = -1
	row.Mode = ""
	if len(ids) == 1 {
		row.Index = ids[0]
		row.Mode = m.cfgForm.Repos[row.Index].EffectiveWatchMode()
	}
	repoKey := strings.ToLower(strings.TrimSpace(row.Name))
	statusKey := "repoUnconfirmed"
	switch row.Status {
	case repoRowWatchedAlways:
		statusKey = "repoStatusAlways"
	case repoRowWatchedByOwner:
		statusKey = "repoStatusOwner"
	case repoRowExcluded:
		statusKey = "repoStatusExcluded"
	}
	statusText := m.Text(statusKey)
	if row.Status == repoRowWatchedByOwner {
		statusText = fmt.Sprintf(statusText, row.Owner)
	}

	var repo *store.RepoConfig
	if row.Index >= 0 && row.Index < len(m.cfgForm.Repos) {
		repo = &m.cfgForm.Repos[row.Index]
	}
	ui.Column(c).Key("repo-card:"+repoKey).
		FillWidth().Padding(14, 16, 14, 16).Gap(10).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Wrap().Children(func() {
				if !row.Inventory {
					ui.Column(c).Grow(1).Gap(2).Children(func() {
						ui.Text(c, row.Name).FontSize(14).Bold().TextColor(pal.Text)
						ui.Text(c, statusText).FontSize(12).TextColor(pal.TextMuted)
						if row.Preview || m.cfgDirty {
							ui.Text(c, m.Text("repoPreview")).FontSize(12).TextColor(pal.TextMuted)
						}
						if row.Observed > 0 {
							ui.Text(c, fmt.Sprintf(m.Text("repoObserved"), row.Observed)).FontSize(12).TextColor(pal.TextMuted)
						} else if statusKey != "repoUnconfirmed" {
							ui.Text(c, m.Text("repoUnconfirmed")).FontSize(12).TextColor(pal.TextMuted)
						}
					})
				}
				modeIdx := slices.Index(repoWatchModes, row.Mode)
				if modeIdx < 0 {
					if row.Watched || m.inheritedRepoReason(row.Name) == "owner" {
						modeIdx = 0
					} else {
						modeIdx = 1
					}
				}
				prevModeIdx := modeIdx
				m.repoWatchSelector(c, pal, &modeIdx, "repo-watch-mode:"+row.Name)
				if modeIdx != prevModeIdx {
					repo = m.ensureRepoConfig(row)
					m.applyRepoWatchMode(repo, modeIdx)
					row.Mode = repo.EffectiveWatchMode()
				}
				if !invalidName && repo != nil && repo.EffectiveWatchMode() != "" && m.cfgForm.repoWatchConfig().HasOwner(row.Owner) &&
					uiButtonSmall(c, m.Text("repoFollowDiscovery"), btnSecondary).Clicked() {
					m.undoMode(row, "")
					row.Mode = ""
					if ids := store.RepoIndices(store.Config{Repos: m.cfgForm.Repos}, row.Name); len(ids) == 1 {
						row.Index = ids[0]
						repo = &m.cfgForm.Repos[ids[0]]
					} else {
						row.Index = -1
						repo = nil
					}
				}
				if row.Inventory {
					ui.Spacer(c)
				}
				if repo != nil && m.cfgForm.canResetRepo(*repo) && uiButtonSmall(c, m.Text("repoResetSettings"), btnSecondary).Clicked() {
					m.openRepoAction(repoReset, *repo)
				}
			})

			if repo != nil {
				if res, ok := m.repoResolutions[repoKey]; ok && store.EqualRepoConfig(res.Config, *repo) {
					if summary := m.repoResolutionSummary(res); summary != "" {
						ui.Text(c, summary).FontSize(12).Bold().TextColor(pal.Accent)
					}
				}
				if name := strings.TrimSpace(repo.Name); !store.ValidRepoName(name) && (store.LooksLikeLocalPath(name) || strings.ContainsAny(name, "/\\:")) {
					ui.Text(c, m.Text("repoLocalPathNotice")).FontSize(12).TextColor(pal.Warning)
				}
			}
			if invalidName {
				rename = m.repoNameRepair(c, pal, row.Index)
			} else {
				m.showRepoWatchImpact(c, pal, row.Name, row.Mode, m.inheritedRepoReason(row.Name))
				if !row.Inventory {
					m.pickerScope(c, pal, row.Name)
				}
			}
			if repo != nil && repo.EffectiveWatchMode() == store.RepoWatchExclude {
				key := "repoRemovalOutside"
				if m.cfgForm.repoWatchConfig().HasOwner(row.Owner) {
					key = "repoRemovalInherit"
				}
				ui.Text(c, m.Text(key)).FontSize(12).TextColor(pal.TextMuted)
			}
			ensure := func() *store.RepoConfig {
				return m.ensureRepoConfig(row)
			}

			ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
				ui.Text(c, m.Text("repoAutoPostLabel")).FontSize(12).Bold().TextColor(pal.TextMuted)
				global := m.Text("overviewLocal")
				if m.cfgForm.WatchAutoPost {
					global = m.Text("repoPostGitHub")
				}
				curAutoPost := 0
				if repo != nil && repo.AutoPost != nil {
					if *repo.AutoPost {
						curAutoPost = 1
					} else {
						curAutoPost = 2
					}
				}
				for _, opt := range []struct {
					idx   int
					label string
				}{
					{0, fmt.Sprintf(m.Text("repoPostGlobal"), global)},
					{2, m.Text("overviewLocal")},
					{1, m.Text("repoPostGitHub")},
				} {
					selected := curAutoPost == opt.idx
					if uiButtonChoice(c, opt.label, selected).Clicked() && !selected {
						target := ensure()
						switch opt.idx {
						case 1:
							v := true
							target.AutoPost = &v
						case 2:
							v := false
							target.AutoPost = &v
						default:
							target.AutoPost = nil
						}
						m.stageConfigEdit()
					}
				}
			})

			ui.Text(c, m.Text("repoPostConditions")).FillWidth().FontSize(12).TextColor(pal.TextMuted)
			v := m.repoAdvancedValues(row.Name)
			value := func(text string) {
				ui.Text(c, text).FillWidth().FontSize(12).TextColor(pal.TextMuted)
			}
			heading := func(label, text string) {
				ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
					ui.Text(c, m.Text(label)).FontSize(12).Bold().TextColor(pal.TextMuted)
					ui.Text(c, text).MinWidth(0).FontSize(12).TextColor(pal.TextMuted)
				})
			}
			group := func(id, title, summary string, render func()) {
				key := "repo-advanced:" + repoKey + ":" + id
				open := m.IsExpanded(key)
				ui.Column(c).Key(key).FillWidth().Gap(5).Children(func() {
					if uiDisclosure(c, m.Text(title), open).Clicked() {
						open = !open
						m.SetExpanded(key, open)
					}
					if open {
						ui.Column(c).FillWidth().Gap(6).Children(render)
					} else {
						value(summary)
					}
				})
			}
			group("model", "repoAdvancedModel", v.ModelSummary, func() {
				heading("repoModelLabel", v.Model)
				ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
					currentModel := ""
					if repo != nil {
						currentModel = strings.TrimSpace(repo.Model)
					}
					if uiButtonChoice(c, m.Text("followDefault"), currentModel == "").Clicked() && repo != nil && currentModel != "" {
						repo.Model = ""
						m.stageConfigEdit()
					}
					pickerKey := "repo:" + row.Name
					if uiButtonStyled(c, m.Text("modelChange"), btnSecondary, 9, 3.5, 12.5).Clicked() {
						m.modelPickerOpen[pickerKey] = !m.modelPickerOpen[pickerKey]
					}
					if m.modelPickerOpen[pickerKey] {
						m.modelPicker(c, pickerKey, currentModel, true, func(next string) {
							ensure().Model = next
							m.stageConfigEdit()
						})
					}
				})
				if v.FullModel != "" {
					if !strings.Contains(v.Model, v.FullModel) {
						value(v.FullModel)
					}
					if uiButtonSmall(c, m.Text("repoAdvancedCopy"), btnSecondary).Tooltip(v.FullModel).Clicked() {
						c.WriteClipboard(v.FullModel)
					}
				}
				heading("cfgIntensity", v.Intensity)
				curIntensity := ""
				if repo != nil {
					curIntensity = strings.TrimSpace(repo.Intensity)
				}
				ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
					for _, opt := range [][2]string{
						{"", m.Text("followDefault")},
						{store.IntensityLight, m.Text("intensityLight")},
						{store.IntensityMedium, m.Text("intensityMedium")},
						{store.IntensityHeavy, m.Text("intensityHeavy")},
					} {
						selected := curIntensity == opt[0]
						if uiButtonChoice(c, opt[1], selected).Clicked() && !selected {
							target := ensure()
							target.Intensity = opt[0]
							m.stageConfigEdit()
						}
					}
				})
				heading("cfgEffort", v.Effort)
				curEffort := ""
				if repo != nil {
					curEffort = strings.TrimSpace(repo.Effort)
				}
				ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
					for _, opt := range [][2]string{
						{"", m.Text("followDefault")},
						{"low", m.Text("effortLow")},
						{"medium", m.Text("effortMed")},
						{"high", m.Text("effortHigh")},
					} {
						selected := curEffort == opt[0]
						if uiButtonChoice(c, opt[1], selected).Clicked() && !selected {
							target := ensure()
							target.Effort = opt[0]
							m.stageConfigEdit()
						}
					}
				})
				heading("cfgPlan", v.Plan)
				curPlan := ""
				if repo != nil {
					curPlan = strings.TrimSpace(repo.Plan)
				}
				ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
					for _, opt := range [][2]string{
						{"", m.Text("followDefault")},
						{"survey", m.Text("planSurvey")},
						{"groups", m.Text("planGroups")},
					} {
						selected := curPlan == opt[0]
						if uiButtonChoice(c, opt[1], selected).Clicked() && !selected {
							target := ensure()
							target.Plan = opt[0]
							m.stageConfigEdit()
						}
					}
				})
				heading("cfgLanguage", v.Language)
				curLang := ""
				if repo != nil {
					curLang = strings.TrimSpace(repo.Language)
				}
				ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
					for _, opt := range [][2]string{
						{"", m.Text("followDefault")},
						{"zh", "zh"},
						{"ja", "ja"},
						{"en", "en"},
					} {
						selected := curLang == opt[0]
						if uiButtonChoice(c, opt[1], selected).Clicked() && !selected {
							target := ensure()
							target.Language = opt[0]
							m.stageConfigEdit()
						}
					}
				})
				ui.Text(c, m.Text("repoAdvancedContext")).FillWidth().FontSize(12).TextColor(pal.TextMuted)
				if uiButtonSmall(c, m.Text("repoAdvancedPreview"), btnSecondary).Disabled(invalidName).Clicked() {
					m.openRepoSettings(row.Name, reposRoutes)
					m.focusConfigKey = "repo-preview-author"
				}
			})
			group("resources", "repoAdvancedResources", v.ResourceSummary, func() {
				timeoutFieldKey := "repos." + repoKey + ".timeout"
				idleFieldKey := "repos." + repoKey + ".idle_timeout"
				maxLinesFieldKey := "repos." + repoKey + ".max_lines"
				heading("quotaTokensDay", v.Budget)
				tokenFieldKey := "repos." + repoKey + ".tokens_per_day"
				tokenRaw := ""
				hasTokenInput := false
				if raw, ok := m.cfgForm.RepoTokenInputs[repoKey]; ok {
					tokenRaw = raw
					hasTokenInput = true
				} else if repo != nil && repo.TokensPerDay > 0 {
					tokenRaw = formatEditableTokenBudget(repo.TokensPerDay)
				}
				tokenParsed, tokenParseErr := parseOptTokenBudget(tokenRaw, tokenFieldKey)
				ui.Column(c).FillWidth().Gap(4).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
						for _, opt := range [][2]string{
							{"0", m.Text("repoAdvNoBudget")},
							{"500K", "500K"},
							{"2M", "2M"},
							{"5M", "5M"},
						} {
							optVal, _ := store.ParseTokenCount(opt[0])
							selected := tokenParseErr == nil && tokenParsed == optVal
							if uiButtonChoice(c, opt[1], selected).Clicked() && !selected {
								target := ensure()
								target.TokensPerDay = optVal
								delete(m.cfgForm.RepoTokenInputs, repoKey)
								m.stageConfigEdit()
							}
						}
						tokenEdit := tokenRaw
						tokenInput := uiField(c, "", &tokenEdit, "500K / 2M / 0").Label(row.Name + " · " + m.Text("quotaTokensDay"))
						m.focusConfigEditor(tokenFieldKey, tokenInput)
						if tokenInput.Changed() {
							target := ensure()
							if m.cfgForm.RepoTokenInputs == nil {
								m.cfgForm.RepoTokenInputs = map[string]string{}
							}
							m.cfgForm.RepoTokenInputs[repoKey] = tokenEdit
							if n, err := store.ParseTokenCount(tokenEdit); err == nil {
								target.TokensPerDay = n
							}
							m.stageConfigEdit()
						}
					})
					if hasTokenInput && tokenParseErr != nil {
						ui.Text(c, tokenParseErr.Error()).FontSize(12).TextColor(pal.Danger).MaxLines(3)
					} else {
						m.configFieldError(c, tokenFieldKey)
					}
					usedTokens := m.repoDayTokensUsed(row.Name)
					limitTokens := int64(0)
					if tokenParseErr == nil {
						limitTokens = tokenParsed
					}
					if usedTokens > 0 || limitTokens > 0 {
						if limitTokens > 0 {
							usageColor := pal.TextMuted
							if usedTokens >= limitTokens {
								usageColor = pal.Warning
							}
							ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(8).Children(func() {
								ui.Text(c, fmt.Sprintf(m.Text("repoTokenUsageWithLimit"), store.FormatTokenCount(usedTokens), store.FormatTokenCount(limitTokens))).FontSize(12).TextColor(usageColor)
								uiMeter(c, float32(usedTokens)/float32(limitTokens), 140, 4)
							})
						} else {
							ui.Text(c, fmt.Sprintf(m.Text("repoTokenUsage"), store.FormatTokenCount(usedTokens))).FontSize(12).TextColor(pal.TextMuted)
						}
					}
				})
				value(m.Text("repoAdvancedBudgetHint"))
				heading("qMaxLines", v.MaxLines)
				maxLinesRaw := ""
				if raw, ok := m.cfgForm.RepoMaxLinesInputs[repoKey]; ok {
					maxLinesRaw = raw
				} else if repo != nil && repo.MaxLines > 0 {
					maxLinesRaw = intToStr(repo.MaxLines)
				}
				_, maxLinesParseErr := parseOptInt(maxLinesRaw, maxLinesFieldKey)
				ui.Column(c).FillWidth().Gap(4).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
						maxLinesEdit := maxLinesRaw
						maxLinesInput := uiField(c, "", &maxLinesEdit, m.Text("followDefault")).Label(row.Name + " · " + m.Text("qMaxLines"))
						m.focusConfigEditor(maxLinesFieldKey, maxLinesInput)
						if maxLinesInput.Changed() {
							target := ensure()
							if m.cfgForm.RepoMaxLinesInputs == nil {
								m.cfgForm.RepoMaxLinesInputs = map[string]string{}
							}
							m.cfgForm.RepoMaxLinesInputs[repoKey] = maxLinesEdit
							// Parse the text this frame produced. The value above
							// belongs to the previous frame, so it would lag one
							// frame and keep an old value after clearing an
							// invalid entry.
							if n, err := parseOptInt(maxLinesEdit, maxLinesFieldKey); err == nil {
								target.MaxLines = n
							}
							m.stageConfigEdit()
						}
					})
					if maxLinesParseErr != nil {
						ui.Text(c, maxLinesParseErr.Error()).FontSize(12).TextColor(pal.Danger).MaxLines(3)
					} else {
						m.configFieldError(c, maxLinesFieldKey)
					}
				})
				value(m.Text("repoAdvancedLinesHint"))
				heading("cfgTimeout", v.Timeout)
				curTimeout := ""
				if repo != nil {
					curTimeout = repo.Timeout
				}
				ui.Column(c).FillWidth().Gap(4).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
						for _, opt := range [][2]string{
							{"", m.Text("followDefault")},
							{"0s", "0s"},
							{"10m", "10m"},
							{"20m", "20m"},
							{"45m", "45m"},
						} {
							selected := strings.TrimSpace(curTimeout) == "" && opt[0] == "" ||
								strings.TrimSpace(curTimeout) != "" && opt[0] != "" && choiceValuesEqual(curTimeout, opt[0])
							if uiButtonChoice(c, opt[1], selected).Clicked() && !selected {
								target := ensure()
								target.Timeout = opt[0]
								m.stageConfigEdit()
							}
						}
						timeoutEdit := curTimeout
						timeoutInput := uiField(c, "", &timeoutEdit, m.Text("followDefault")).Label(row.Name + " · " + m.Text("cfgTimeout"))
						m.focusConfigEditor(timeoutFieldKey, timeoutInput)
						if timeoutInput.Changed() {
							target := ensure()
							target.Timeout = timeoutEdit
							m.stageConfigEdit()
						}
						ui.Text(c, durationUnits).FontSize(12).TextColor(pal.TextMuted)
					})
					m.repoDurationError(c, timeoutFieldKey, curTimeout)
				})
				heading("qIdleTimeout", v.IdleTimeout)
				curIdle := ""
				if repo != nil {
					curIdle = repo.IdleTimeout
				}
				ui.Column(c).FillWidth().Gap(4).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
						for _, opt := range [][2]string{
							{"", m.Text("followDefault")},
							{"1m", "1m"},
							{"2m", "2m"},
							{"5m", "5m"},
						} {
							selected := strings.TrimSpace(curIdle) == "" && opt[0] == "" ||
								strings.TrimSpace(curIdle) != "" && opt[0] != "" && choiceValuesEqual(curIdle, opt[0])
							if uiButtonChoice(c, opt[1], selected).Clicked() && !selected {
								target := ensure()
								target.IdleTimeout = opt[0]
								m.stageConfigEdit()
							}
						}
						idleEdit := curIdle
						idleInput := uiField(c, "", &idleEdit, m.Text("followDefault")).Label(row.Name + " · " + m.Text("qIdleTimeout"))
						m.focusConfigEditor(idleFieldKey, idleInput)
						if idleInput.Changed() {
							target := ensure()
							target.IdleTimeout = idleEdit
							m.stageConfigEdit()
						}
						ui.Text(c, durationUnits).FontSize(12).TextColor(pal.TextMuted)
					})
					m.repoDurationError(c, idleFieldKey, curIdle)
				})
			})
			group("inline", "repoAdvancedInline", v.InlineSummary, func() {
				heading("inlineMinSeverityLabel", v.Inline)
				curInline := ""
				if repo != nil {
					curInline = repo.InlineMinSeverity
				}
				ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
					for _, opt := range []struct {
						value, label string
					}{
						{"", m.Text("followDefault")},
						{store.InlineMinSeverityCritical, m.Text("severityCritical")},
						{store.InlineMinSeverityHigh, m.Text("severityHigh")},
						{store.InlineMinSeverityMedium, m.Text("severityMedium")},
						{store.InlineMinSeverityLow, m.Text("severityLow")},
						{store.InlineMinSeverityInfo, m.Text("severityInfo")},
					} {
						selected := curInline == opt.value
						if uiButtonChoice(c, opt.label, selected).Clicked() && !selected {
							target := ensure()
							target.InlineMinSeverity = opt.value
							m.stageConfigEdit()
						}
					}
				})
			})
			if repo != nil && uiButtonSmall(c, m.Text("repoRemoveSettings"), btnDanger).Tooltip(m.Text("repoRemoveSettingsHint")).Clicked() {
				m.openRepoAction(repoRemove, *repo)
			}
		})
	return rename
}

func (m *Model) repoDayTokensUsed(repoName string) int64 {
	key := store.RepoKey(repoName)
	if key == "" {
		return 0
	}
	status, _, _, _, _, _, _ := m.refreshSnapshot()
	var total int64
	for name, tok := range status.Watch.RepoDayTokens {
		if store.RepoKey(name) == key {
			total += tok
		}
	}
	return total
}
