package tray

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
)

const batchPageSize = 10
const batchTimeLayout = "2006-01-02 15:04"

type batchFilterForm struct {
	preview, repo, stage, cause, from, until, expanded string
	filtersOpen                                        bool
}

func (m *Model) openBatch(review bool) {
	b := m.batchSnapshot()
	if b.Busy || b.Pending.BatchID != "" || b.Progress.BatchID != "" || b.Preview.ID != "" {
		m.showBatch(true)
		return
	}
	m.batchForm = batchFilterForm{}
	if review {
		m.Run(m.RetryAll)
		return
	}
	m.runBatchPreview(engine.BatchFilter{})
}

func (m *Model) runBatchPreview(f engine.BatchFilter) {
	m.Run(func(ctx context.Context) error { return m.previewBatch(ctx, f) })
}

func batchTime(s string) (time.Time, error) {
	if strings.TrimSpace(s) == "" {
		return time.Time{}, nil
	}
	return time.ParseInLocation(batchTimeLayout, strings.TrimSpace(s), time.Local)
}

func (m *Model) batchFilters(c *ui.Context, b batchRetryState) bool {
	colors := pal(c)
	f := &m.batchForm
	if f.preview != b.Preview.ID && !b.Busy {
		*f = batchFilterForm{preview: b.Preview.ID, repo: b.Filter.Repo, stage: b.Filter.Stage, cause: b.Filter.ErrorType, filtersOpen: f.filtersOpen}
		if !b.Filter.From.IsZero() {
			f.from = b.Filter.From.Local().Format(batchTimeLayout)
		}
		if !b.Filter.Until.IsZero() {
			f.until = b.Filter.Until.Local().Format(batchTimeLayout)
		}
	}
	if uiDisclosure(c, m.Text("batchAdvancedFilters"), f.filtersOpen).AlignSelf(ui.Start).Clicked() {
		f.filtersOpen = !f.filtersOpen
		c.Invalidate()
	}
	var active []string
	for _, field := range []struct{ key, value string }{
		{"batchRepo", b.Filter.Repo}, {"batchStage", b.Filter.Stage}, {"batchCause", b.Filter.ErrorType},
	} {
		if field.value != "" {
			active = append(active, m.Text(field.key)+": "+field.value)
		}
	}
	if !b.Filter.From.IsZero() {
		active = append(active, m.Text("batchFrom")+": "+b.Filter.From.Local().Format(batchTimeLayout))
	}
	if !b.Filter.Until.IsZero() {
		active = append(active, m.Text("batchUntil")+": "+b.Filter.Until.Local().Format(batchTimeLayout))
	}
	if !f.filtersOpen && len(active) > 0 {
		ui.Text(c, strings.Join(active, " · ")).FontSize(12).TextColor(colors.TextMuted)
	}
	if f.filtersOpen {
		ui.Row(c).FillWidth().Gap(8).Wrap().Children(func() {
			for _, field := range []struct {
				key, hint string
				value     *string
			}{
				{"batchRepo", "owner/repo", &f.repo}, {"batchFrom", "YYYY-MM-DD HH:MM", &f.from}, {"batchUntil", "YYYY-MM-DD HH:MM", &f.until}, {"batchStage", "prepare", &f.stage}, {"batchCause", "github_transient", &f.cause},
			} {
				ui.Column(c).Key(field.key).Width(188).Gap(4).Children(func() {
					ui.Text(c, m.Text(field.key)).FontSize(12).TextColor(colors.TextMuted)
					_ = ui.TextInputBase(c, field.value).FillWidth().Padding(8).Placeholder(field.hint).Background(colors.Surface).Radius(6).Border(1, colors.BorderStrong).FontSize(13).TextColor(colors.Text).Disabled(b.Busy).Changed()
				})
			}
		})
	}
	from, e1 := batchTime(f.from)
	until, e2 := batchTime(f.until)
	invalid := e1 != nil || e2 != nil || (!until.IsZero() && !from.Before(until))
	if invalid && f.filtersOpen {
		ui.Text(c, m.Text("batchTimeError")).FontSize(12).TextColor(colors.Danger)
	}
	if len(b.Filter.AttemptIDs) > 0 {
		ui.Text(c, fmt.Sprintf(m.Text("batchScope"), len(b.Filter.AttemptIDs))).FontSize(12).TextColor(colors.TextMuted)
	}
	next := engine.BatchFilter{Repo: strings.TrimSpace(f.repo), Stage: strings.TrimSpace(f.stage), ErrorType: strings.TrimSpace(f.cause), From: from, Until: until, AttemptIDs: b.Filter.AttemptIDs}
	var selected []string
	for _, item := range b.Preview.Items {
		if b.Selected[item.AttemptID] {
			selected = append(selected, item.AttemptID)
		}
	}
	partial := len(selected) < len(b.Preview.Items)
	if partial {
		next.AttemptIDs = selected
	}
	if f.filtersOpen {
		ui.Row(c).FillWidth().Gap(8).Wrap().Children(func() {
			if uiButtonSmall(c, m.Text("batchTransient"), btnSecondary).Disabled(b.Busy).Clicked() {
				f.cause = "github_transient"
				next.ErrorType = f.cause
				c.Invalidate()
			}
			if uiButtonSmall(c, m.Text("batchPreview"), btnSecondary).Disabled(b.Busy || invalid || (partial && len(selected) == 0)).Clicked() {
				m.runBatchPreview(next)
			}
		})
	}
	if next.ErrorType == "github_transient" && (f.filtersOpen || b.Filter.ErrorType == "github_transient") {
		ui.Text(c, m.Text("batchLegacy")).FontSize(12).TextColor(colors.TextMuted)
	}
	changed := invalid || next.Repo != b.Filter.Repo || next.Stage != b.Filter.Stage || next.ErrorType != b.Filter.ErrorType || !from.Equal(b.Filter.From) || !until.Equal(b.Filter.Until)
	if changed && b.Preview.ID != "" {
		ui.Text(c, m.Text("batchChanged")).FontSize(12).TextColor(colors.Warning)
	}
	return changed
}

func (m *Model) batchWait() string {
	m.mu.Lock()
	s := m.status
	m.mu.Unlock()
	wait := strings.TrimRight(m.Text("batchWait"), ".。")
	if s.Paused {
		wait += " · " + m.Text("batch_paused")
	}
	if s.Health == nil || s.Health.PollSummary == nil {
		return wait + " · " + m.Text("batchRateUnknown")
	}
	p := s.Health.PollSummary
	if !p.RateLimited {
		return wait + " · " + m.Text("batchRateOK")
	}
	wait += " · " + m.Text("batch_rate_limit")
	if p.RateLimitResetAt != nil {
		wait += " · " + p.RateLimitResetAt.Local().Format(batchTimeLayout)
	}
	return wait
}

func (m *Model) batchView(c *ui.Context, b batchRetryState) {
	colors := pal(c)
	progress := b.Progress.BatchID != ""
	pending := b.Pending.BatchID != ""
	ui.Column(c).Grow(1).MinHeight(0).FillWidth().Padding(12, 20).Gap(8).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, m.Text("batchRetry")).FontSize(17).Bold().TextColor(colors.Text)
			ui.Spacer(c)
			if b.Busy {
				ui.Text(c, m.Text("batchBusy")).FontSize(12).TextColor(colors.TextMuted)
			}
			if uiButtonSmall(c, m.Text("batchClose"), btnQuiet).Clicked() {
				m.showBatch(false)
				c.Invalidate()
			}
		})
		ui.Text(c, m.Text("batchDraft")).FontSize(13).Bold().TextColor(colors.Accent)
		if b.ErrorKey != "" {
			ui.Text(c, m.Text(b.ErrorKey)).FontSize(13).TextColor(colors.Danger)
		}
		ui.Scroll(c).Key(fmt.Sprintf("batch:%s:%s:%d", b.Preview.ID, b.Progress.BatchID, b.Page)).Grow(1).Children(func() {
			ui.Column(c).FillWidth().Padding(0, 8, 12, 0).Gap(10).Children(func() {
				items := b.Preview.Items
				changed := false
				if progress {
					items = b.Progress.Items
					m.batchReceipt(c, b)
				} else if pending && uiButtonSmall(c, m.Text("batchReplay"), btnPrimary).Disabled(b.Busy).Clicked() {
					m.Run(m.confirmBatch)
				}
				pages := max(1, (len(items)+batchPageSize-1)/batchPageSize)
				page := min(max(0, b.Page), pages-1)
				start := page * batchPageSize
				visible := items[start:min(start+batchPageSize, len(items))]
				if progress || pending || b.Preview.Verify > 0 {
					ui.Text(c, m.batchWait()).FontSize(12).TextColor(colors.TextMuted)
				}
				if !progress && !pending {
					m.batchPreviewSummary(c, b.Preview)
					changed = m.batchFilters(c, b)
				}
				editable := !progress && !pending && !b.Busy && !changed
				if !progress && !pending {
					m.batchSelection(c, b, visible, editable)
				}
				if pages > 1 {
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
						if uiButtonSmall(c, m.Text("batchPrev"), btnSecondary).Disabled(page == 0).Clicked() {
							m.setBatchPage(page - 1)
							c.Invalidate()
						}
						ui.Text(c, fmt.Sprintf("%d / %d", page+1, pages)).FontSize(13).TextColor(colors.Text)
						if uiButtonSmall(c, m.Text("batchNext"), btnSecondary).Disabled(page+1 == pages).Clicked() {
							m.setBatchPage(page + 1)
							c.Invalidate()
						}
					})
				}
				for _, i := range visible {
					m.batchRow(c, i, b.Selected[i.AttemptID], editable, !progress && !pending)
				}
			})
		})
	})
}

func (m *Model) batchPreviewSummary(c *ui.Context, p engine.BatchPreview) {
	if p.ID == "" {
		return
	}
	ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
		uiBadge(c, fmt.Sprintf(m.Text("batchReadyCount"), p.Retryable), toneAccent)
		if p.Verify > 0 {
			uiBadge(c, fmt.Sprintf(m.Text("batchVerifyCount"), p.Verify), toneWarning)
		}
		if skipped := len(p.Items) - p.Retryable - p.Verify; skipped > 0 {
			uiBadge(c, fmt.Sprintf(m.Text("batchSkippedCount"), skipped), toneNeutral)
		}
	})
}

func (m *Model) batchSelection(c *ui.Context, b batchRetryState, visible []engine.BatchItem, editable bool) {
	p := b.Preview
	colors := pal(c)
	var ids, pageIDs []string
	selectedIDs, runnable := b.selection()
	selected := len(selectedIDs)
	ready, verify := 0, 0
	for _, i := range p.Items {
		ids = append(ids, i.AttemptID)
		if b.Selected[i.AttemptID] {
			switch i.Status {
			case "ready":
				ready++
			case "verify":
				verify++
			}
		}
	}
	for _, i := range visible {
		pageIDs = append(pageIDs, i.AttemptID)
	}
	if p.ID != "" {
		ui.Row(c).FillWidth().Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
			ui.Text(c, fmt.Sprintf(m.Text("batchSelectionCounts"), selected, len(ids), ready)).FontSize(12).TextColor(colors.TextMuted)
			for _, a := range []struct {
				key string
				ids []string
				on  bool
			}{{"batchSelectPage", pageIDs, true}, {"batchSelectAll", ids, true}, {"batchClear", ids, false}} {
				if uiButtonSmall(c, m.Text(a.key), btnSecondary).Disabled(!editable || len(ids) == 0).Clicked() {
					m.toggleBatch(a.ids, a.on)
					c.Invalidate()
				}
			}
		})
	}
	if p.ID != "" && !runnable {
		key := "batchNoReady"
		if verify > 0 {
			key = "batchVerifyOnly"
		} else if p.Retryable > 0 {
			key = "batchChooseReady"
		}
		ui.Text(c, m.Text(key)).FontSize(12).TextColor(colors.TextMuted)
	}
	ui.Row(c).FillWidth().Gap(8).Wrap().Children(func() {
		if ready == 0 && verify > 0 {
			if uiButtonSmall(c, m.Text("batchCheckAgain"), btnSecondary).Disabled(!editable).Clicked() {
				filter := b.Filter
				if selected != len(ids) {
					filter.AttemptIDs = selectedIDs
				}
				m.runBatchPreview(filter)
			}
		}
		key := "batchConfirm"
		if selected != len(ids) || b.ErrorKey == "batchExpired" {
			key = "batchRepreview"
		}
		disabled := !editable || !runnable || b.ErrorKey == "batchUpgrade"
		variant := btnPrimary
		if disabled {
			variant = btnSecondary
		}
		if uiButtonSmall(c, m.Text(key), variant).Disabled(disabled).Clicked() {
			m.Run(m.confirmBatch)
		}
		if uiButtonSmall(c, m.Text("batchCancel"), btnQuiet).Disabled(b.Busy).Clicked() {
			m.cancelBatch()
			m.batchForm = batchFilterForm{}
			c.Invalidate()
		}
	})
}

func (m *Model) batchReceipt(c *ui.Context, b batchRetryState) {
	p := b.Progress
	counts := map[string]int{}
	for _, i := range p.Items {
		key := i.Status
		if key == "finished" && i.Reason != "" {
			key = i.Reason
		}
		counts[key]++
	}
	key := "batchProgress"
	if p.Done {
		key = "batchDone"
	}
	if p.Stopped {
		key = "batch_stopped"
	}
	ui.Text(c, m.Text(key)+" · "+p.BatchID).Bold().FontSize(14).TextColor(pal(c).Text)
	var parts []string
	for _, k := range []string{"deferred", "queued", "running", "succeeded", "failed", "timed_out", "error", "skipped", "stopped", "superseded", "interrupted", "finished"} {
		if counts[k] > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", m.Text("batch_"+k), counts[k]))
		}
	}
	ui.Text(c, strings.Join(parts, " · ")).FontSize(13).TextColor(pal(c).Text)
	ui.Row(c).FillWidth().Gap(8).Wrap().Children(func() {
		if p.Done {
			if uiButtonSmall(c, m.Text("batchNew"), btnSecondary).Clicked() {
				m.batchForm = batchFilterForm{}
				m.runBatchPreview(engine.BatchFilter{})
			}
			return
		}
		if uiButtonSmall(c, m.Text("batchRefresh"), btnSecondary).Disabled(b.Busy).Clicked() {
			m.Run(m.refreshBatch)
		}
		if uiButtonSmall(c, m.Text("batchStop"), btnDanger).Disabled(b.Busy || p.Stopped).Clicked() {
			m.Run(m.stopBatch)
		}
		if b.ErrorKey != "" {
			if uiButtonSmall(c, m.Text("batchNew"), btnQuiet).Disabled(b.Busy).Clicked() {
				m.abandonBatch()
				m.batchForm = batchFilterForm{}
				m.runBatchPreview(engine.BatchFilter{})
			}
		}
	})
}

func (m *Model) batchRow(c *ui.Context, i engine.BatchItem, checked, editable, preview bool) {
	colors := pal(c)
	ui.Column(c).Key("batch-item:"+i.AttemptID).FillWidth().Gap(5).Padding(10).Background(colors.Surface).Border(1, colors.Border).Radius(6).Children(func() {
		ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
			ref := i.Key.String()
			if preview {
				if ui.Checkbox(c, &checked, ref).Disabled(!editable).Changed() {
					m.toggleBatch([]string{i.AttemptID}, checked)
					c.Invalidate()
				}
			} else {
				ui.Text(c, ref).FontSize(13).Bold().TextColor(colors.Text)
			}
			ui.Text(c, i.Head[:min(8, len(i.Head))]).FontSize(12).TextColor(colors.TextMuted)
			label := m.Text("batch_" + i.Status)
			if i.Reason != "" && i.Reason != i.Status {
				reason := m.Text("batch_" + i.Reason)
				if reason == "" {
					reason = m.runReason(i.Reason)
				}
				if reason == "" {
					reason = firstLine(i.Reason)
				}
				label += " · " + reason
			}
			ui.Text(c, label).FontSize(13).TextColor(colors.Text)
			if uiButtonSmall(c, m.Text("batchDetails"), btnQuiet).Clicked() {
				if m.batchForm.expanded == i.AttemptID {
					m.batchForm.expanded = ""
				} else {
					m.batchForm.expanded = i.AttemptID
				}
				c.Invalidate()
			}
		})
		if m.batchForm.expanded == i.AttemptID {
			ui.Text(c, fmt.Sprintf(m.Text("batchSource"), i.Hits, i.AttemptID)).FontSize(12).TextColor(colors.TextMuted)
			p := i.Params
			value := func(v string) string {
				if v == "" {
					return m.Text("intensityDefault")
				}
				return v
			}
			scope := "batchIncremental"
			if p.Full {
				scope = "fullReview"
			}
			ui.Text(c, fmt.Sprintf(m.Text("batchParams"), value(p.Model), value(p.Effort), value(p.Plan), value(p.Timeout), value(p.Intensity), m.Text(scope))).FontSize(12).TextColor(colors.TextMuted)
		}
	})
}
