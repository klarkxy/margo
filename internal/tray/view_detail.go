package tray

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func (m *Model) detail(c *ui.Context, allGroups, filtered []RepoGroup) {
	pal := dohnaPal(c)
	target := m.notificationView()
	var item PRItem
	if target != nil {
		item, _ = findPRItem(allGroups, target.repo, target.number)
		if item.HTMLURL == "" {
			item.HTMLURL = target.pullURL()
		}
	} else {
		var exact bool
		item, exact = selectedItem(m, filtered)
		if !exact && item.Repo != "" {
			m.Select(item.Repo, item.Number)
		}
	}
	showObject := target != nil && (target.loading || target.draft != nil || target.attempt != nil)

	if item.Summary.ID != m.historyDraft || showObject {
		m.historyDraft = ""
	}
	scrollKey := prRef(item.Repo, item.Number)
	if showObject {
		scrollKey = "notification:" + target.pullURL()
	}
	ui.Column(c).Fill().MinHeight(0).Children(func() {
		ui.Scroll(c).Key("review:" + scrollKey).Grow(1).MinHeight(0).Background(pal.Canvas).Children(func() {
			ui.Column(c).Padding(20, 24, 28, 24).Gap(18).Children(func() {
				if showObject {
					m.notificationObject(c, target)
					return
				}
				if target != nil {
					if target.notice != "" {
						ui.Text(c, m.Text(target.notice)).Bold().TextColor(pal.Text)
					}
					if item.Repo == "" {
						ui.Text(c, prRef(target.repo, target.number)).FontSize(16).Bold().TextColor(pal.Text)
						ui.Link(c, m.Text("openGitHub"), item.HTMLURL).TextColor(pal.link())
						return
					}
				}

				if target == nil && m.WBMode() == wbModeInbox {
					m.previousReceipt(c, item)
				}
				if item.Repo == "" {
					msg := "empty"
					if m.WBMode() == wbModeInbox {
						status, _, _, _, _, _ := m.Snapshot()
						if len(allGroups) > 0 {
							msg = "inboxEmpty"
						}
						for _, access := range status.RepoAccess {
							if repoAccessActionable(access) {
								msg = "attnAccess"
								break
							}
						}
					} else if len(allGroups) > 0 {
						msg = "noMatches"
					}
					m.emptyReview(c, msg)
					return
				}

				key := fmt.Sprintf("detail:%s#%d", item.Repo, item.Number)
				ui.Column(c).Key(key).Gap(16).Transition(dohnaPanelTransition).Children(func() {
					var fullLoaded bool
					var fullErr error
					if item.HasDraft {
						var full store.Draft
						full, fullLoaded, fullErr = m.fullDraftFor(item.Summary)
						if fullLoaded {
							item.Draft = full
							item.HasFullDraft = true
						}
					}
					m.heroPRCard(c, item)
					recentID, recent := m.recentPublishFeedback(item.Repo, item.Number)
					if len(item.PendingDrafts) != 0 {
						ui.Text(c, m.Text("reconciliationPending")).FontSize(13).TextColor(pal.Text)
						for _, pending := range item.PendingDrafts {
							feedback := m.publishFeedbackForDraft(pending)
							ui.Row(c).Key("reconcile:" + pending.ID).Gap(8).AlignItems(ui.Center).Children(func() {
								if dohnaButton(c, m.Text("reconcileDraft"), variantSecondary).Clicked() {
									m.Run(m.publishPreviewAction(pending.ID, pending.PublishIntentID))
								}
								ui.Text(c, pending.ID).FontSize(12).TextColor(pal.Dim)
								m.reviewReceiptLink(c, feedback.ReviewID, feedback.HTMLURL)
							})
							feedback.ReviewID = 0
							m.warningsView(c, pending.ID, feedback)
							if recentID == pending.ID {
								recentID = ""
							}
						}
					}
					if m.reviewSections(c, item) {
						return
					}
					if item.HasDraft {
						switch {
						case fullErr != nil:
							ui.Text(c, fullErr.Error()).FontSize(12).TextColor(dohnaCoral)
							if dohnaButtonSmall(c, m.Text("retry"), variantCyan).AlignSelf(ui.Start).Clicked() {
								m.requestFullDraft(item.Summary)
							}
						case fullLoaded:
							m.draftView(c, item)
						default:
							ui.Text(c, m.Text("notificationLoading")).FontSize(12).TextColor(pal.Dim)
						}
					}
					if recentID != "" {
						m.warningsView(c, recentID, recent)
					}
					if len(item.Attempts) > 0 && !item.HasDraft {
						dohnaSectionHeader(c, fmt.Sprint(len(item.Attempts)), m.Text("attempts"), true)
						m.attemptList(c, item)
					}
				})
			})
		})
		if item.HasFullDraft && !showObject && m.historyDraft != item.Summary.ID {
			m.draftActions(c, item)
		}
	})
}

// Publishing can remove a PR from the inbox. Keep the receipt attributed
// to the original PR even when another item has taken its place.
func (m *Model) previousReceipt(c *ui.Context, current PRItem) {
	m.mu.Lock()
	repo, number, id := m.postFeedbackRepo, m.postFeedbackNumber, m.postFeedbackDraft
	if id == "" || id == m.dismissedReceipt || (repo == current.Repo && number == current.Number) {
		m.mu.Unlock()
		return
	}
	result := m.publishFeedbackLocked(id, nil)
	m.mu.Unlock()
	if result.ReviewID == 0 && len(result.Warnings) == 0 {
		return
	}
	pal := dohnaPal(c)
	ui.Column(c).Key("receipt:"+id).FillWidth().Padding(12).Gap(6).Background(pal.Surface).BorderWidth(3, 0, 0, 0).BorderColor(dohnaCyan).Children(func() {
		ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Gap(10).Children(func() {
			ui.Text(c, prRef(repo, number)).Bold().FontSize(12).TextColor(pal.Text)
			m.reviewReceiptLink(c, result.ReviewID, result.HTMLURL)
			ui.Spacer(c)
			if dohnaButtonSmall(c, "X", variantSecondary).Label(m.Text("dismissReceipt")).Clicked() {
				m.dismissedReceipt = id
			}
		})
		for _, warning := range result.Warnings {
			ui.Text(c, warning).FontSize(12).TextColor(pal.Text)
		}
	})
}

func (m *Model) explanationBlock(c *ui.Context, ex explanation, view engine.PRView, repo string, number int, isError, omitReviewNow bool) {
	pal := dohnaPal(c)
	primary, secondary := m.visibleSuggestions(ex, view)
	if omitReviewNow {
		if primary == suggestReviewNow {
			primary, secondary = secondary, suggestNone
		}
		if secondary == suggestReviewNow {
			secondary = suggestNone
		}
	}
	textColor := pal.Muted
	if isError {
		textColor = dohnaCoral
	}
	ui.Column(c).FillWidth().Gap(7).Children(func() {
		sentence := ui.Text(c, m.Text(ex.key)).
			FontSize(12.5).
			TextColor(textColor).
			MaxLines(2).
			Ellipsis("...")
		if isError {
			sentence = sentence.Bold()
		}
		if primary == suggestNone && secondary == suggestNone {
			return
		}
		ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
			if primary != suggestNone && dohnaButton(c, m.explanationSuggestionLabel(ex, primary), variantPrimary).Clicked() {
				m.runSuggestion(primary, repo, number)
			}
			if secondary != suggestNone && dohnaButtonSmall(c, m.explanationSuggestionLabel(ex, secondary), variantSecondary).Clicked() {
				m.runSuggestion(secondary, repo, number)
			}
		})
	})
}

func (m *Model) heroPRCard(c *ui.Context, item PRItem) {
	pal := dohnaPal(c)
	ui.Column(c).
		FillWidth().
		Padding(18, 20, 18, 20).
		Gap(10).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 14, pal.Surface, pal.Border, dohnaMagenta, accentTop, 3, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, fmt.Sprintf("%s#%d", item.Repo, item.Number)).FontSize(13).Bold().TextColor(pal.link())
				if text := badgeText(m, item.Badge); text != "" {
					bBg, bFg := dohnaBadgeColors(pal, item.Badge)
					dohnaSticker(c, text, bBg, bFg, -1.5)
				}
				if item.Author != "" {
					dohnaSticker(c, "@"+item.Author, pal.InputBg, pal.Muted, 0)
				}
				fullReason := item.Summary.FullReason
				if fullReason == "" {
					fullReason = item.Draft.FullReason
				}
				if item.HasDraft && fullReason != "" {
					dohnaSticker(c, m.Text("fullReview"), dohnaMagenta, dohnaPureWhite, -1)
					ui.Text(c, fullReason).FontSize(12).Bold().TextColor(pal.Muted)
				}
				ui.Spacer(c)
				if item.HeadSHA != "" {
					ui.Text(c, item.HeadSHA[:min(7, len(item.HeadSHA))]).FontSize(11.5).TextColor(pal.Muted).Tooltip(item.HeadSHA)
				}
				if prCanCancel(item.View) {
					if dohnaButtonSmall(c, m.Text("cancel"), variantDanger).Clicked() {
						m.Run(func(ctx context.Context) error { return m.Cancel(ctx, item.Repo, item.Number) })
					}
				}
				if strings.HasPrefix(item.HTMLURL, "https://") || strings.HasPrefix(item.HTMLURL, "http://") {
					ui.Link(c, m.Text("openGitHub")+" ->", item.HTMLURL).
						PaddingX(9).
						PaddingY(3).
						Background(pal.InputBg).
						Border(1, pal.BorderStrong).
						FontSize(11.5).
						Bold().
						TextColor(pal.link())
				}
			})

			if item.Title != "" {
				ui.Text(c, item.Title).
					FontSize(21).
					Bold().
					TextColor(pal.Text).
					ContentTransition(ui.ContentTransition{Morph: true})
			}

			closed := prIsClosed(item.View)
			showRerunRow := !closed && !item.hasCurrentHeadDraftWork() && item.View.Running == nil && !prQueuedOrRetrying(item.View)
			if item.Badge == BadgeError && item.View.Last != nil {
				m.explanationBlock(c, explainAttemptError(*item.View.Last), item.View, item.Repo, item.Number, true, showRerunRow)
			} else if closed || showRerunRow {
				if ex, ok := explainPR(item.View); ok {
					m.explanationBlock(c, ex, item.View, item.Repo, item.Number, false, showRerunRow)
				}
			}

			if showRerunRow {
				ui.Row(c).FillWidth().Wrap().Gap(10).Padding(4, 0, 0, 0).AlignItems(ui.Center).Children(func() {
					intensity := intensityChoice(m.rerunIntensityIdx)
					if item.Badge == BadgeManual {
						if dohnaButton(c, m.Text("manualTrigger")+" ->", variantPrimary).Clicked() {
							m.Run(func(ctx context.Context) error { return m.Enqueue(ctx, item.Repo, item.Number, intensity) })
						}
					} else if dohnaButton(c, m.Text("rerun"), variantMagenta).Clicked() {
						m.Run(func(ctx context.Context) error { return m.Enqueue(ctx, item.Repo, item.Number, intensity) })
					}
					ui.Text(c, m.Text("cfgIntensity")).FontSize(11).Bold().TextColor(pal.Muted).NoWrap()
					dohnaSegmented(c, &m.rerunIntensityIdx, m.intensityChoiceLabels(), "pr-rerun-intensity")
				})
			}
		})
}

func (m *Model) attemptList(c *ui.Context, item PRItem) {
	if len(item.Attempts) == 0 {
		return
	}
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		for _, attempt := range item.Attempts {
			attempt := attempt
			m.attemptRow(c, attempt, true, false)
		}
	})
}

func attemptStatusText(m *Model, attempt engine.AttemptView) string {
	switch attempt.Outcome {
	case "":
		return m.Text("running")
	case state.OutcomeSucceeded:
		return m.Text("qDone")
	case state.OutcomeFailed:
		return m.Text("error")
	case state.OutcomeTimedOut:
		return m.Text("outcomeTimedOut")
	case state.OutcomeSuperseded:
		return m.Text("outcomeSuperseded")
	case state.OutcomeStopped:
		return m.Text("outcomeStopped")
	case state.OutcomeInterrupted:
		return m.Text("outcomeInterrupted")
	default:
		return attempt.Outcome
	}
}

func queueAttemptDetail(m *Model, attempt engine.AttemptView, now time.Time, includeStage, includeElapsed bool) string {
	var parts []string
	if attemptRunning(attempt) {
		if includeStage && attempt.Stage != "" {
			parts = append(parts, attempt.Stage)
		}
		if includeElapsed && !attempt.StartedAt.IsZero() && !now.Before(attempt.StartedAt) {
			parts = append(parts, formatDurationSec(now.Sub(attempt.StartedAt).Seconds()))
		}
	} else if includeElapsed && !attempt.StartedAt.IsZero() && attempt.FinishedAt.After(attempt.StartedAt) {
		parts = append(parts, formatDurationSec(attempt.FinishedAt.Sub(attempt.StartedAt).Seconds()))
	}
	if attempt.Retry > 0 {
		parts = append(parts, fmt.Sprintf(m.Text("qRetryCount"), attempt.Retry))
	}
	if attempt.Model != "" {
		parts = append(parts, shortModelName(attempt.Model))
	}
	return strings.Join(parts, " · ")
}

func attemptColors(pal dohnaPalette, attempt engine.AttemptView) (accent, statusBg, statusFg ui.Color) {
	accent = pal.BorderStrong
	statusBg, statusFg = pal.InputBg, pal.Text
	switch {
	case attemptRunning(attempt):
		return dohnaCyan, dohnaCyan, dohnaInk
	case attemptDone(attempt):
		return dohnaLime, dohnaLime, dohnaInk
	case attemptError(attempt):
		return dohnaCoral, dohnaCoral, dohnaPureWhite
	}
	return accent, statusBg, statusFg
}

func (m *Model) attemptRow(c *ui.Context, attempt engine.AttemptView, canCancel, canRetry bool) {
	pal := dohnaPal(c)
	detail := queueAttemptDetail(m, attempt, time.Now(), false, true)
	accent, statusBg, statusFg := attemptColors(pal, attempt)
	repo, number := attemptPRParts(attempt)

	ui.Column(c).
		Key("attempt:"+attempt.ID).
		FillWidth().
		Padding(10, 14, 10, 14).
		Gap(6).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 8, pal.Surface, pal.Border, accent, accentLeft, 3.5, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
					if attemptRunning(attempt) && m.WindowVisible() {
						ui.Spinner(c).Size(11, 11).TextColor(pal.link())
					}
					dohnaSticker(c, attemptStatusText(m, attempt), statusBg, statusFg, 0).Tooltip(attempt.ID)
				})
				if attemptRunning(attempt) && attempt.Stage != "" {
					stagePill := dohnaCodePill(c, attempt.Stage)
					if !attempt.StageAt.IsZero() {
						stagePill.Tooltip(fmt.Sprintf(m.Text("stageChangedAt"), attempt.StageAt.Local().Format("2006-01-02 15:04:05")))
					}
				}
				if !attempt.StartedAt.IsZero() {
					ui.Text(c, attempt.StartedAt.Local().Format("15:04:05")).FontSize(11).TextColor(pal.Dim).NoWrap()
				}
				ui.Spacer(c)
				if repo != "" {
					if canCancel && attemptRunning(attempt) {
						if dohnaButtonSmall(c, m.Text("cancel"), variantDanger).Clicked() {
							m.Run(func(ctx context.Context) error { return m.Cancel(ctx, repo, number) })
						}
					} else if canRetry {
						if dohnaButtonSmall(c, m.Text("retry"), variantPrimary).Clicked() {
							m.runRetry(repo, number, attempt.ID)
						}
					}
				}
			})

			if detail != "" {
				ui.Text(c, detail).FontSize(11.5).TextColor(pal.Muted)
			}
			if attemptError(attempt) {
				ex := explainAttemptError(attempt)
				ui.Text(c, m.Text(ex.key)).FontSize(12).Bold().TextColor(dohnaCoral).MaxLines(2).Ellipsis("...")
				if attempt.Error != "" {
					ui.Text(c, firstLine(attempt.Error)).FontSize(10.5).TextColor(pal.Muted).MaxLines(1).Ellipsis("...")
				}
			}
			m.attemptPublication(c, attempt)
		})
}

func (m *Model) attemptPublication(c *ui.Context, attempt engine.AttemptView) {
	pal := dohnaPal(c)
	if attempt.Publish == nil {
		if showNoAutoPost(attempt) {
			ui.Text(c, m.Text("autoPostNone")).FontSize(12).TextColor(pal.Muted)
		}
		return
	}
	switch attempt.Publish.Status {
	case "posted":
		ui.Text(c, m.Text("autoPostPosted")).FontSize(12).Bold().TextColor(pal.Text)
	case "failed":
		ui.Text(c, m.Text("autoPostFailed")).FontSize(12).Bold().TextColor(dohnaCoral)
		if attempt.Publish.Error != "" {
			ui.Text(c, firstLine(attempt.Publish.Error)).FontSize(12).TextColor(dohnaCoral)
		}
	case "skipped":
		ui.Text(c, m.Text("autoPostSkipped")).FontSize(12).TextColor(pal.Muted)
	}
	for _, warning := range attempt.Publish.Warnings {
		ui.Text(c, warning).FontSize(12).TextColor(pal.Text)
	}
}

func showNoAutoPost(attempt engine.AttemptView) bool {
	return attempt.Trigger == policy.TriggerWatch && attemptDone(attempt) && attempt.Publish == nil
}

func (m *Model) draftView(c *ui.Context, item PRItem) {
	draft := item.Draft
	droppedSet := dropSet(m.draftDropList(draft))
	ui.Column(c).FillWidth().Gap(10).Children(func() {
		dohnaSectionHeader(c, fmt.Sprint(len(draft.Findings)), m.Text("findings"), false)
		for _, f := range draft.Findings {
			f := f
			kept := isPostableKind(f.Kind) && !droppedSet[f.ID]
			m.findingCard(c, draft.ID, f, kept, true)
		}

		m.rechecksAndButtons(c, item)
	})
}

func findingKindColors(kind finding.Kind) (bg, fg, bar ui.Color) {
	switch kind {
	case finding.KindBug, finding.KindSecurity:
		return dohnaMagenta, dohnaPureWhite, dohnaMagenta
	case finding.KindInvestigate:
		return dohnaCyan, dohnaInk, dohnaCyan
	default:
		return dohnaCyan, dohnaInk, dohnaCyan
	}
}

func (m *Model) findingCard(c *ui.Context, draftID string, f finding.Finding, kept, canManage bool) {
	pal := dohnaPal(c)
	kBg, kFg, barCol := findingKindColors(f.Kind)
	cardBg := pal.Surface
	if !kept && isPostableKind(f.Kind) {
		cardBg = pal.CanvasDim
		barCol = pal.Dim
	}

	ui.Column(c).
		Key("finding:"+f.ID).
		FillWidth().
		Padding(14, 16, 14, 16).
		Gap(8).
		Transition(dohnaShadowTransition).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 10, cardBg, pal.Border, barCol, accentLeft, 4, false, false, ui.Transparent)
		}).
		Children(func() {
			kindLabel := m.Text("investigate")
			if f.Kind == finding.KindBug || f.Kind == finding.KindSecurity {
				kindLabel = m.Text("kindDefect")
			}
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
				dohnaSticker(c, kindLabel, kBg, kFg, 0)
				if f.Severity != "" {
					ui.Text(c, strings.ToUpper(string(f.Severity))).FontSize(10.5).Bold().TextColor(pal.Muted)
				}
				if f.Path != "" {
					ref := fmt.Sprintf("%s:%d-%d", f.Path, f.StartLine, f.EndLine)
					ui.Text(c, ref).FontSize(11.5).Bold().TextColor(pal.link()).
						Grow(1).Shrink(1).Basis(0).MinWidth(0).MaxLines(1).Ellipsis("...").Tooltip(ref)
				} else {
					ui.Spacer(c)
				}
				if !isPostableKind(f.Kind) {
					dohnaSticker(c, m.Text("localOnly"), pal.InputBg, pal.Muted, 0)
				} else if canManage {
					keepLbl := m.Text("keepBtn")
					keepVar := variantCyan
					if !kept {
						keepLbl = m.Text("skippedBtn")
						keepVar = variantSecondary
					}
					if dohnaButtonSmall(c, keepLbl, keepVar).Clicked() {
						m.SetDropped(draftID, f.ID, kept)
					}
				} else if !kept {
					dohnaSticker(c, m.Text("skippedBtn"), pal.CanvasDim, pal.Muted, 0)
				}
			})

			titleCol := pal.Text
			if !kept && isPostableKind(f.Kind) {
				titleCol = pal.Muted
			}
			ui.Text(c, f.Title).FontSize(14).Bold().TextColor(titleCol)

			if f.Scenario == "" && len(f.Evidence) == 0 && f.Example == "" && f.Fix == "" {
				return
			}
			open := m.IsExpanded(f.ID)
			cp := ui.CollapsibleBase(c, &open)
			cp.Trigger.
				AlignSelf(ui.Start).
				AlignItems(ui.Center).
				Gap(5).
				PaddingX(8).
				PaddingY(3).
				Background(pal.InputBg).
				Border(1, pal.Border).
				Cursor(ui.CursorPointer).
				Children(func() {
					dohnaChevron(c, 90*cp.Progress())
					ui.Text(c, m.Text("details")).FontSize(11.5).Bold().TextColor(pal.Muted)
				})

			cp.Panel(func() {
				ui.Column(c).
					FillWidth().
					Padding(12).
					Margin(6, 0, 0, 0).
					Background(pal.CanvasDim).
					Border(1, pal.Border).
					Gap(8).
					Children(func() {
						if f.Scenario != "" {
							m.findingDetailBlock(c, m.Text("scenario"), f.Scenario, dohnaYellow)
						}
						if len(f.Evidence) > 0 {
							ui.Column(c).FillWidth().Gap(4).Children(func() {
								ui.Text(c, m.Text("evidence")).FontSize(11).Bold().TextColor(pal.link())
								for _, ev := range f.Evidence {
									ui.Row(c).Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
										dohnaCodePill(c, fmt.Sprintf("%s:%d-%d", ev.Path, ev.StartLine, ev.EndLine))
										if ev.Note != "" {
											ui.Text(c, ev.Note).FontSize(12.5).TextColor(pal.Text)
										}
									})
								}
							})
						}
						if f.Example != "" {
							m.findingDetailBlock(c, m.Text("example"), f.Example, dohnaMagenta)
						}
						if f.Fix != "" {
							m.findingDetailBlock(c, m.Text("fixDirection"), f.Fix, dohnaLime)
						}
					})
			}).FillWidth()

			if open != m.IsExpanded(f.ID) {
				m.SetExpanded(f.ID, open)
			}
		})
}

func (m *Model) findingDetailBlock(c *ui.Context, heading, body string, accent ui.Color) {
	pal := dohnaPal(c)
	ui.Column(c).FillWidth().Gap(3).Children(func() {
		ui.Text(c, heading).FontSize(11).Bold().TextColor(accent)
		ui.Text(c, body).FontSize(12.5).LineHeight(1.45).TextColor(pal.Text)
	})
}

func (m *Model) rechecksAndButtons(c *ui.Context, item PRItem) {
	pal := dohnaPal(c)
	draft := item.Draft
	if len(draft.Rechecks) > 0 {
		ui.Column(c).
			FillWidth().
			Padding(14).
			Gap(8).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawChamferSurface(p, r, 10, pal.Surface, pal.Border, dohnaLime, accentLeft, 3.5, false, false, ui.Transparent)
			}).
			Children(func() {
				ui.Text(c, m.Text("rechecks")).FontSize(12).Bold().TextColor(dohnaLime)
				for _, recheck := range draft.Rechecks {
					rcBg := dohnaLime
					if recheck.Status != finding.RecheckResolved && recheck.Status != finding.RecheckRebutted {
						rcBg = dohnaYellow
					}
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
						dohnaSticker(c, strings.ToUpper(string(recheck.Status)), rcBg, dohnaInk, 0)
						ui.Text(c, strings.TrimSpace(recheck.Title+" "+recheck.Note)).FontSize(12.5).TextColor(pal.Text)
					})
				}
			})
	}

	if item.canRerunDraft() && item.hasCurrentHeadDraftWork() && item.View.Running == nil && !prQueuedOrRetrying(item.View) {
		ui.Row(c).FillWidth().Wrap().Gap(10).AlignItems(ui.Center).Children(func() {
			ui.Text(c, m.Text("cfgIntensity")).FontSize(11).Bold().TextColor(pal.Muted)
			dohnaSegmented(c, &m.rerunIntensityIdx, m.intensityChoiceLabels(), "draft-rerun-intensity")
			if dohnaButtonSmall(c, m.Text("rerun"), variantSecondary).Clicked() {
				intensity := intensityChoice(m.rerunIntensityIdx)
				m.Run(func(ctx context.Context) error { return m.Enqueue(ctx, item.Repo, item.Number, intensity) })
			}
		})
	}
	// Keep destructive actions outside the publish and rerun action row.
	ui.Row(c).FillWidth().Padding(8, 0, 0, 0).Children(func() {
		ui.Spacer(c)
		if dohnaButtonSmall(c, m.Text("discardDraft"), variantSecondary).Disabled(m.isPostingDraft(draft.ID)).Clicked() {
			m.requestDiscard(draft)
		}
	})
}

func (m *Model) draftActions(c *ui.Context, item PRItem) {
	pal := dohnaPal(c)
	draft := item.Draft
	kept, total := m.postableCounts(draft)
	busy := m.isPostingDraft(draft.ID)
	ui.Row(c).Key("actions:"+draft.ID).FillWidth().Wrap().Shrink(0).AlignItems(ui.Center).Padding(12, 18, 15, 18).Gap(12).Background(pal.Surface).BorderWidth(1, 0, 0, 0).BorderColor(pal.BorderStrong).Children(func() {
		dohnaStickerShadow(c, fmt.Sprintf(m.Text("keptCount"), kept, total), dohnaYellow, dohnaInk, dohnaMagenta, 0)
		if kept < total && dohnaButtonSmall(c, m.Text("keepAll"), variantSecondary).Disabled(busy).Clicked() {
			m.SetAllDroppedExceptBugs(draft.ID, draft.Findings, false)
		}
		ui.Spacer(c)
		if dohnaButton(c, m.Text("previewHint")+" ->", variantPrimary).Disabled(busy).Clicked() {
			m.Run(m.publishPreviewAction(draft.ID, ""))
		}
	})
}

func (m *Model) warningsView(c *ui.Context, draftID string, result runner.PostResult) {
	if len(result.Warnings) == 0 && result.ReviewID == 0 {
		return
	}
	pal := dohnaPal(c)
	ui.Column(c).
		Key("publish-feedback:" + draftID).
		FillWidth().
		Padding(14).
		Gap(6).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 10, pal.Surface, dohnaCoral, dohnaCoral, accentLeft, 4, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Text(c, draftID).FontSize(12).TextColor(pal.Dim)
			m.reviewReceiptLink(c, result.ReviewID, result.HTMLURL)
			if len(result.Warnings) != 0 {
				ui.Text(c, m.Text("warnings")).FontSize(12.5).Bold().TextColor(dohnaCoral)
			}
			for _, warning := range result.Warnings {
				ui.Text(c, warning).FontSize(12.5).TextColor(pal.Text)
			}
		})
}

func (m *Model) reviewReceiptLink(c *ui.Context, id int64, url string) {
	if id == 0 {
		return
	}
	label := fmt.Sprintf("%s: #%d", m.Text("openGitHub"), id)
	if url != "" {
		ui.Link(c, label, url).FontSize(12.5)
	} else {
		ui.Text(c, label).FontSize(12.5)
	}
}

func (m *Model) publishDialog(c *ui.Context) {
	confirm, posting := m.publishDialogState()
	if confirm == nil {
		return
	}
	open := true
	head := confirm.headSHA[:min(len(confirm.headSHA), 7)]
	if head == "" {
		head = "—"
	}
	pal := dohnaPal(c)
	label := "confirmPublish"
	if confirm.intentID != "" {
		label = "reconcileDraft"
	}
	title := m.Text(label)
	if posting {
		title = m.Text("publishingDraft")
	}
	// The preview gets the remaining space; keep the panel and its actions
	// inside the usable window at both normal and scaled display sizes.
	width, height := c.Size()
	const margin = 16
	ui.DialogBase(c, &open, func(backdrop, panel ui.Element) {
		backdrop.Background(dohnaInk.Alpha(0.76))
		panel.
			Width(min(820, max(1, width-2*margin))).
			Height(min(600, max(1, height-2*margin))).
			Background(pal.Surface).
			Border(2, dohnaMagenta).
			Shadow(6, 6, 0, 0, dohnaYellow).
			Radius(2).
			Transition(dohnaDialogTransition)

		ui.Column(c).Fill().Children(func() {
			ui.Row(c).
				FillWidth().
				PaddingX(18).
				PaddingY(12).
				Background(pal.HeaderBg).
				BorderWidth(0, 0, 2, 0).
				BorderColor(dohnaMagenta).
				AlignItems(ui.Center).
				Gap(10).
				Shrink(0).
				Children(func() {
					dohnaSticker(c, m.Text("previewHint"), dohnaYellow, dohnaInk, -1.5)
					ui.Text(c, title).FontSize(16).Bold().TextColor(dohnaPureWhite)
				})

			ui.Column(c).Grow(1).MinHeight(0).Padding(16).Gap(12).Children(func() {
				ui.Row(c).Gap(10).AlignItems(ui.Center).Wrap().Shrink(0).Children(func() {
					dohnaCodePill(c, fmt.Sprintf("%s#%d", confirm.repo, confirm.number))
					dohnaCodePill(c, fmt.Sprintf(m.Text("publishHead"), head))
					ui.Text(c, fmt.Sprintf(m.Text("keptCount"), confirm.kept, confirm.total)).FontSize(12.5).Bold().TextColor(pal.Text)
				})
				if confirm.login == "" {
					ui.Text(c, m.Text("publishIdentityUnavailable")).FontSize(12.5).TextColor(dohnaCoral)
				} else {
					ui.Text(c, fmt.Sprintf(m.Text("publishVerifiedAccount"), "@"+confirm.login)).FontSize(12.5).Bold().TextColor(pal.Text)
				}
				ui.Scroll(c).
					Grow(1).
					MinHeight(0).
					Background(pal.Canvas).
					Border(1, pal.BorderStrong).
					Children(func() {
						ui.Box(c).Padding(16).Children(func() {
							ui.Text(c, confirm.preview).FontSize(12.5).LineHeight(1.45).TextColor(pal.Text)
						})
					})

				if err := m.ActionError(); err != nil {
					ui.Text(c, firstLine(err.Error())).FontSize(12.5).Bold().TextColor(dohnaCoral)
				}
				id, url := m.publishDialogReceipt(confirm)
				m.reviewReceiptLink(c, id, url)

				ui.Row(c).Gap(10).AlignItems(ui.Center).Wrap().Shrink(0).Children(func() {
					ui.Spacer(c)
					if dohnaButton(c, m.Text("cancel"), variantSecondary).Disabled(posting && confirm.intentID == "").Clicked() {
						m.cancelPublish(confirm)
					}
					if dohnaButtonStyled(c, m.Text(label)+" ->", variantPrimary, 18, 8, 13.5).Disabled(posting).Clicked() {
						m.Run(func(ctx context.Context) error { return m.ConfirmPublish(ctx, confirm) })
					}
				})
			})
		})
	})
	if !open {
		m.cancelPublish(confirm)
	}
}

func (m *Model) configConfirmDialog(c *ui.Context) {
	reload := m.confirmReload
	if !reload && m.confirmAutoPost == nil {
		return
	}
	identity := m.autoPostState()
	if !reload && identity.enableDone && m.cfgForm.WatchAutoPost {
		m.confirmAutoPost = nil
		return
	}
	pal := dohnaPal(c)
	title, confirm := m.Text("cfgAutoPostConfirm"), m.Text("cfgAutoPostEnable")
	if reload {
		title, confirm = m.Text("cfgReloadConfirm"), m.Text("cfgReloadDiscard")
	}
	open := true
	ui.DialogBase(c, &open, func(backdrop, panel ui.Element) {
		backdrop.Background(dohnaInk.Alpha(0.76))
		panel.Width(550).Background(pal.Surface).Border(2, dohnaMagenta).
			Shadow(6, 6, 0, 0, dohnaYellow).Radius(2).Transition(dohnaDialogTransition)
		ui.Column(c).FillWidth().Padding(18).Gap(12).Children(func() {
			ui.Text(c, title).FontSize(16).Bold().TextColor(pal.Text)
			switch {
			case reload:
				ui.Text(c, m.Text("cfgReloadWarning")).TextColor(pal.Text)
			case !identity.done:
				ui.Text(c, m.Text("cfgCheckingIdentity")).TextColor(pal.Text)
			case identity.login == "":
				ui.Text(c, m.Text("cfgIdentityUnavailable")).TextColor(dohnaCoral)
			default:
				ui.Text(c, m.Text("cfgAutoPostWarning")).TextColor(pal.Text)
				ui.Text(c, fmt.Sprintf(m.Text("cfgGitHubActive"), "@"+identity.login)).Bold().TextColor(pal.Text)
				owners := splitCSV(m.cfgForm.WatchOwners)
				ui.Scroll(c).FillWidth().Height(136).Children(func() {
					f := m.cfgForm
					who := []string{m.Text("whoMine"), m.Text("whoReq"), m.Text("whoAll")}
					empty := m.Text("cfgScopeNone")
					ui.Column(c).FillWidth().Gap(5).Children(func() {
						ui.Text(c, m.Text("cfgWho")+": "+who[max(0, min(f.WatchWhoIdx, len(who)-1))]).TextColor(pal.Text)
						ui.Text(c, m.Text("cfgAuthors")+": "+orDefault(strings.Join(splitCSV(f.WatchAuthors), ", "), empty)).TextColor(pal.Text)
						ui.Text(c, m.Text("cfgReposSec")+": "+orDefault(strings.Join(f.watchedRepoNames(), ", "), empty)).TextColor(pal.Text)
						ui.Text(c, m.Text("cfgOwners")+": "+orDefault(strings.Join(owners, ", "), empty)).TextColor(pal.Text)
					})
				})
				if len(owners) > 0 {
					ui.Text(c, m.Text("cfgAutoPostDiscovered")).TextColor(pal.Text)
				}
				ui.Text(c, m.Text("cfgAutoPostExisting")).TextColor(pal.Text)
				switch {
				case identity.enabling:
					ui.Text(c, m.Text("cfgAutoPostSaving")).TextColor(pal.Text)
				case identity.enableErr != nil:
					ui.Text(c, firstLine(identity.enableErr.Error())).TextColor(dohnaCoral)
				case identity.enableDone:
					ui.Text(c, m.Text("cfgAutoPostNotSaved")).TextColor(dohnaCoral)
				}
			}
			ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Spacer(c)
				if !identity.enabling && dohnaButton(c, m.Text("cancel"), variantSecondary).Clicked() {
					open = false
				}
				if (reload || identity.login != "" && !identity.enabling) && dohnaButton(c, confirm, variantPrimary).Clicked() && open {
					if reload {
						m.Run(m.prepareConfigReload())
						open = false
					} else {
						m.enableAutoPost()
					}
				}
			})
		})
	})
	if !open && !identity.enabling {
		if reload {
			m.confirmReload = false
		} else {
			m.confirmAutoPost = nil
		}
	}
}
