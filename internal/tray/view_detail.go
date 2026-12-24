package tray

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func (m *Model) detail(c *ui.Context, allGroups, filtered []RepoGroup) {
	pal := pal(c)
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
	// The newest global page can end before this pull request's attempts.
	// Fill the history from the local API so the detail stays complete.
	item.Attempts = m.detailAttemptsFor(item)
	pad := float32(24)
	if width, _ := c.Size(); width < compactWidth {
		pad = 14
	}
	ui.Column(c).Fill().MinHeight(0).Children(func() {
		ui.Scroll(c).Key("review:" + scrollKey).Grow(1).MinHeight(0).Background(pal.Canvas).Children(func() {
			ui.Column(c).Padding(pad, pad, 24, pad).Gap(14).Children(func() {
				if showObject {
					m.notificationObject(c, target)
					return
				}
				if target != nil {
					if target.notice != "" {
						ui.Text(c, m.Text(target.notice)).Bold().TextColor(pal.Text)
					}
					if target.errText != "" {
						ui.Text(c, target.errText).FontSize(12).TextColor(pal.Danger).MaxLines(2).Ellipsis("...")
					}
					if item.Repo == "" {
						ui.Text(c, prRef(target.repo, target.number)).FontSize(15).Bold().TextColor(pal.Text)
						ui.Link(c, m.Text("openGitHub"), item.HTMLURL).TextColor(pal.Accent)
						return
					}
				}

				if target == nil && m.ActivePage() == PageRuns && item.Repo != "" {
					ui.Text(c, m.Text("jobPROverview")).FontSize(layoutMetaSize).Bold().TextColor(pal.TextMuted)
					m.runDecision(c, item.View, engine.AttemptView{})
				}
				if target == nil && m.WBMode() == wbModeInbox {
					m.previousReceipt(c, item)
				}
				if item.Repo == "" {
					msg, state := m.emptyReviewMessage(allGroups)
					m.emptyReview(c, msg, state)
					return
				}

				key := fmt.Sprintf("detail:%s#%d", item.Repo, item.Number)
				ui.Column(c).Key(key).Gap(14).Transition(uiPanelTransition).Children(func() {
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
								if uiButton(c, m.Text("reconcileDraft"), btnSecondary).Clicked() {
									m.Run(m.publishPreviewAction(pending.ID, pending.PublishIntentID))
								}
								ui.Text(c, pending.ID).FontSize(12).TextColor(pal.TextDim)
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
							m.draftBriefSummary(c, item)
							ui.Text(c, fullErr.Error()).FontSize(12).TextColor(pal.Danger)
							if uiButtonSmall(c, m.Text("retry"), btnSecondary).AlignSelf(ui.Start).Clicked() {
								m.requestFullDraft(item.Summary)
							}
						case fullLoaded:
							m.draftView(c, item)
						default:
							m.draftLoadingView(c, item)
						}
					}
					if recentID != "" {
						m.warningsView(c, recentID, recent)
					}
					if len(item.Attempts) > 0 && !item.HasDraft {
						uiSectionHeader(c, m.Text("attempts"), fmt.Sprint(len(item.Attempts)))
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
	pal := pal(c)
	ui.Column(c).Key("receipt:" + id).FillWidth().Padding(12).Gap(6).Draw(func(p *ui.Painter, r ui.Rect) {
		drawPanel(p, r, pal.Surface, pal.Border)
	}).Children(func() {
		ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Gap(10).Children(func() {
			ui.Text(c, prRef(repo, number)).Bold().FontSize(12).TextColor(pal.Text)
			m.reviewReceiptLink(c, result.ReviewID, result.HTMLURL)
			ui.Spacer(c)
			if uiButtonSmall(c, "X", btnQuiet).Label(m.Text("dismissReceipt")).Clicked() {
				m.dismissedReceipt = id
			}
		})
		for _, warning := range result.Warnings {
			ui.Text(c, warning).FontSize(12).TextColor(pal.Text)
		}
	})
}

func (m *Model) explanationBlock(c *ui.Context, ex explanation, view engine.PRView, repo string, number int, isError, omitReviewNow bool) {
	pal := pal(c)
	primary, secondary := m.visibleSuggestions(ex, view)
	if omitReviewNow {
		if primary == suggestReviewNow {
			primary, secondary = secondary, suggestNone
		}
		if secondary == suggestReviewNow {
			secondary = suggestNone
		}
	}
	textColor := pal.TextMuted
	if isError {
		textColor = pal.Danger
	}
	ui.Column(c).FillWidth().Gap(7).Children(func() {
		explanationText := m.Text(ex.key)
		sentence := ui.Text(c, explanationText).
			FontSize(13).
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
			if primary != suggestNone && uiButton(c, m.explanationSuggestionLabel(ex, primary), btnPrimary).Clicked() {
				m.runSuggestion(primary, repo, number)
			}
			if secondary != suggestNone && uiButtonSmall(c, m.explanationSuggestionLabel(ex, secondary), btnSecondary).Clicked() {
				m.runSuggestion(secondary, repo, number)
			}
		})
	})
}

func (m *Model) heroPRCard(c *ui.Context, item PRItem) {
	colors := pal(c)
	ui.Column(c).
		FillWidth().
		Padding(2, 0, 14, 0).
		BorderWidth(0, 0, 1, 0).
		BorderColor(colors.Border).
		Gap(8).
		Children(func() {
			// First line: repository and number, with the external link.
			ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, fmt.Sprintf("%s#%d", item.Repo, item.Number)).FontSize(13).TextColor(colors.TextMuted)
				ui.Spacer(c)
				if prCanCancel(item.View) {
					if uiButtonSmall(c, m.Text("cancel"), btnDanger).Clicked() {
						m.Run(func(ctx context.Context) error { return m.Cancel(ctx, item.Repo, item.Number) })
					}
				}
				if strings.HasPrefix(item.HTMLURL, "https://") || strings.HasPrefix(item.HTMLURL, "http://") {
					ui.Link(c, m.Text("openGitHub"), item.HTMLURL).
						FontSize(13).
						TextColor(colors.Accent)
				}
			})

			// Second line: the full title.
			if item.Title != "" {
				ui.Text(c, item.Title).
					FontSize(19).
					Bold().
					TextColor(colors.Text).
					ContentTransition(ui.ContentTransition{Morph: true})
			}

			// Third line: draft status, origin, author, short SHA and full-review reason.
			fullReason := item.Summary.FullReason
			if fullReason == "" {
				fullReason = item.Draft.FullReason
			}
			showFullReason := item.HasDraft && fullReason != ""
			statusText := badgeText(m, item.Badge)
			originLabel := ""
			if item.HasDraft {
				originLabel = m.draftOriginLabel(item.DraftOrigin)
			}
			if statusText != "" || originLabel != "" || item.Author != "" || item.HeadSHA != "" || showFullReason {
				ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
					if statusText != "" {
						uiBadge(c, statusText, badgeTone(item.Badge))
					}
					if originLabel != "" {
						uiBadge(c, originLabel, draftOriginTone(item.DraftOrigin))
					}
					if item.Author != "" {
						ui.Text(c, "@"+item.Author).FontSize(12).TextColor(colors.TextMuted).MaxLines(1).Ellipsis("...")
					}
					if item.HeadSHA != "" {
						ui.Text(c, item.HeadSHA[:min(7, len(item.HeadSHA))]).FontSize(12).TextColor(colors.TextDim).Tooltip(item.HeadSHA)
					}
					if showFullReason {
						uiBadge(c, m.Text("fullReview"), toneAccent)
						ui.Text(c, fullReason).FontSize(12).TextColor(colors.TextMuted)
					}
				})
			}

			if decision := m.decisionLabel(item.View); decision != "" {
				ui.Text(c, decision).FontSize(12).TextColor(colors.TextMuted)
			}
			if matched := m.matchedRuleText(item.View); matched != "" {
				ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
					ruleTone := toneInfo
					if item.View.RuleReason == policy.ReasonRuleSkip || item.View.Reason == policy.ReasonRuleSkip {
						ruleTone = toneNeutral
					} else if item.View.RuleReason == policy.ReasonNoRuleMatched || item.View.Reason == policy.ReasonNoRuleMatched {
						ruleTone = toneWarning
					}
					uiBadge(c, matched, ruleTone)
					if item.View.Reason != policy.ReasonRuleSkip && item.View.Reason != policy.ReasonNoRuleMatched {
						if uiButtonSmall(c, m.Text("prCreateRuleFrom"), btnQuiet).Clicked() {
							m.createRuleFromPR(item.Repo, item.Author, item.View.AuthorAssociation)
						}
					}
				})
			}
			closed := prIsClosed(item.View)
			showRerunRow := !closed && !verifyingPR(item.View) && !item.hasCurrentHeadDraftWork() && item.View.Running == nil && !prQueuedOrRetrying(item.View)
			if item.Badge == BadgeError && item.View.Last != nil {
				m.explanationBlock(c, explainAttemptError(*item.View.Last), item.View, item.Repo, item.Number, true, showRerunRow)
			} else if closed || verifyingPR(item.View) || showRerunRow {
				if ex, ok := explainPR(item.View); ok {
					m.explanationBlock(c, ex, item.View, item.Repo, item.Number, false, showRerunRow)
				}
			}

			if showRerunRow {
				label := "rerun"
				if item.Badge == BadgeManual {
					label = "manualTrigger"
				}
				m.manualActions(c, item, label)
			}
		})
}

func (m *Model) manualActions(c *ui.Context, item PRItem, label string) {
	ui.Row(c).FillWidth().Wrap().Gap(10).AlignItems(ui.Center).Children(func() {
		if uiButtonSmall(c, m.Text(label), btnSecondary).Tooltip(m.Text("qManualDraft")).Clicked() {
			m.Run(func(ctx context.Context) error { return m.Enqueue(ctx, item.Repo, item.Number, "") })
		}
		if uiButtonSmall(c, m.Text("manualAdjust"), btnQuiet).Disabled(m.manualEnqueueBusy()).Clicked() {
			m.openManualOverrides(item)
			c.Invalidate()
		}
	})
}

func attemptTriggerText(m *Model, trigger policy.Trigger) string {
	switch trigger {
	case policy.TriggerManual:
		return m.Text("triggerManual")
	case policy.TriggerWatch:
		return m.Text("triggerAuto")
	default:
		return string(trigger)
	}
}

func splitModelSourcePoolSuffix(source string) (base, suffix string) {
	if idx := strings.LastIndex(source, " ("); idx >= 0 && strings.HasSuffix(source, ")") {
		return source[:idx], source[idx:]
	}
	return source, ""
}

func (m *Model) localizedModelSource(source string) string {
	source = strings.TrimSpace(source)
	if source == "" {
		return ""
	}
	base, suffix := splitModelSourcePoolSuffix(source)
	var text string
	switch {
	case base == "config":
		text = m.Text("sourceGlobalDefault")
	case base == "flag":
		text = m.Text("sourceManual")
	case strings.HasPrefix(base, "route "):
		text = fmt.Sprintf(m.Text("sourceRoute"), strings.TrimSpace(strings.TrimPrefix(base, "route ")))
	case strings.HasPrefix(base, "routes["):
		text = fmt.Sprintf(m.Text("sourceRoute"), base)
	case strings.HasPrefix(base, "repo "):
		text = fmt.Sprintf(m.Text("sourceRepo"), strings.TrimSpace(strings.TrimPrefix(base, "repo ")))
	case strings.HasPrefix(base, "person "):
		text = fmt.Sprintf(m.Text("sourcePerson"), strings.TrimSpace(strings.TrimPrefix(base, "person ")))
	default:
		text = base
	}
	return text + suffix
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

func attemptTone(attempt engine.AttemptView) tone {
	switch {
	case attemptRunning(attempt):
		return toneInfo
	case attemptDone(attempt):
		return toneSuccess
	case attemptError(attempt):
		return toneDanger
	default:
		return toneNeutral
	}
}

func (m *Model) attemptRow(c *ui.Context, attempt engine.AttemptView, canCancel, canRetry bool) {
	pal := pal(c)
	repo, number := attemptPRParts(attempt)
	now := time.Now()
	durText := attemptDurationText(attempt, now)
	source := m.localizedModelSource(attempt.ModelSource)
	modelLine := shortModelName(attempt.Model)
	if attempt.Model == "" {
		modelLine = ""
	}
	if source != "" {
		if modelLine != "" {
			modelLine += " · "
		}
		modelLine += source
	}

	row := ui.Column(c).
		Key("attempt:"+attempt.ID).
		FillWidth().
		Padding(10, 14, 10, 14).
		Gap(6).
		Transition(uiColorTransition)
	row.Draw(func(p *ui.Painter, r ui.Rect) {
		drawListRow(p, r, pal, row.Hovered(), false)
	}).
		Children(func() {
			ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Row(c).Gap(5).AlignItems(ui.Center).Shrink(0).Children(func() {
					if attemptRunning(attempt) && m.WindowVisible() {
						ui.Spinner(c).Size(11, 11).TextColor(pal.Accent)
					}
					uiBadge(c, attemptStatusText(m, attempt), attemptTone(attempt)).Tooltip(attempt.ID)
				})
				if attemptRunning(attempt) && attempt.Stage != "" {
					stagePill := uiCodeChip(c, attempt.Stage)
					if !attempt.StageAt.IsZero() {
						stagePill.Tooltip(fmt.Sprintf(m.Text("stageChangedAt"), attempt.StageAt.Local().Format("2006-01-02 15:04:05")))
					}
				}
				if !attempt.StartedAt.IsZero() {
					ui.Text(c, attempt.StartedAt.Local().Format("01-02 15:04")).FontSize(12).TextColor(pal.TextDim).NoWrap()
				}
				if durText != "" {
					ui.Text(c, durText).FontSize(12).Bold().TextColor(pal.TextDim).NoWrap()
				}
				if trigger := attemptTriggerText(m, attempt.Trigger); trigger != "" {
					ui.Text(c, trigger).FontSize(12).TextColor(pal.TextMuted).NoWrap()
				}
				if modelLine != "" {
					ui.Text(c, modelLine).FontSize(12).TextColor(pal.TextMuted).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
				}
				if attempt.Retry > 0 {
					ui.Text(c, fmt.Sprintf(m.Text("qRetryCount"), attempt.Retry)).FontSize(12).TextColor(pal.TextDim).NoWrap()
				}
				ui.Spacer(c)
				if attempt.LogDir != "" && m.OpenPath != nil {
					if uiButtonSmall(c, m.Text("openLog"), btnQuiet).Clicked() {
						if err := m.OpenPath(attempt.LogDir); err != nil {
							_ = m.record(err)
						}
					}
				}
				if repo != "" {
					if canCancel && attemptRunning(attempt) {
						if uiButtonSmall(c, m.Text("cancel"), btnDanger).Clicked() {
							m.Run(func(ctx context.Context) error { return m.Cancel(ctx, repo, number) })
						}
					} else if canRetry {
						if uiButtonSmall(c, m.Text("retry"), btnPrimary).Clicked() {
							m.runRetry(repo, number, attempt.ID)
						}
					}
				}
			})

			if attemptError(attempt) {
				ex := explainAttemptError(attempt)
				ui.Text(c, m.Text(ex.key)).FontSize(12).Bold().TextColor(pal.Danger).MaxLines(2).Ellipsis("...")
				if attempt.Error != "" {
					ui.Text(c, firstLine(m.attemptErrorText(attempt))).FontSize(12).TextColor(pal.TextMuted).MaxLines(1).Ellipsis("...")
				}
			}
			m.attemptPublication(c, attempt)
		})
}

func (m *Model) attemptPublication(c *ui.Context, attempt engine.AttemptView) {
	pal := pal(c)
	if attempt.Publish == nil {
		if showNoAutoPost(attempt) {
			ui.Text(c, m.Text("autoPostNone")).FontSize(12).TextColor(pal.TextMuted)
		}
		return
	}
	switch attempt.Publish.Status {
	case "posted":
		ui.Text(c, m.Text("autoPostPosted")).FontSize(12).Bold().TextColor(pal.Text)
	case "failed":
		label := "autoPostFailed"
		if attempt.Publish.Reconcile {
			label = "publicationOutcomeUnknown"
		}
		ui.Text(c, m.Text(label)).FontSize(12).Bold().TextColor(pal.Danger)
		if attempt.Publish.Error != "" {
			ui.Text(c, firstLine(attempt.Publish.Error)).FontSize(12).TextColor(pal.Danger)
		}
	case "skipped":
		ui.Text(c, m.Text("autoPostSkipped")).FontSize(12).TextColor(pal.TextMuted)
	case engine.PublicationDeferred:
		ui.Text(c, m.Text("autoPostDeferred")).FontSize(12).Bold().TextColor(pal.Warning)
	}
	if reason := m.publicationReasonText(attempt.Publish.Reason); reason != "" {
		ui.Text(c, reason).FontSize(12).TextColor(pal.TextMuted)
	}
	m.publicationTiming(c, attempt)
	for _, warning := range attempt.Publish.Warnings {
		ui.Text(c, warning).FontSize(12).TextColor(pal.Text)
	}
}

// attemptPublicationVisible reports whether attemptPublication renders any
// line for this attempt. A caller that only mounts the block when it has
// content uses this to avoid an empty focus target.
//
// Every branch of attemptPublication has a counterpart here: the deferred
// status carries only a structured reason and no warnings, so a record held
// back by a temporary hold still counts as visible. publicationReasonText
// returns a localized line for every non-empty reason, including a code
// neither layer knows, so a non-empty reason always renders.
func attemptPublicationVisible(attempt engine.AttemptView) bool {
	if attempt.Publish == nil {
		return showNoAutoPost(attempt)
	}
	switch attempt.Publish.Status {
	case "posted", "failed", "skipped", engine.PublicationDeferred:
		return true
	}
	return attempt.Publish.Reason != "" || len(attempt.Publish.Warnings) > 0
}

func showNoAutoPost(attempt engine.AttemptView) bool {
	return attempt.Trigger == policy.TriggerWatch && attemptDone(attempt) && attempt.Publish == nil
}

func (m *Model) draftView(c *ui.Context, item PRItem) {
	draft := item.Draft
	droppedSet := dropSet(m.draftDropList(draft))
	ui.Column(c).FillWidth().Gap(10).Children(func() {
		m.draftAutoPostNotice(c, item)
		m.assessmentCard(c, draft)
		m.findingsComposition(c, item)
		for _, f := range draft.Findings {
			f := f
			kept := isPostableKind(f.Kind) && !droppedSet[f.ID]
			m.findingCardForDraft(c, draft, f, kept, true)
		}

		m.rechecksAndButtons(c, item)
	})
}

func (m *Model) draftAutoPostNotice(c *ui.Context, item PRItem) {
	if !item.HasDraft || item.Summary.HasPublishIntent {
		return
	}
	status, reason, errText := item.Summary.PublishStatus, item.Summary.PublishReason, item.Summary.PublishError
	warnings := item.Summary.PublishWarnings
	for _, attempt := range m.detailAttemptsFor(item) {
		if attempt.DraftID != item.Summary.ID || attempt.Publish == nil {
			continue
		}
		status = attempt.Publish.Status
		reason = attempt.Publish.Reason
		errText = attempt.Publish.Error
		warnings = attempt.Publish.Warnings
		break
	}
	origin := item.DraftOrigin
	if origin == draftOriginUnknown || origin == draftOriginManual {
		return
	}
	if status == "posted" {
		return
	}
	reasonText := m.publicationReasonText(reason)
	errLine := ""
	if status == "failed" && strings.TrimSpace(errText) != "" {
		errLine = firstLine(errText)
	}
	if reasonText == "" && errLine == "" && len(warnings) == 0 && origin != draftOriginIncomplete {
		return
	}
	pal := pal(c)
	headingColor := pal.TextMuted
	if origin == draftOriginAutoFailed {
		headingColor = pal.Danger
	} else if origin == draftOriginIncomplete || origin == draftOriginDeferred {
		headingColor = pal.Warning
	}
	ui.Column(c).
		Key("autopost-notice:"+item.Summary.ID).
		FillWidth().
		Padding(10, 14, 10, 14).
		Gap(4).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			if label := m.draftOriginLabel(origin); label != "" {
				ui.Text(c, label).FontSize(12).Bold().TextColor(headingColor)
			}
			if reasonText != "" {
				ui.Text(c, reasonText).FontSize(12).TextColor(pal.Text)
			}
			if errLine != "" {
				ui.Text(c, errLine).FontSize(12).TextColor(pal.Danger)
			}
			for _, w := range warnings {
				if strings.TrimSpace(w) != "" {
					ui.Text(c, w).FontSize(12).TextColor(pal.TextMuted)
				}
			}
		})
}

func (m *Model) findingsComposition(c *ui.Context, item PRItem) {
	pal := pal(c)
	draft := item.Draft
	total := reviewFindingsCount(item)
	postable := findingPostableCount(draft.Findings)
	localOnly := total - postable
	if localOnly < 0 {
		localOnly = 0
	}
	ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Text(c, m.Text("findingsComposition")).FontSize(12).Bold().TextColor(pal.TextMuted)
		ui.Text(c, fmt.Sprintf(m.Text("findingsScope"), total, postable, localOnly)).FontSize(12).TextColor(pal.TextMuted)
	})
}

func (m *Model) draftBriefSummary(c *ui.Context, item PRItem) {
	pal := pal(c)
	ui.Text(c, fmt.Sprintf(m.Text("draftSummaryBrief"), reviewFindingsCount(item), item.Summary.PostableCount)).
		FontSize(12).TextColor(pal.TextMuted)
}

func (m *Model) draftLoadingView(c *ui.Context, item PRItem) {
	pal := pal(c)
	ui.Column(c).FillWidth().Gap(6).Children(func() {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			if m.WindowVisible() {
				ui.Spinner(c).Size(11, 11).TextColor(pal.Accent)
			}
			ui.Text(c, m.Text("draftLoading")).FontSize(12).TextColor(pal.TextDim)
		})
		m.draftBriefSummary(c, item)
	})
}

func (m *Model) assessmentVerdictBadge(c *ui.Context, verdict string) {
	switch strings.ToLower(strings.TrimSpace(verdict)) {
	case sink.VerdictApproved:
		uiBadge(c, m.Text("publishLabelApproved"), toneSuccess)
	case sink.VerdictNeedsDecision:
		uiBadge(c, m.Text("publishLabelDecision"), toneWarning)
	case sink.VerdictChangesRequested:
		uiBadge(c, m.Text("publishLabelChanges"), toneDanger)
	}
}

func directionExpandKey(draftID string) string {
	return "direction:" + draftID
}

func isLongAssessmentText(s string, width float32) bool {
	if strings.Contains(s, "\n") {
		return true
	}
	runes := utf8.RuneCountInString(s)
	if width < 1020 {
		return runes > 36
	}
	return runes > 60
}

func (m *Model) assessmentCard(c *ui.Context, draft store.Draft) {
	if draft.Assessment == nil {
		return
	}
	verdict := strings.ToLower(strings.TrimSpace(draft.Assessment.Verdict))
	hasVerdict := verdict == sink.VerdictApproved || verdict == sink.VerdictNeedsDecision || verdict == sink.VerdictChangesRequested
	summary := sink.SanitizeAssessmentSummaryText(draft.Assessment.Summary)
	direction := sink.SanitizeAssessmentDirectionText(draft.Assessment.Direction)
	if summary == "" && direction == "" && !hasVerdict {
		return
	}
	pal := pal(c)
	heading := m.Text("reviewSummary")
	if summary == "" && direction != "" {
		heading = m.Text("directionAssessment")
	}
	conflictCount := 0
	if verdict == sink.VerdictApproved {
		conflictCount = findingApprovalConflictCount(draft.Findings)
	}
	width, _ := c.Size()
	directionKey := directionExpandKey(draft.ID)
	directionLong := direction != "" && isLongAssessmentText(direction, width)
	open := m.IsExpanded(directionKey)
	if !directionLong {
		open = true
	}
	toggleDirection := func() {
		if !directionLong {
			return
		}
		label := "expand"
		if open {
			label = "collapse"
		}
		if uiButtonSmall(c, m.Text(label), btnQuiet).Clicked() {
			open = !open
		}
	}
	directionText := func() {
		text := ui.Text(c, direction).FontSize(13).LineHeight(1.45).TextColor(pal.Text)
		if directionLong && !open {
			text = text.MaxLines(1).Ellipsis("...").Tooltip(direction)
		}
	}
	ui.Column(c).
		Key("assessment:"+draft.ID).
		FillWidth().
		Padding(14, 16, 14, 16).
		Gap(8).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Text(c, heading).FontSize(13).Bold().TextColor(pal.Text)
				ui.Text(c, m.Text("modelSuggestion")).FontSize(12).TextColor(pal.TextMuted)
				m.assessmentVerdictBadge(c, draft.Assessment.Verdict)
				if summary == "" && direction != "" && directionLong {
					ui.Spacer(c)
					toggleDirection()
				}
			})
			if conflictCount > 0 {
				ui.Text(c, fmt.Sprintf(m.Text("verdictConflictApproved"), conflictCount)).
					FontSize(12).
					Bold().
					TextColor(pal.Warning)
			}
			if summary != "" {
				ui.Text(c, summary).
					FontSize(13).
					LineHeight(1.45).
					TextColor(pal.Text).
					MaxLines(1).
					Ellipsis("...").
					Tooltip(summary)
			}
			if direction != "" {
				if summary == "" {
					directionText()
				} else {
					ui.Column(c).
						FillWidth().
						Padding(10, 12, 10, 12).
						Background(pal.SurfaceMuted).
						Border(1, pal.Border).
						Gap(4).
						Children(func() {
							ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
								ui.Text(c, m.Text("directionAssessment")).FontSize(12).Bold().TextColor(pal.Accent)
								if directionLong {
									ui.Spacer(c)
									toggleDirection()
								}
							})
							directionText()
						})
				}
			}
		})
	if directionLong && open != m.IsExpanded(directionKey) {
		m.SetExpanded(directionKey, open)
	}
}

func (m *Model) severityText(severity finding.Severity) string {
	switch severity.Canonical() {
	case finding.SeverityCritical:
		return m.Text("severityCritical")
	case finding.SeverityError:
		return m.Text("severityError")
	case finding.SeverityWarning:
		return m.Text("severityWarning")
	case finding.SeverityInfo:
		return m.Text("severityInfo")
	default:
		return string(severity)
	}
}

func (m *Model) recheckStatusText(status string) string {
	switch status {
	case finding.RecheckResolved:
		return m.Text("recheckResolved")
	case finding.RecheckRebutted:
		return m.Text("recheckRebutted")
	case finding.RecheckOpen:
		return m.Text("recheckOpen")
	case finding.RecheckUnclear:
		return m.Text("recheckUnclear")
	default:
		return status
	}
}

func findingSeverityTone(severity finding.Severity) tone {
	switch severity.Canonical() {
	case finding.SeverityCritical, finding.SeverityError:
		return toneDanger
	case finding.SeverityWarning:
		return toneWarning
	case finding.SeverityInfo:
		return toneInfo
	default:
		return toneNeutral
	}
}

func findingExpandKey(draftID, findingID string) string {
	return "finding:" + draftID + ":" + findingID
}

// findingNarrowWidth moves the publish toggle onto the path row, keeping the
// two visible together inside the card. The split detail pane is already
// below 640 content width when the window is narrower than 1020.
func findingNarrowLayout(width float32) bool {
	return width < 1020
}

func (m *Model) findingCard(c *ui.Context, draftID string, f finding.Finding, kept, canManage bool) {
	draft, ok := m.fullDrafts[draftID]
	if !ok {
		draft = store.Draft{ID: draftID}
	}
	m.findingCardForDraft(c, draft, f, kept, canManage)
}

func (m *Model) findingCardForDraft(c *ui.Context, draft store.Draft, f finding.Finding, kept, canManage bool) {
	pal := pal(c)
	threshold := store.DraftInlineMinSeverity(draft, m.cfgBase)
	postable := isPostableKind(f.Kind)
	folded := kept && postable && f.Severity.Below(finding.Severity(threshold))
	cardBg := pal.Surface
	if !kept && postable {
		cardBg = pal.SurfaceMuted
	}
	key := findingExpandKey(draft.ID, f.ID)
	width, _ := c.Size()
	narrow := findingNarrowLayout(width)
	badges := func() {
		if f.Severity != "" {
			uiBadge(c, m.severityText(f.Severity), findingSeverityTone(f.Severity))
		}
		switch f.Kind {
		case finding.KindSecurity:
			uiBadge(c, m.Text("kindSecurity"), toneDanger)
		case finding.KindBug:
			if f.Severity == "" {
				uiBadge(c, m.Text("kindBug"), toneNeutral)
			}
		default:
			t := toneNeutral
			if f.Severity == "" {
				t = toneWarning
			}
			uiBadge(c, m.Text("investigate"), t).Tooltip(m.Text("investigateHint"))
		}
		if folded {
			uiBadge(c, m.Text("findingFolded"), toneNeutral).Tooltip(m.Text("findingFoldedHint"))
		}
	}
	action := func() {
		if !postable {
			uiBadge(c, m.Text("localOnly"), toneNeutral)
		} else if canManage {
			if ui.Checkbox(c, &kept, m.Text("publish")).Changed() {
				m.SetDropped(draft.ID, f.ID, !kept)
			}
		} else if !kept {
			uiBadge(c, m.Text("skippedBtn"), toneNeutral)
		}
	}
	title := func() {
		titleCol := pal.Text
		if !kept && postable {
			titleCol = pal.TextMuted
		}
		ui.Text(c, f.Title).FontSize(14).Bold().TextColor(titleCol).
			Grow(1).Shrink(1).Basis(0).MinWidth(0).MaxLines(2).Ellipsis("...").Tooltip(f.Title)
	}
	path := func() {
		if f.Path == "" {
			ui.Spacer(c)
			return
		}
		ref := fmt.Sprintf("%s:%d-%d", f.Path, f.StartLine, f.EndLine)
		ui.Text(c, ref).FontSize(12).Bold().TextColor(pal.Accent).
			Grow(1).Shrink(1).Basis(0).MinWidth(0).MaxLines(1).Ellipsis("...").Tooltip(ref)
	}

	ui.Column(c).
		Key(key).
		FillWidth().
		Padding(14, 16, 14, 16).
		Gap(8).
		Transition(uiShadowTransition).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, cardBg, pal.Border)
		}).
		Children(func() {
			if narrow {
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
					badges()
					title()
				})
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
					path()
					action()
				})
			} else {
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
					badges()
					title()
					action()
				})
				if f.Path != "" {
					ui.Row(c).FillWidth().Children(func() {
						path()
					})
				}
			}

			if f.Scenario == "" && len(f.Evidence) == 0 && f.Example == "" && f.Fix == "" {
				return
			}
			open := m.IsExpanded(key)
			cp := ui.CollapsibleBase(c, &open)
			cp.Trigger.
				AlignSelf(ui.Start).
				AlignItems(ui.Center).
				Gap(5).
				PaddingX(8).
				PaddingY(3).
				Background(pal.SurfaceMuted).
				Border(1, pal.Border).
				Cursor(ui.CursorPointer).
				Children(func() {
					uiChevron(c, 90*cp.Progress())
					ui.Text(c, m.Text("details")).FontSize(12).Bold().TextColor(pal.TextMuted)
				})

			cp.Panel(func() {
				ui.Column(c).
					FillWidth().
					Padding(12).
					Margin(6, 0, 0, 0).
					Background(pal.SurfaceMuted).
					Border(1, pal.Border).
					Gap(8).
					Children(func() {
						if f.Scenario != "" {
							m.findingDetailBlock(c, m.Text("scenario"), f.Scenario)
						}
						if len(f.Evidence) > 0 {
							ui.Column(c).FillWidth().Gap(4).Children(func() {
								ui.Text(c, m.Text("evidence")).FontSize(12).Bold().TextColor(pal.Accent)
								for _, ev := range f.Evidence {
									ui.Row(c).Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
										uiCodeChip(c, fmt.Sprintf("%s:%d-%d", ev.Path, ev.StartLine, ev.EndLine))
										if ev.Note != "" {
											ui.Text(c, ev.Note).FontSize(13).TextColor(pal.Text)
										}
									})
								}
							})
						}
						if f.Example != "" {
							m.findingDetailBlock(c, m.Text("example"), f.Example)
						}
						if f.Fix != "" {
							m.findingDetailBlock(c, m.Text("fixDirection"), f.Fix)
						}
					})
			}).FillWidth()

			if open != m.IsExpanded(key) {
				m.SetExpanded(key, open)
			}
		})
}

func (m *Model) findingDetailBlock(c *ui.Context, heading, body string) {
	pal := pal(c)
	ui.Column(c).FillWidth().Gap(3).Children(func() {
		ui.Text(c, heading).FontSize(12).Bold().TextColor(pal.TextMuted)
		ui.Text(c, body).FontSize(13).LineHeight(1.45).TextColor(pal.Text)
	})
}

func (m *Model) rechecksAndButtons(c *ui.Context, item PRItem) {
	pal := pal(c)
	draft := item.Draft
	if len(draft.Rechecks) > 0 {
		ui.Column(c).
			FillWidth().
			Padding(14).
			Gap(8).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawPanel(p, r, pal.Surface, pal.Border)
			}).
			Children(func() {
				ui.Text(c, m.Text("rechecks")).FontSize(12).Bold().TextColor(pal.Success)
				for _, recheck := range draft.Rechecks {
					rcTone := toneWarning
					if recheck.Status == finding.RecheckResolved || recheck.Status == finding.RecheckRebutted {
						rcTone = toneSuccess
					}
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
						uiBadge(c, m.recheckStatusText(recheck.Status), rcTone)
						ui.Text(c, strings.TrimSpace(recheck.Title+" "+recheck.Note)).FontSize(13).TextColor(pal.Text)
					})
				}
			})
	}

	if item.canRerunDraft() && item.hasCurrentHeadDraftWork() && item.View.Running == nil && !prQueuedOrRetrying(item.View) {
		m.manualActions(c, item, "rerun")
	}
	// Keep destructive actions outside the publish and rerun action row.
	ui.Row(c).FillWidth().Padding(8, 0, 0, 0).Children(func() {
		ui.Spacer(c)
		if uiButtonSmall(c, m.Text("discardDraft"), btnDanger).Disabled(m.isPostingDraft(draft.ID)).Clicked() {
			m.requestDiscard(draft)
		}
	})
}

func (m *Model) draftActions(c *ui.Context, item PRItem) {
	pal := pal(c)
	draft := item.Draft
	kept, total := m.postableCounts(draft)
	busy := m.isPostingDraft(draft.ID)
	ui.Row(c).Key("actions:"+draft.ID).FillWidth().Wrap().Shrink(0).AlignItems(ui.Center).Padding(10, 16, 10, 16).Gap(12).Background(pal.Surface).BorderWidth(1, 0, 0, 0).BorderColor(pal.Border).Children(func() {
		if kept == 0 {
			ui.Text(c, m.Text("draftSummaryOnly")).FontSize(13).TextColor(pal.TextMuted)
		}
		ui.Text(c, fmt.Sprintf(m.Text("draftWillPublish"), kept, total)).FontSize(13).TextColor(pal.TextMuted)
		if kept < total && uiButtonSmall(c, m.Text("draftSelectAll"), btnQuiet).Disabled(busy).Clicked() {
			m.SetAllDroppedExceptBugs(draft.ID, draft.Findings, false)
		}
		ui.Spacer(c)
		if uiButton(c, m.Text("draftPreviewPublish"), btnPrimary).Disabled(busy).Clicked() {
			m.Run(m.publishPreviewAction(draft.ID, ""))
		}
	})
}

func (m *Model) warningsView(c *ui.Context, draftID string, result runner.PostResult) {
	if len(result.Warnings) == 0 && result.ReviewID == 0 {
		return
	}
	pal := pal(c)
	ui.Column(c).
		Key("publish-feedback:" + draftID).
		FillWidth().
		Padding(14).
		Gap(6).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Danger)
		}).
		Children(func() {
			ui.Text(c, draftID).FontSize(12).TextColor(pal.TextDim)
			m.reviewReceiptLink(c, result.ReviewID, result.HTMLURL)
			if len(result.Warnings) != 0 {
				ui.Text(c, m.Text("warnings")).FontSize(13).Bold().TextColor(pal.Danger)
			}
			for _, warning := range result.Warnings {
				ui.Text(c, warning).FontSize(13).TextColor(pal.Text)
			}
		})
}

func (m *Model) reviewReceiptLink(c *ui.Context, id int64, url string) {
	if id == 0 {
		return
	}
	label := fmt.Sprintf("%s: #%d", m.Text("openGitHub"), id)
	if url != "" {
		ui.Link(c, label, url).FontSize(13)
	} else {
		ui.Text(c, label).FontSize(13)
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
	pal := pal(c)
	label := "confirmPublish"
	if confirm.intentID != "" {
		label = "reconcileDraft"
	}
	title := m.Text(label)
	if posting {
		if confirm.intentID != "" {
			title = m.Text("reconcilingDraft")
		} else {
			title = m.Text("publishingDraft")
		}
	}
	// The preview gets the remaining space; keep the panel and its actions
	// inside the usable window at both normal and scaled display sizes.
	width, height := c.Size()
	const margin = 16
	ui.DialogBase(c, &open, func(backdrop, panel ui.Element) {
		applyDialogChrome(backdrop, panel, pal)
		panel.
			Width(min(820, max(1, width-2*margin))).
			Height(min(600, max(1, height-2*margin)))

		padX, padY, bodyPad := float32(18), float32(14), float32(16)
		if width < 520 {
			padX, padY, bodyPad = 12, 10, 10
		}
		ui.Column(c).Fill().Children(func() {
			ui.Row(c).
				FillWidth().
				PaddingX(padX).
				PaddingY(padY).
				BorderWidth(0, 0, 1, 0).
				BorderColor(pal.Border).
				AlignItems(ui.Center).
				Gap(10).
				Shrink(0).
				Children(func() {
					ui.Text(c, title).FontSize(15).Bold().TextColor(pal.Text).Grow(1).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
				})

			ui.Column(c).Grow(1).MinHeight(0).Padding(bodyPad).Gap(8).Children(func() {
				if !posting && (width >= 520 || confirm.intentID != "") {
					hint := "publishPreviewHint"
					if confirm.intentID != "" {
						hint = "publishReconcileHint"
					}
					ui.Text(c, m.Text(hint)).FontSize(layoutMetaSize).TextColor(pal.TextMuted).FillWidth()
				}
				// The identity block binds the visible preview to one draft,
				// head, account and selection before anything is posted.
				ui.Column(c).
					FillWidth().
					Padding(10, 12).
					Gap(6).
					Background(pal.SurfaceMuted).
					Border(1, pal.Border).
					Shrink(0).
					Children(func() {
						ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Wrap().Children(func() {
							uiCodeChip(c, fmt.Sprintf("%s#%d", confirm.repo, confirm.number))
							uiCodeChip(c, fmt.Sprintf(m.Text("publishHead"), head))
							ui.Text(c, fmt.Sprintf(m.Text("keptCount"), confirm.kept, confirm.total)).FontSize(13).Bold().TextColor(pal.Text)
						})
						if confirm.login == "" {
							ui.Text(c, m.Text("publishIdentityUnavailable")).FontSize(13).TextColor(pal.Danger)
						} else {
							ui.Text(c, fmt.Sprintf(m.Text("publishVerifiedAccount"), "@"+confirm.login)).FontSize(13).Bold().TextColor(pal.Text)
						}
						idLine := fmt.Sprintf(m.Text("publishDraftID"), confirm.draftID)
						if confirm.intentID != "" {
							idLine += " · " + fmt.Sprintf(m.Text("publishIntentID"), confirm.intentID)
						}
						ui.Text(c, idLine).FontSize(12).TextColor(pal.TextDim).MaxLines(2).Ellipsis("...")
					})
				ui.Scroll(c).
					Grow(1).
					MinHeight(0).
					Background(pal.Canvas).
					Border(1, pal.BorderStrong).
					Children(func() {
						ui.Box(c).Padding(16).Children(func() {
							show := true
							if confirm.intentID != "" {
								key := "reconcile-preview:" + confirm.intentID
								show = m.IsExpanded(key)
								if uiDisclosure(c, m.Text("previousSubmissionContent"), show).Clicked() {
									show = !show
									m.SetExpanded(key, show)
								}
							}
							if show {
								ui.Text(c, confirm.preview).FontSize(13).LineHeight(1.45).TextColor(pal.Text)
							}
						})
					})

				if err := m.ActionError(); err != nil {
					ui.Text(c, m.formatActionError(err)).FontSize(13).Bold().TextColor(pal.Danger).MaxLines(2).Ellipsis("...")
				}
				id, url, warnings := m.publishDialogFeedback(confirm)
				m.reviewReceiptLink(c, id, url)
				if len(warnings) != 0 {
					ui.Column(c).FillWidth().Gap(4).Shrink(0).Children(func() {
						ui.Text(c, m.Text("warnings")).FontSize(12).Bold().TextColor(pal.Danger)
						for _, warning := range warnings {
							ui.Text(c, warning).FontSize(12).TextColor(pal.Text).MaxLines(2).Ellipsis("...")
						}
					})
				}

				ui.Row(c).Gap(10).AlignItems(ui.Center).Wrap().Shrink(0).Children(func() {
					ui.Spacer(c)
					if uiButton(c, m.Text("cancel"), btnSecondary).Disabled(posting && confirm.intentID == "").Clicked() {
						m.cancelPublish(confirm)
					}
					if uiButton(c, m.Text(label), btnPrimary).Disabled(posting).Clicked() {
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
	if m.repoAction != nil {
		m.repoActionDialog(c)
		return
	}
	reload := m.confirmReload
	if !reload && m.confirmAutoPost == nil {
		return
	}
	identity := m.autoPostState()
	if !reload && identity.enableDone && identity.enableErr == nil && identity.applied {
		m.confirmAutoPost = nil
		return
	}
	pal := pal(c)
	title, confirm := m.Text("cfgAutoPostConfirm"), m.Text("cfgAutoPostEnable")
	if identity.scope.apply {
		title, confirm = m.Text("discoveryConfirm"), m.Text("cfgApplyChanges")
	}
	if reload {
		title, confirm = m.Text("cfgReloadConfirm"), m.Text("cfgReloadDiscard")
	}
	open := true
	ui.DialogBase(c, &open, func(backdrop, panel ui.Element) {
		applyDialogChrome(backdrop, panel, pal)
		width, height := c.Size()
		panel.Width(min(590, max(1, width-32))).Height(min(505, max(1, height-32)))
		ui.Column(c).Fill().Padding(18).Gap(10).Children(func() {
			ui.Text(c, title).FontSize(15).Bold().TextColor(pal.Text)
			ui.Scroll(c).FillWidth().Grow(1).Children(func() {
				ui.Column(c).FillWidth().Padding(0, 12, 0, 0).Gap(8).Children(func() {
					switch {
					case reload:
						ui.Text(c, m.Text("cfgReloadWarning")).TextColor(pal.Text)
					case !identity.done:
						ui.Text(c, m.Text("cfgCheckingIdentity")).TextColor(pal.Text)
					case watchConflict(identity.previewErr):
						ui.Text(c, m.Text("discoveryConflict")).TextColor(pal.Danger)
					case identity.previewErr != nil:
						ui.Text(c, m.Text("discoveryPreviewError")).TextColor(pal.Danger)
						if !missingWatchRoute(identity.previewErr) {
							ui.Text(c, firstLine(identity.previewErr.Error())).TextColor(pal.Text)
						}
					default:
						if identity.scope.cfg.AnyAutoPostEnabled() {
							ui.Text(c, fmt.Sprintf(m.Text("discoveryPublishIdentity"), "@"+identity.login)).Bold().TextColor(pal.Warning)
						}
						m.scopeDetails(c, identity.scope)
						ui.Text(c, m.Text("cfgAutoPostExisting")).TextColor(pal.Text)
						switch {
						case identity.enabling:
							ui.Text(c, m.Text("cfgAutoPostSaving")).TextColor(pal.Text)
						case watchConflict(identity.enableErr):
							ui.Text(c, m.Text("discoveryConflict")).TextColor(pal.Danger)
						case identity.enableErr != nil:
							ui.Text(c, firstLine(identity.enableErr.Error())).TextColor(pal.Danger)
						case identity.enableDone:
							ui.Text(c, m.Text("cfgAutoPostNotSaved")).TextColor(pal.Danger)
						}
					}
				})
			})
			if !reload && (identity.previewErr != nil || identity.enableErr != nil) {
				ui.Text(c, m.Text("impactRetry")).FillWidth().Shrink(0).FontSize(13).TextColor(pal.Danger)
			}
			ui.Row(c).FillWidth().Wrap().Shrink(0).Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Spacer(c)
				if !identity.enabling && uiButton(c, m.Text("cancel"), btnSecondary).Clicked() {
					open = false
				}
				confirmVariant := btnPrimary
				if reload {
					confirmVariant = btnDangerSolid
				}
				if (reload || identity.login != "" && !identity.enabling && !identity.enableDone && identity.enableErr == nil) && uiButton(c, confirm, confirmVariant).Clicked() && open {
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
