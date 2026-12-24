package tray

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
)

func workerStateTone(s review.WorkerState) tone {
	switch s {
	case review.WorkerQueued:
		return toneWarning
	case review.WorkerTool, review.WorkerStreaming, review.WorkerThinking, review.WorkerRunning:
		return toneInfo
	case review.WorkerDone:
		return toneSuccess
	case review.WorkerFailed:
		return toneDanger
	default:
		return toneNeutral
	}
}

func (m *Model) workerStateLabel(s review.WorkerState) string {
	key := "workerState_" + string(s)
	if text := m.Text(key); text != key {
		return text
	}
	return string(s)
}

func (m *Model) liveAgeText(at time.Time, now time.Time) string {
	if at.IsZero() {
		return ""
	}
	d := now.Sub(at)
	if d < 2*time.Second {
		return m.Text("liveJustNow")
	}
	return fmt.Sprintf(m.Text("liveUpdatedAgo"), formatDurationSec(d.Seconds()))
}

func workerDurationText(w review.LiveWorker, now time.Time) string {
	if w.StartedAt.IsZero() {
		return ""
	}
	if !w.FinishedAt.IsZero() && w.FinishedAt.After(w.StartedAt) {
		return formatDurationSec(w.FinishedAt.Sub(w.StartedAt).Seconds())
	}
	if !now.Before(w.StartedAt) {
		return formatDurationSec(now.Sub(w.StartedAt).Seconds())
	}
	return ""
}

func fallbackLivePRs(prs []engine.PRView) []api.LivePR {
	var out []api.LivePR
	for _, pr := range prs {
		if pr.Running == nil {
			continue
		}
		out = append(out, api.LivePR{
			PR:        pr.Key.String(),
			Title:     pr.Title,
			AttemptID: pr.Running.ID,
			Stage:     pr.Running.Stage,
			Model:     pr.Running.Model,
			Trigger:   string(pr.Running.Trigger),
			StartedAt: pr.Running.StartedAt,
			StageAt:   pr.Running.StageAt,
		})
	}
	return out
}

func (m *Model) liveRunsPage(c *ui.Context, status api.Status, prs []engine.PRView, attempts []engine.AttemptView) {
	pal := pal(c)
	snap, freshness, unsupported := m.liveSnapshot()
	stream := m.workerStreamSnapshot()
	width, _ := c.Size()

	// Fall back gracefully to status + prs before the first /api/live reply or on older daemons.
	prRunning := snap.PRRunning
	prLimit := snap.PRConcurrency
	prReady := snap.PRReady
	pool := snap.Pool
	livePRs := snap.PRs
	if freshness.lastSuccess.IsZero() || unsupported {
		prRunning = status.Running
		prLimit = effectivePRConcurrency(status)
		prReady = status.Ready
		if status.Workers != nil {
			pool = *status.Workers
		}
		if len(livePRs) == 0 {
			livePRs = fallbackLivePRs(prs)
		}
	}
	if prLimit <= 0 {
		prLimit = effectivePRConcurrency(status)
	}

	overview := func() {
		ui.Scroll(c).Key("runs:live:overview").Grow(1).MinHeight(0).Background(pal.Canvas).Children(func() {
			ui.Column(c).FillWidth().Padding(20, 24, 24, 24).Gap(16).Transition(uiPanelTransition).Children(func() {
				if unsupported {
					ui.Text(c, m.Text("liveStreamUnsupported")).FontSize(12.5).TextColor(pal.Warning)
				} else if freshness.err != nil {
					ui.Text(c, firstLine(freshness.err.Error())).FontSize(12).TextColor(pal.Danger)
				}
				m.livePRCapacity(c, prRunning, prLimit, prReady)
				m.livePRSection(c, livePRs, prLimit, attempts)
				open := m.IsExpanded(liveWorkerDetailsKey)
				ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Gap(8).Children(func() {
					if uiDisclosure(c, m.Text("liveWorkerDetails"), open).Clicked() {
						m.SetExpanded(liveWorkerDetailsKey, !open)
						if open {
							m.liveFilterPR = ""
						}
					}
					if pool.Limit > 0 {
						ui.Text(c, fmt.Sprintf(m.Text("liveWorkerCount"), pool.Active, pool.Limit, pool.Waiting)).FontSize(12).TextColor(pal.TextMuted)
					}
				})
				if open {
					m.liveWorkerCapacity(c, pool)
					m.liveWorkersSection(c, snap.Workers, stream.workerID)
				}
			})
		})
	}

	if stream.workerID == "" {
		overview()
		return
	}

	if width < compactWidth {
		ui.Column(c).Fill().MinHeight(0).Background(pal.Canvas).Children(func() {
			ui.Row(c).FillWidth().Padding(10, 14, 0, 14).Children(func() {
				if uiButtonSmall(c, m.Text("backToList"), btnSecondary).Clicked() {
					m.closeWorkerStream()
				}
			})
			m.workerStreamPanel(c, stream, true)
		})
		return
	}

	if width >= 940 {
		ui.Row(c).Fill().Grow(1).MinHeight(0).Background(pal.Canvas).Children(func() {
			ui.Column(c).Grow(1).Basis(0).MinWidth(380).FillHeight().Children(overview)
			ui.Column(c).Width(min(max(380, width*0.44), 560)).Shrink(0).FillHeight().
				BorderWidth(0, 0, 0, 1).BorderColor(pal.Border).Children(func() {
				m.workerStreamPanel(c, stream, true)
			})
		})
		return
	}

	ui.Column(c).Fill().Grow(1).MinHeight(0).Background(pal.Canvas).Children(func() {
		ui.Column(c).Grow(1).Basis(0).MinHeight(180).FillWidth().Children(overview)
		ui.Column(c).Height(290).Shrink(0).FillWidth().
			BorderWidth(1, 0, 0, 0).BorderColor(pal.Border).Children(func() {
			m.workerStreamPanel(c, stream, true)
		})
	})
}

func (m *Model) livePRCapacity(c *ui.Context, prRunning, prLimit, prReady int) {
	pal := pal(c)
	prRatio := float32(0)
	if prLimit > 0 {
		prRatio = float32(prRunning) / float32(prLimit)
	}
	ui.Column(c).FillWidth().
		Padding(14, 16, 14, 16).
		Gap(8).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, m.Text("livePRLimitTitle")).FontSize(12).Bold().TextColor(pal.TextMuted)
				ui.Spacer(c)
				if uiButtonSmall(c, m.Text("navConfig"), btnQuiet).Clicked() {
					m.JumpToLimits()
				}
			})
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
				ui.Text(c, fmt.Sprintf("%d/%d", prRunning, prLimit)).FontSize(22).Bold().TextColor(pal.Text).
					ContentTransition(ui.ContentTransition{Numeric: true})
				uiMeter(c, prRatio, 100, 6)
			})
			ui.Text(c, fmt.Sprintf(m.Text("livePRLimitSub"), prReady)).FontSize(12).TextColor(pal.TextDim)
		})
}

const liveWorkerDetailsKey = "live:worker-details"

func (m *Model) liveWorkerCapacity(c *ui.Context, pool review.PoolSnapshot) {
	pal := pal(c)
	workerRatio := float32(0)
	if pool.Limit > 0 {
		workerRatio = float32(pool.Active) / float32(pool.Limit)
	}

	ui.Column(c).FillWidth().
		Padding(14, 16, 14, 16).
		Gap(8).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, m.Text("liveWorkerLimitTitle")).FontSize(12).Bold().TextColor(pal.TextMuted)
				ui.Spacer(c)
				if uiButtonSmall(c, m.Text("subModel"), btnQuiet).Clicked() {
					m.JumpToModelSettings()
				}
			})
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
				ui.Text(c, fmt.Sprintf("%d/%d", pool.Active, pool.Limit)).FontSize(22).Bold().TextColor(pal.Text).
					ContentTransition(ui.ContentTransition{Numeric: true})
				uiMeter(c, workerRatio, 100, 6)
			})
			ui.Text(c, fmt.Sprintf(m.Text("liveWorkerLimitSub"), pool.Waiting)).FontSize(12).TextColor(pal.TextDim)
			if len(pool.Buckets) == 0 {
				ui.Text(c, m.Text("liveWorkerBucketsNone")).FontSize(11.5).TextColor(pal.TextDim)
			} else {
				ui.Column(c).FillWidth().Gap(5).Padding(4, 0, 0, 0).Children(func() {
					for _, b := range pool.Buckets {
						ratio := float32(0)
						limitText := fmt.Sprintf("%d", b.Active)
						if b.Limit > 0 {
							ratio = float32(b.Active) / float32(b.Limit)
							limitText = fmt.Sprintf("%d/%d", b.Active, b.Limit)
						} else if pool.Limit > 0 {
							ratio = float32(b.Active) / float32(pool.Limit)
						}
						ui.Row(c).Key("bucket:" + b.Model).FillWidth().Gap(8).AlignItems(ui.Center).Tooltip(b.Model).Children(func() {
							ui.Text(c, shortModelName(b.Model)).FontSize(12).TextColor(pal.Text).
								Grow(1).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
							uiMeter(c, ratio, 56, 5)
							ui.Text(c, limitText).FontSize(12).Bold().TextColor(pal.TextMuted).NoWrap()
							if b.Waiting > 0 {
								uiBadge(c, fmt.Sprintf(m.Text("liveBucketWaiting"), b.Waiting), toneWarning)
							}
						})
					}
				})
			}
		})
}

func (m *Model) livePRSection(c *ui.Context, livePRs []api.LivePR, prLimit int, attempts []engine.AttemptView) {
	pal := pal(c)
	now := time.Now()
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		uiSectionHeader(c, m.Text("liveActivePRsTitle"), fmt.Sprintf("%d/%d", len(livePRs), prLimit))
		if len(livePRs) == 0 {
			ui.Column(c).FillWidth().Padding(14, 16, 14, 16).Draw(func(p *ui.Painter, r ui.Rect) {
				drawPanel(p, r, pal.Surface, pal.Border)
			}).Children(func() {
				ui.Text(c, m.Text("liveNoActivePRs")).FontSize(12.5).TextColor(pal.TextMuted)
			})
			return
		}
		for _, pr := range livePRs {
			pr := pr
			filtered := strings.EqualFold(m.liveFilterPR, pr.PR)
			row := ui.Column(c).
				Key("livepr:"+pr.AttemptID).
				FillWidth().
				Padding(10, 14, 10, 14).
				Gap(5).
				Transition(uiColorTransition)
			row.Draw(func(p *ui.Painter, r ui.Rect) {
				drawListRow(p, r, pal, row.Hovered(), filtered)
			}).Children(func() {
				ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
					if m.WindowVisible() {
						ui.Spinner(c).Size(11, 11).TextColor(pal.Info)
					}
					uiBadge(c, m.Text("running"), toneInfo)
					ui.Text(c, pr.PR).FontSize(13).Bold().TextColor(pal.Accent).NoWrap()
					if pr.Stage != "" {
						uiCodeChip(c, pr.Stage)
					}
					if pr.TotalWorkers > 0 {
						ui.Text(c, fmt.Sprintf(m.Text("liveWorkerSummary"), pr.ActiveWorkers, pr.WaitingWorkers)).
							FontSize(12).TextColor(pal.TextMuted).NoWrap()
					}
					if !pr.StartedAt.IsZero() && !now.Before(pr.StartedAt) {
						ui.Text(c, formatDurationSec(now.Sub(pr.StartedAt).Seconds())).FontSize(12).TextColor(pal.TextDim).NoWrap()
					}
					ui.Spacer(c)
					ui.Row(c).Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
						filterLabel := m.Text("liveFilterPR")
						if filtered {
							filterLabel = m.Text("liveFilterPRClear")
						}
						if uiButtonChoice(c, filterLabel, filtered).Clicked() {
							if filtered {
								m.liveFilterPR = ""
							} else {
								m.liveFilterPR = pr.PR
								m.SetExpanded(liveWorkerDetailsKey, true)
							}
						}
						if uiButtonSmall(c, m.Text("liveOpenDetail"), btnQuiet).Clicked() {
							m.openLiveAttemptDetail(pr, attempts)
						}
						if key, err := state.ParsePRKey(pr.PR); err == nil {
							if uiButtonSmall(c, m.Text("cancel"), btnDanger).Clicked() {
								m.Run(func(ctx context.Context) error { return m.Cancel(ctx, key.FullName(), key.Number) })
							}
						}
					})
				})
				if pr.Title != "" {
					ui.Text(c, pr.Title).FontSize(12.5).TextColor(pal.Text).MaxLines(1).Ellipsis("...")
				}
			})
		}
	})
}

func (m *Model) openLiveAttemptDetail(pr api.LivePR, attempts []engine.AttemptView) {
	m.runsTab, m.queueFilter = runsQueue, queueFilterAll
	for _, a := range attempts {
		if a.ID == pr.AttemptID {
			m.openJob(a)
			return
		}
	}
	m.openJob(engine.AttemptView{
		ID:        pr.AttemptID,
		PR:        pr.PR,
		Stage:     pr.Stage,
		StageAt:   pr.StageAt,
		StartedAt: pr.StartedAt,
		Model:     pr.Model,
	})
}

func (m *Model) liveWorkersSection(c *ui.Context, workers []review.LiveWorker, activeStreamID string) {
	pal := pal(c)
	var active, recent []review.LiveWorker
	for _, w := range workers {
		if m.liveFilterPR != "" && !strings.EqualFold(w.PR, m.liveFilterPR) {
			continue
		}
		if w.State.Terminal() {
			recent = append(recent, w)
		} else {
			active = append(active, w)
		}
	}
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(8).Children(func() {
			uiSectionHeader(c, m.Text("liveActiveWorkersTitle"), fmt.Sprint(len(active)))
			if m.liveFilterPR != "" {
				uiBadge(c, fmt.Sprintf(m.Text("liveFilteredByPR"), m.liveFilterPR), toneAccent)
				if uiButtonSmall(c, m.Text("liveFilterPRClear"), btnQuiet).Clicked() {
					m.liveFilterPR = ""
				}
			}
		})
		if len(active) == 0 {
			ui.Column(c).FillWidth().Padding(14, 16, 14, 16).Draw(func(p *ui.Painter, r ui.Rect) {
				drawPanel(p, r, pal.Surface, pal.Border)
			}).Children(func() {
				ui.Text(c, m.Text("liveNoActiveWorkers")).FontSize(12.5).TextColor(pal.TextMuted)
			})
		} else {
			for _, w := range active {
				m.liveWorkerRow(c, w, true, w.ID == activeStreamID)
			}
		}
		if len(recent) > 0 {
			ui.Column(c).FillWidth().Padding(6, 0, 0, 0).Gap(8).Children(func() {
				uiSectionHeader(c, m.Text("liveRecentWorkersTitle"), fmt.Sprint(len(recent)))
				for _, w := range recent {
					m.liveWorkerRow(c, w, true, w.ID == activeStreamID)
				}
			})
		}
	})
}

func (m *Model) liveWorkerRow(c *ui.Context, w review.LiveWorker, showPR bool, streaming bool) {
	pal := pal(c)
	now := time.Now()
	role := w.Name
	if w.Label != "" {
		role = w.Name + " · " + w.Label
	}
	row := ui.Column(c).
		Key("liveworker:"+w.ID).
		FillWidth().
		Padding(9, 12, 9, 12).
		Gap(5).
		Transition(uiColorTransition)
	row.Draw(func(p *ui.Painter, r ui.Rect) {
		drawListRow(p, r, pal, row.Hovered(), streaming)
	}).Children(func() {
		ui.Row(c).FillWidth().Wrap().Gap(7).AlignItems(ui.Center).Children(func() {
			if !w.State.Terminal() && w.State != review.WorkerQueued && m.WindowVisible() {
				ui.Spinner(c).Size(11, 11).TextColor(pal.Info)
			}
			uiBadge(c, m.workerStateLabel(w.State), workerStateTone(w.State))
			if showPR && w.PR != "" {
				ui.Text(c, w.PR).FontSize(12).Bold().TextColor(pal.Accent).NoWrap()
			}
			ui.Text(c, role).FontSize(12.5).Bold().TextColor(pal.Text).
				Grow(1).Shrink(1).MinWidth(80).MaxLines(1).Ellipsis("...").Tooltip(role)
			if w.Model != "" {
				uiCodeChip(c, shortModelName(w.Model)).Tooltip(w.Model)
			}
			if w.Spilled {
				uiBadge(c, m.Text("liveStreamOverflow"), toneWarning)
			}
			if w.Turn > 0 {
				ui.Text(c, fmt.Sprintf(m.Text("liveStreamTurn"), w.Turn)).FontSize(11.5).TextColor(pal.TextMuted).NoWrap()
			}
			btnLabel := m.Text("liveViewStream")
			btnStyle := btnSecondary
			if streaming {
				btnLabel = m.Text("liveCloseStream")
				btnStyle = btnPrimary
			}
			if uiButtonSmall(c, btnLabel, btnStyle).Clicked() {
				if streaming {
					m.closeWorkerStream()
				} else {
					m.openWorkerStream(w)
				}
			}
		})

		metaParts := make([]string, 0, 4)
		if w.LastActivity != "" {
			metaParts = append(metaParts, w.LastActivity)
		}
		if dur := workerDurationText(w, now); dur != "" {
			metaParts = append(metaParts, dur)
		}
		if !w.State.Terminal() {
			if age := m.liveAgeText(w.UpdatedAt, now); age != "" {
				metaParts = append(metaParts, age)
			}
		}
		if len(metaParts) > 0 {
			meta := strings.Join(metaParts, " · ")
			color := pal.TextDim
			if w.State == review.WorkerFailed {
				color = pal.Danger
			}
			ui.Text(c, meta).FontSize(12).TextColor(color).MaxLines(1).Ellipsis("...").Tooltip(meta)
		}
	})
}

func (m *Model) jobLiveWorkers(c *ui.Context, attempt engine.AttemptView) {
	workers := m.liveWorkersForAttempt(attempt.ID)
	stream := m.workerStreamSnapshot()
	streamBelongs := stream.worker != nil && stream.worker.AttemptID == attempt.ID
	running := attemptRunning(attempt)
	if !running && !streamBelongs {
		return
	}
	var active, finished []review.LiveWorker
	for _, w := range workers {
		if w.State.Terminal() {
			finished = append(finished, w)
		} else {
			active = append(active, w)
		}
	}
	if len(active) == 0 && len(finished) == 0 && !streamBelongs {
		return
	}
	jobPanel(c, m.Text("liveAttemptWorkers"), func() {
		revealKey := fmt.Sprintf("%s:%d", attempt.ID, stream.gen)
		revealStream := streamBelongs && m.streamInlineRevealKey != revealKey
		if revealStream {
			m.streamInlineRevealKey = revealKey
		}
		renderInlineStream := func() {
			panelWrap := ui.Column(c).Key("worker-stream-inline:" + stream.workerID).FillWidth().Height(320)
			if revealStream {
				panelWrap.ScrollIntoView()
			}
			panelWrap.Children(func() {
				m.workerStreamPanel(c, stream, false)
			})
		}

		renderedStream := false
		if len(active) == 0 && len(finished) == 0 {
			ui.Text(c, m.Text("liveNoActiveWorkers")).FontSize(12).TextColor(pal(c).TextMuted)
		} else {
			ui.Column(c).FillWidth().Gap(8).Children(func() {
				renderWorker := func(w review.LiveWorker) {
					streaming := stream.workerID == w.ID
					ui.Column(c).Key("jobworker:" + w.ID).FillWidth().Gap(4).Children(func() {
						m.liveWorkerRow(c, w, false, streaming)
						if streaming && streamBelongs {
							renderedStream = true
							renderInlineStream()
						}
					})
				}
				for _, w := range active {
					renderWorker(w)
				}
				for _, w := range finished {
					renderWorker(w)
				}
			})
		}
		if streamBelongs && !renderedStream {
			ui.Column(c).FillWidth().Padding(8, 0, 0, 0).Children(renderInlineStream)
		}
	})
}

func coalesceStreamEntries(entries []streamEntry, stepsOnly bool) []review.LiveStreamEntry {
	out := make([]review.LiveStreamEntry, 0, len(entries))
	for i := 0; i < len(entries); {
		entry := entries[i].LiveStreamEntry
		if stepsOnly && (entry.Kind == "reasoning" || entry.Kind == "text") {
			i++
			continue
		}
		if entry.Kind != "reasoning" && entry.Kind != "text" {
			out = append(out, entry)
			i++
			continue
		}
		j := i + 1
		total := len(entry.Text)
		for j < len(entries) && !entries[j].gapBefore && entries[j].Kind == entry.Kind && entries[j].Turn == entry.Turn {
			total += len(entries[j].Text)
			j++
		}
		if j > i+1 {
			var b strings.Builder
			b.Grow(total)
			for k := i; k < j; k++ {
				b.WriteString(entries[k].Text)
			}
			entry.Text = b.String()
			entry.At = entries[j-1].At
		}
		out = append(out, entry)
		i = j
	}
	return out
}

func (m *Model) workerStreamPanel(c *ui.Context, stream workerStreamView, fullPane bool) {
	pal := pal(c)
	if m.streamScrollGen != stream.gen {
		m.streamScrollGen = stream.gen
		m.streamScrollRev = stream.rev
		m.streamFollow = true
		m.streamPinned = true
		m.streamScrollLastY = 0
		m.streamScrollLastMaxY = 0
		m.streamScroll = ui.ScrollState{Y: math.MaxFloat32}
	} else {
		resizedWhileFollowing := m.streamFollow && !m.streamPinned &&
			m.streamScroll.MaxY != m.streamScrollLastMaxY &&
			m.streamScroll.Y == m.streamScrollLastY
		if m.streamScroll.Y >= m.streamScroll.MaxY {
			m.streamFollow = true
		} else if !resizedWhileFollowing {
			m.streamFollow = false
		}
		m.streamPinned = false
		revChanged := m.streamScrollRev != stream.rev
		m.streamScrollRev = stream.rev
		if m.streamFollow && (revChanged || m.streamScroll.Y < m.streamScroll.MaxY) {
			m.streamScroll.Y = math.MaxFloat32
			m.streamPinned = true
		} else {
			m.streamScrollLastY = m.streamScroll.Y
			m.streamScrollLastMaxY = m.streamScroll.MaxY
		}
	}

	w := stream.worker
	title := m.Text("liveStreamTitle")
	if w != nil {
		title = w.Name
		if w.Label != "" {
			title += " · " + w.Label
		}
	}
	container := ui.Column(c).Fill().MinHeight(0).Background(pal.Surface)
	if !fullPane {
		container.Border(1, pal.Border).Radius(8)
	}
	container.Children(func() {
		// Stream header bar
		ui.Column(c).FillWidth().Padding(10, 14, 10, 14).Gap(6).
			BorderWidth(0, 0, 1, 0).BorderColor(pal.Border).Shrink(0).Children(func() {
			ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
				if stream.loading && m.WindowVisible() {
					ui.Spinner(c).Size(12, 12).TextColor(pal.Info)
				} else if stream.connected && !stream.eof && stream.err == nil {
					uiStatusDot(c, pal.Info, m.WindowVisible())
				}
				if w != nil {
					uiBadge(c, m.workerStateLabel(w.State), workerStateTone(w.State))
					if w.PR != "" {
						ui.Text(c, w.PR).FontSize(12).Bold().TextColor(pal.Accent).NoWrap()
					}
				}
				ui.Text(c, title).FontSize(13).Bold().TextColor(pal.Text).
					Grow(1).Shrink(1).MinWidth(80).MaxLines(1).Ellipsis("...").Tooltip(title)
				if uiButtonSmall(c, m.Text("liveCloseStream"), btnQuiet).Clicked() {
					m.closeWorkerStream()
				}
			})
			ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
				if w != nil && w.Model != "" {
					uiCodeChip(c, shortModelName(w.Model)).Tooltip(w.Model)
				}
				if w != nil && w.Spilled {
					uiBadge(c, m.Text("liveStreamOverflow"), toneWarning)
				}
				if w != nil && w.Turn > 0 {
					ui.Text(c, fmt.Sprintf(m.Text("liveStreamTurn"), w.Turn)).FontSize(12).TextColor(pal.TextMuted).NoWrap()
				}
				switch {
				case stream.eof:
					uiBadge(c, m.Text("liveStreamEnded"), toneNeutral)
				case stream.connected && stream.err == nil:
					uiBadge(c, m.Text("liveStreamLive"), toneInfo)
				}
				ui.Spacer(c)
				if !m.streamFollow && m.streamScroll.MaxY > 0 {
					if uiButtonSmall(c, m.Text("liveStreamBottom"), btnQuiet).Clicked() {
						m.streamFollow = true
						m.streamPinned = true
						m.streamScroll.Y = math.MaxFloat32
					}
				}
				mode := 0
				if stream.stepsOnly {
					mode = 1
				}
				uiSegmentedCompact(c, &mode, []string{
					m.Text("liveStreamAll"),
					m.Text("liveStreamStepsOnly"),
				}, "worker-stream-mode")
				if (mode == 1) != stream.stepsOnly {
					m.setStreamStepsOnly(mode == 1)
				}
			})
		})

		// Scrollable event stream
		ui.Scroll(c).Key("worker-stream:" + stream.workerID).TrackScroll(&m.streamScroll).Grow(1).MinHeight(0).Background(pal.SurfaceMuted).Children(func() {
			ui.Column(c).FillWidth().Padding(12, 14, 16, 14).Gap(8).Children(func() {
				if stream.err != nil {
					ui.Text(c, firstLine(stream.err.Error())).FontSize(12.5).Bold().TextColor(pal.Danger)
				}
				if stream.loading && len(stream.entries) == 0 {
					ui.Text(c, m.Text("liveStreamConnecting")).FontSize(12.5).TextColor(pal.TextMuted)
					return
				}
				entries := coalesceStreamEntries(stream.entries, stream.stepsOnly)
				shown := 0
				for _, entry := range entries {
					if (entry.Kind == "reasoning" || entry.Kind == "text") && strings.TrimSpace(entry.Text) == "" {
						continue
					}
					m.workerStreamEntryRow(c, entry)
					shown++
				}
				if shown == 0 && stream.err == nil {
					ui.Text(c, m.Text("liveStreamEmpty")).FontSize(12.5).TextColor(pal.TextMuted)
				}
			})
		})
	})
}

func (m *Model) workerStreamEntryRow(c *ui.Context, entry review.LiveStreamEntry) {
	pal := pal(c)
	ts := ""
	if !entry.At.IsZero() {
		ts = entry.At.Local().Format("15:04:05")
	}
	switch entry.Kind {
	case "turn_start":
		ui.Row(c).Key(fmt.Sprintf("se:%d", entry.Seq)).FillWidth().Gap(8).AlignItems(ui.Center).Padding(4, 0, 2, 0).Children(func() {
			ui.Text(c, fmt.Sprintf(m.Text("liveStreamTurn"), entry.Turn)).FontSize(12).Bold().TextColor(pal.Accent).NoWrap()
			ui.Box(c).Grow(1).Height(1).Background(pal.Border)
			if ts != "" {
				ui.Text(c, ts).FontSize(11).TextColor(pal.TextDim).NoWrap()
			}
		})
	case "tool_start":
		ui.Row(c).Key(fmt.Sprintf("se:%d", entry.Seq)).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
			uiBadge(c, entry.Tool, toneInfo)
			if entry.ArgsSummary != "" {
				ui.Text(c, entry.ArgsSummary).FontSize(12).TextColor(pal.Text).
					Grow(1).Shrink(1).MinWidth(0).MaxLines(2).Ellipsis("...")
			}
			if ts != "" {
				ui.Text(c, ts).FontSize(11).TextColor(pal.TextDim).NoWrap()
			}
		})
	case "tool_done":
		t := toneSuccess
		if entry.IsError {
			t = toneDanger
		}
		ui.Column(c).Key(fmt.Sprintf("se:%d", entry.Seq)).FillWidth().Gap(3).Children(func() {
			ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
				uiBadge(c, entry.Tool, t)
				if entry.ArgsSummary != "" {
					ui.Text(c, entry.ArgsSummary).FontSize(12).TextColor(pal.TextMuted).
						Grow(1).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
				}
				if entry.DurationMs > 0 {
					ui.Text(c, fmt.Sprintf("%dms", entry.DurationMs)).FontSize(11.5).TextColor(pal.TextDim).NoWrap()
				}
			})
			if entry.IsError && entry.Text != "" {
				ui.Text(c, entry.Text).FontSize(12).TextColor(pal.Danger).MaxLines(3).Ellipsis("...")
			}
		})
	case "reasoning":
		ui.Column(c).Key(fmt.Sprintf("se:%d", entry.Seq)).FillWidth().
			Padding(6, 10, 6, 10).Gap(3).
			Background(pal.Surface).BorderWidth(0, 0, 0, 2).BorderColor(pal.BorderStrong).
			Children(func() {
				ui.Text(c, m.Text("liveStreamReasoning")).FontSize(11).Bold().TextColor(pal.TextDim)
				ui.Text(c, strings.TrimSpace(entry.Text)).FontSize(12).LineHeight(1.4).TextColor(pal.TextMuted)
			})
	case "text":
		ui.Column(c).Key(fmt.Sprintf("se:%d", entry.Seq)).FillWidth().
			Padding(7, 10, 7, 10).Gap(3).
			Background(pal.Surface).Border(1, pal.Border).Radius(6).
			Children(func() {
				ui.Text(c, m.Text("liveStreamOutput")).FontSize(11).Bold().TextColor(pal.Accent)
				ui.Text(c, strings.TrimSpace(entry.Text)).FontSize(12.5).LineHeight(1.45).TextColor(pal.Text)
			})
	case "turn_done":
		if entry.Text != "" {
			ui.Text(c, fmt.Sprintf("%s · %s", fmt.Sprintf(m.Text("liveStreamTurn"), entry.Turn), entry.Text)).
				Key(fmt.Sprintf("se:%d", entry.Seq)).FontSize(11.5).TextColor(pal.TextDim)
		}
	case "done":
		ui.Row(c).Key(fmt.Sprintf("se:%d", entry.Seq)).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			uiBadge(c, m.workerStateLabel(review.WorkerDone), toneSuccess)
			if ts != "" {
				ui.Text(c, ts).FontSize(11.5).TextColor(pal.TextDim)
			}
		})
	case "error":
		ui.Column(c).Key(fmt.Sprintf("se:%d", entry.Seq)).FillWidth().Gap(3).Children(func() {
			uiBadge(c, m.workerStateLabel(review.WorkerFailed), toneDanger)
			if entry.Text != "" {
				ui.Text(c, entry.Text).FontSize(12).TextColor(pal.Danger)
			}
		})
	default:
		if entry.Text != "" {
			ui.Row(c).Key(fmt.Sprintf("se:%d", entry.Seq)).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
				ui.Text(c, entry.Text).FontSize(12).TextColor(pal.TextMuted).Grow(1).Shrink(1).MinWidth(0)
				if ts != "" {
					ui.Text(c, ts).FontSize(11).TextColor(pal.TextDim).NoWrap()
				}
			})
		}
	}
}
