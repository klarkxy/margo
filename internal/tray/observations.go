package tray

import (
	"fmt"
	"slices"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// A scheduled budget check or identity verification needs no intervention.
// Retain the service reason in Active and All, and keep access problems,
// ambiguous publications, and waits without a schedule in the inbox.
func needsDecision(it PRItem) bool {
	return (api.ReviewState{State: string(it.Kind), Attention: string(it.Attention), Reason: it.Reason}).NeedsDecision(it.View)
}

type followSummary struct {
	running, waiting int
	buckets          [len(waitBuckets)]int
	next             time.Time
	example          string
}

func (s *Snapshot) autoFollow() followSummary {
	var out followSummary
	if !s.workbenchCurrent() {
		return out
	}
	for _, it := range s.Items {
		if it.Historical || s.isRemoved(it) || needsDecision(it) {
			continue
		}
		switch it.Kind {
		case kindRunning:
			out.running++
		case kindCI, kindQueued:
			out.waiting++
			if i := slices.Index(waitBuckets[:], waitBucketFor(it)); i >= 0 {
				out.buckets[i]++
			}
		default:
			continue
		}
		if cur := it.View.Current; cur != nil && !cur.NextAt.IsZero() && (out.next.IsZero() || cur.NextAt.Before(out.next)) {
			out.next = cur.NextAt
			out.example = it.Key
		}
	}
	return out
}

func (a *App) automaticFooter() {
	p := &a.prs
	summary := ui.NewMemo(func() followSummary {
		a.watch()
		if p.filter != prFilterAttention || p.query != "" || p.scope != "" || p.wait != "" {
			return followSummary{}
		}
		return a.snap.autoFollow()
	})
	ui.DynamicOn(summary.Get, func(v followSummary) {
		count := v.running + v.waiting
		if count == 0 {
			return
		}
		ui.Column().Style(fillW, s.Gap(sp1), s.Padding(sp2, sp3, sp3, sp3), s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider)).Children(func() {
			ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp2)).Children(func() {
				ui.Text(a.Tf("inbox.follow", count)).Style(grow1, s.FontWeight(s.Semibold))
				ghostButton(a.T("inbox.view"), func() {
					p.filter, p.filterChosen, p.scope, p.wait, p.scrollToSelected = prFilterActive, true, "", "", true
					a.bump()
				})
			})
			counts := map[waitBucket]int{}
			for i, b := range waitBuckets {
				counts[b] = v.buckets[i]
			}
			detail := a.waitingBreakdownText(counts)
			if v.running > 0 {
				prefix := fmt.Sprintf("%s %d", a.T("queue.running"), v.running)
				if detail != "" {
					prefix += " · "
				}
				detail = prefix + detail
			}
			muted(detail).Style(fillW, s.MaxLines(2)).Tooltip(detail)
			if v.example != "" && v.next.After(time.Now()) {
				muted(a.Tf("inbox.next", fmtClock(v.next), v.example)).Style(fillW, s.SingleLine(true)).Tooltip(v.example)
			}
		})
	})
}

// Only flag a definitely shadowed review/skip decision. Other fields in
// this rule can still supply a model or time limit.
func shadowedAction(routes []store.RouteConfig, index int) int {
	if index <= 0 || index >= len(routes) || routes[index].Action == "" {
		return -1
	}
	cur := routes[index]
	for i, earlier := range routes[:index] {
		if earlier.Action == "" {
			continue
		}
		if (len(earlier.Repos) == 0 || slices.Equal(earlier.Repos, cur.Repos)) &&
			(len(earlier.Who) == 0 || slices.Equal(earlier.Who, cur.Who)) &&
			(len(earlier.Authors) == 0 || slices.Equal(earlier.Authors, cur.Authors)) {
			return i
		}
	}
	return -1
}

func (a *App) usageHeadline(m api.Metrics) string {
	o := m.Observations
	if len(o.ModelFailures) > 0 {
		row := o.ModelFailures[0]
		return a.Tf("insight.model", row.Model, row.Count)
	}
	if len(o.Repeated) > 0 {
		row := o.Repeated[0]
		return a.Tf("insight.repeat", row.PR, row.Reviews, reportedTokens(row.Tokens, row.Reported > 0))
	}
	if c := o.Comparison; c != nil && c.PreviousTokens > 0 {
		delta := float64(c.Tokens)*float64(c.PreviousDays)/float64(c.PreviousTokens) - 1
		return a.Tf("insight.compare", c.Day.Format("01-02"), c.PreviousDays, fmt.Sprintf("%+.1f%%", delta*100))
	}
	if o.Timeouts >= 2 {
		return a.Tf("insight.timeout", o.Timeouts)
	}
	if len(m.ByRepo) > 0 && m.Usage.Total() > 0 && m.ByRepo[0].Usage.Total() > 0 {
		row := m.ByRepo[0]
		return a.Tf("insight.share", row.Repo, fmt.Sprintf("%.1f%%", 100*float64(row.Usage.Total())/float64(m.Usage.Total())))
	}
	return ""
}

func (a *App) usageObservations() {
	p := &a.usage
	ui.DynamicOn(func() *Snapshot {
		a.watch()
		if a.snap.MetricsErr != nil || !a.snap.showMetrics(metricWindows[clampFilter(p.rangeIdx, len(metricWindows))], time.Now()) {
			return nil
		}
		return a.snap
	}, func(snap *Snapshot) {
		if snap == nil {
			return
		}
		m := snap.Metrics
		o := m.Observations
		headline := a.usageHeadline(m)
		if headline == "" {
			switch {
			case o.Timeouts > 0:
				headline = a.Tf("insight.timeout", o.Timeouts)
			case m.ErrorJobs > 0 && o.ReportedFailures > 0:
				headline = a.Tf("insight.errors", m.ErrorJobs, o.Timeouts, o.ReportedFailures, reportedTokens(o.FailedTokens, true))
			case m.MissingUsageJobs > 0:
				headline = a.Tf("usage.missing", m.MissingUsageJobs)
			default:
				return
			}
		}
		ui.Column().Style(fillW, s.Gap(sp2), s.Padding(sp1, 0), s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider)).Children(func() {
			ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp2)).Children(func() {
				ui.Text(headline).Tooltip(headline).Style(grow1, s.MaxLines(2), s.TextColor(colAccentInk), s.FontWeight(s.Semibold))
				ghostButton(func() string {
					a.watch()
					if p.insights {
						return a.T("common.collapse")
					}
					return a.T("insight.details")
				}, func() { p.insights = !p.insights; a.bump() })
			})
			ui.Show(func() bool { a.watch(); return p.insights }, func() {
				ui.Column().Style(fillW, s.Gap(sp2)).Children(func() {
					if m.Usage.Total() > 0 {
						tokens := float64(m.Usage.Total())
						if len(m.ByRepo) > 0 {
							r := m.ByRepo[0]
							kv(a.T("usage.repos"), a.Tf("insight.share", r.Repo, fmt.Sprintf("%.1f%%", 100*float64(r.Usage.Total())/tokens)))
						}
						if len(m.ByModel) > 0 {
							r := m.ByModel[0]
							kv(a.T("usage.models"), a.Tf("insight.share", r.Model, fmt.Sprintf("%.1f%%", 100*float64(r.Usage.Total())/tokens)))
						}
					}
					if c := o.Comparison; c != nil && c.PreviousTokens > 0 {
						delta := float64(c.Tokens)*float64(c.PreviousDays)/float64(c.PreviousTokens) - 1
						muted(a.Tf("insight.compare", c.Day.Format("01-02"), c.PreviousDays, fmt.Sprintf("%+.1f%%", delta*100))).Style(fillW)
					}
					if m.ErrorJobs > 0 && (o.Timeouts > 0 || o.ReportedFailures > 0) {
						ui.Text(a.Tf("insight.errors", m.ErrorJobs, o.Timeouts, o.ReportedFailures, reportedTokens(o.FailedTokens, o.ReportedFailures > 0))).Style(fillW)
					}
					for _, r := range o.ModelFailures {
						ui.Text(a.Tf("insight.model", r.Model, r.Count)).Style(fillW)
					}
					for _, r := range o.Repeated {
						key, err := state.ParsePRKey(r.PR)
						if err != nil {
							continue
						}
						ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
							ui.Column().Style(grow1, s.Gap(sp1)).Children(func() {
								ui.Text(r.PR+"  ·  "+shortHead(r.Head)).Style(fillW, s.FontWeight(s.Semibold)).Selectable()
								muted(a.Tf("insight.revision", r.Reviews, r.Failed, r.Reported, reportedTokens(r.Tokens, r.Reported > 0))).Style(fillW)
							})
							actionButton(a.T("history.openPR"), func() { a.openPR(key.FullName(), key.Number) })
						})
					}
					if m.MissingUsageJobs > 0 {
						muted(a.Tf("usage.missing", m.MissingUsageJobs)).Style(fillW)
					}
					ui.Row().Style(fillW, s.Gap(sp2), s.Wrap(true)).Children(func() {
						if len(o.ModelFailures) > 0 {
							actionButton(a.T("failure.models"), func() { a.jumpSettings("models") })
						}
						if o.Timeouts > 0 {
							actionButton(a.T("field.timeout"), func() { a.jumpSettings("review") })
						}
						a.askButton(a.T("guide.reduce"), func() { a.openAssistant(a.T("guide.reduce")) })
					})
				})
			})
		})
	})
}
