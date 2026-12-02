package tray

import (
	"context"
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func badgeText(m *Model, badge Badge) string {
	switch badge {
	case BadgeRunning:
		return m.Text("running")
	case BadgeQueued:
		return m.Text("queued")
	case BadgePending:
		return m.Text("pending")
	case BadgeError:
		return m.Text("error")
	case BadgeManual:
		return m.Text("manual")
	}
	return ""
}

func selectedItem(m *Model) (PRItem, bool) {
	repo, number := m.Selection()
	groups := m.Groups()
	for _, group := range groups {
		for _, item := range group.Items {
			if item.Repo == repo && item.Number == number {
				return item, true
			}
		}
	}
	for _, group := range groups {
		if len(group.Items) > 0 {
			return group.Items[0], false
		}
	}
	return PRItem{}, false
}

func (m *Model) View(c *ui.Context) {
	status, _, _, _, lastErr, online := m.Snapshot()
	ui.Column(c).Fill().Padding(14).Gap(10).Children(func() {
		m.topBar(c, status, online, lastErr)
		ui.Divider(c)
		ui.Row(c).Grow(1).Gap(14).Children(func() {
			m.sidebar(c)
			m.detail(c)
		})
		m.publishDialog(c)
	})
}

func (m *Model) topBar(c *ui.Context, status api.Status, online bool, lastErr error) {
	ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
		if online {
			ui.Text(c, "Margo "+status.Version).Bold()
		} else {
			ui.Text(c, m.Text("serviceOffline")).Bold()
			if ui.Button(c, m.Text("startService")).Clicked() && m.StartService != nil {
				go m.StartService()
			}
		}
		ui.Text(c, fmt.Sprintf("%d/%d h, %d/%d d", status.Watch.Hour, status.Watch.HourLimit, status.Watch.Day, status.Watch.DayLimit))
		ui.Spacer(c)
		if lastErr != nil {
			ui.Text(c, firstLine(lastErr.Error())).TextColor(ui.Hex("#c62828"))
		}
		if err := m.ActionError(); err != nil {
			ui.Text(c, firstLine(err.Error())).TextColor(ui.Hex("#c62828"))
		}
		if m.Quit != nil && ui.Button(c, m.Text("quitTray")).Clicked() {
			m.Quit()
		}
		pauseLabel := m.Text("pause")
		if status.Paused {
			pauseLabel = m.Text("resume")
		}
		if ui.Button(c, pauseLabel).Clicked() {
			m.Run(func(ctx context.Context) error {
				if status.Paused {
					return m.Resume(ctx)
				}
				return m.Pause(ctx)
			})
		}
		if status.Jobs[store.JobStatusError] > 0 && ui.Button(c, m.Text("retryAll")).Clicked() {
			m.Run(m.RetryAll)
		}
	})
}

func (m *Model) sidebar(c *ui.Context) {
	ui.Column(c).Width(330).Gap(6).Children(func() {
		ui.Text(c, m.Text("pull requests")).Bold()
		groups := m.Groups()
		if len(groups) == 0 {
			ui.Text(c, m.Text("empty"))
			return
		}
		ui.Scroll(c).Grow(1).Children(func() {
			ui.Column(c).Gap(4).Children(func() {
				for _, group := range groups {
					ui.Text(c, group.Repo).Bold()
					for _, item := range group.Items {
						item := item
						label := fmt.Sprintf("#%d %s", item.Number, item.Title)
						if item.Title == "" {
							label = fmt.Sprintf("%s#%d", item.Repo, item.Number)
						}
						row := ui.ButtonBase(c).FillWidth().Padding(7).Radius(6).Children(func() {
							ui.Row(c).Gap(7).Children(func() {
								ui.Text(c, label)
								ui.Spacer(c)
								if text := badgeText(m, item.Badge); text != "" {
									ui.Badge(c, text)
								}
							})
						})
						if row.Clicked() {
							m.Select(item.Repo, item.Number)
						}
					}
				}
			})
		})
	})
}

func (m *Model) detail(c *ui.Context) {
	item, exact := selectedItem(m)
	if !exact && item.Repo != "" {
		m.Select(item.Repo, item.Number)
	}
	ui.Scroll(c).Grow(1).Children(func() {
		ui.Column(c).Gap(10).PaddingEnd(8).Children(func() {
			if item.Repo == "" {
				ui.Text(c, m.Text("empty"))
				return
			}
			ui.Row(c).Gap(8).Children(func() {
				ui.Text(c, fmt.Sprintf("%s#%d %s", item.Repo, item.Number, item.Title)).FontSize(20).Bold()
				if item.HTMLURL != "" {
					ui.Link(c, "GitHub", item.HTMLURL)
				}
			})
			if item.Author != "" {
				ui.Text(c, m.Text("author")+": "+item.Author)
			}
			m.jobList(c, item)
			if item.HasDraft {
				m.draftView(c, item)
			} else if item.Badge == BadgeManual {
				if ui.PrimaryButton(c, m.Text("manualTrigger")).Clicked() {
					m.Run(func(ctx context.Context) error { return m.Enqueue(ctx, item.Repo, item.Number) })
				}
			} else if ui.Button(c, m.Text("rerun")).Clicked() {
				m.Run(func(ctx context.Context) error { return m.Enqueue(ctx, item.Repo, item.Number) })
			}
			m.warningsView(c, item.Repo, item.Number)
		})
	})
}

func (m *Model) jobList(c *ui.Context, item PRItem) {
	if len(item.Jobs) == 0 {
		return
	}
	ui.Text(c, m.Text("jobs")).Bold()
	for _, job := range item.Jobs {
		job := job
		ui.Row(c).Gap(8).Children(func() {
			ui.Text(c, fmt.Sprintf("#%d %s/%s %s", job.ID, job.Kind, job.Status, job.Stage))
			if job.StartedAt != nil {
				ui.Text(c, job.StartedAt.Format("15:04:05"))
			}
			ui.Spacer(c)
			if job.Status == store.JobStatusError {
				if ui.Button(c, m.Text("retry")).Clicked() {
					m.Run(func(ctx context.Context) error { return m.RetryJob(ctx, job.ID) })
				}
				if ui.Button(c, m.Text("discard")).Clicked() {
					m.Run(func(ctx context.Context) error { return m.DiscardJob(ctx, job.ID) })
				}
			}
		})
		if job.Error != "" {
			ui.Text(c, firstLine(job.Error)).TextColor(ui.Hex("#c62828"))
		}
	}
}

func (m *Model) draftView(c *ui.Context, item PRItem) {
	draft := item.Draft
	ui.Divider(c)
	ui.Text(c, fmt.Sprintf("%s #%d", m.Text("pending"), item.Number)).Bold()
	if draft.FullReason != "" {
		ui.Text(c, m.Text("fullReview")+": "+draft.FullReason)
	}
	for _, f := range draft.Findings {
		f := f
		kept := true
		for _, dropped := range m.DropList(draft.ID) {
			if dropped == f.ID {
				kept = false
			}
		}
		label := fmt.Sprintf("%s [%s/%s] %s:%d-%d", f.Title, f.Kind, f.Severity, f.Path, f.StartLine, f.EndLine)
		if ui.Checkbox(c, &kept, label).Changed() {
			m.SetDropped(draft.ID, f.ID, !kept)
		}
		open := m.IsExpanded(f.ID)
		ui.Collapsible(c, m.Text("details"), &open, func() {
			ui.Column(c).Gap(4).PaddingStart(18).Children(func() {
				if f.Scenario != "" {
					ui.Text(c, f.Scenario)
				}
				for _, evidence := range f.Evidence {
					ui.Text(c, fmt.Sprintf("%s:%d-%d %s", evidence.Path, evidence.StartLine, evidence.EndLine, evidence.Note))
				}
				if f.Example != "" {
					ui.Text(c, f.Example)
				}
				if f.Fix != "" {
					ui.Text(c, f.Fix)
				}
			})
		})
		if open != m.IsExpanded(f.ID) {
			m.SetExpanded(f.ID, open)
		}
	}
	m.rechecksAndButtons(c, item)
}

func (m *Model) rechecksAndButtons(c *ui.Context, item PRItem) {
	draft := item.Draft
	if len(draft.Rechecks) > 0 {
		ui.Text(c, m.Text("rechecks")).Bold()
		for _, recheck := range draft.Rechecks {
			ui.Text(c, strings.TrimSpace(fmt.Sprintf("%s %s %s", recheck.Status, recheck.Title, recheck.Note)))
		}
	}
	ui.Row(c).Gap(8).Children(func() {
		if ui.PrimaryButton(c, m.Text("publish")).Clicked() {
			m.Run(func(ctx context.Context) error { return m.PreparePublish(ctx, draft.ID) })
		}
		if ui.Button(c, m.Text("discardDraft")).Clicked() {
			m.Run(func(ctx context.Context) error { return m.DiscardDraft(ctx, draft.ID) })
		}
		if ui.Button(c, m.Text("rerun")).Clicked() {
			m.Run(func(ctx context.Context) error { return m.Enqueue(ctx, item.Repo, item.Number) })
		}
	})
}

func (m *Model) warningsView(c *ui.Context, repo string, number int) {
	warnings := m.WarningsForPR(repo, number)
	if len(warnings) > 0 {
		ui.Text(c, m.Text("warnings")).Bold()
		for _, warning := range warnings {
			ui.Text(c, warning).TextColor(ui.Hex("#c62828"))
		}
	}
}

func (m *Model) publishDialog(c *ui.Context) {
	open, _, preview, _ := m.ConfirmState()
	if !open {
		return
	}
	ui.Modal(c, &open, func() {
		ui.Column(c).Width(780).Height(560).Padding(18).Gap(10).Children(func() {
			ui.Text(c, m.Text("confirmPublish")).FontSize(20).Bold()
			ui.Scroll(c).Grow(1).Children(func() {
				ui.Text(c, preview)
			})
			if err := m.ActionError(); err != nil {
				ui.Text(c, firstLine(err.Error())).TextColor(ui.Hex("#c62828"))
			}
			ui.Row(c).Gap(8).Children(func() {
				ui.Spacer(c)
				if ui.Button(c, m.Text("cancel")).Clicked() {
					m.CancelPublish()
				}
				if ui.PrimaryButton(c, m.Text("confirmPublish")).Clicked() {
					m.Run(m.ConfirmPublish)
				}
			})
		})
	})
	if !open {
		m.CancelPublish()
	}
}
