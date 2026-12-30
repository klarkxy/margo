package tray

import (
	"fmt"
	"strings"
	"time"

	"github.com/ELY-Open-Source/CrychicUI/layout"
	"github.com/ELY-Open-Source/CrychicUI/navigation"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/assistant"
)

func (a *App) trialDialog() {
	ui.DynamicOn(func() *reviewTrial { a.watch(); return a.trial }, func(t *reviewTrial) {
		if t == nil {
			return
		}
		open := bindSignal(a, &t.open)
		ui.Watch(open.Get, func(v, prev bool) {
			if prev && !v && a.trial == t {
				t.open = false
				a.trial = nil
				a.bump()
			}
		})
		size := ui.Current().Size()
		ui.Dialog(open, func(panel ui.Element) {
			panel.Style(s.MaxWidth(710), s.Width(func() s.Length { return s.Px(min(690, size.Get().Width-60)) }))
			ui.Column().Style(fillW, s.Gap(sp3)).Children(func() {
				ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
					ui.Text(a.T("trial.title")).Style(s.FontSize(fsTitle), s.FontWeight(s.Bold))
					muted(t.key).Style(grow1, s.SingleLine(true)).Tooltip(t.key)
					plainIcon(a.T("common.close"), "x", func() { t.open = false; a.bump() }).Tooltip(a.T("common.close"))
				})
				a.trialScope(t)
				layout.ScrollArea(func() {
					ui.Column().Style(fillW, s.Gap(sp2), s.Padding(0, sp2, sp1, 0)).Children(func() {
						ui.Dynamic(func() {
							a.watch()
							if !a.currentTrial(t) {
								ui.Text(a.T("trial.stale")).Style(fillW, s.TextColor(colDangerInk))
								return
							}
							switch {
							case t.loading:
								muted(a.T("common.loading"))
							case t.errorText != "":
								ui.Text(t.errorText).Style(fillW, s.TextColor(colDangerInk))
							case len(t.examples) == 0:
								muted(a.T("trial.empty")).Style(fillW)
							case len(t.effects) > 0:
								a.trialResults(t)
							default:
								muted(a.T("trial.enter")).Style(fillW)
							}
							if t.mode == trialInspect && a.cfg.dirty() {
								a.collapsible("draft-changes", a.T("trial.changes"), &t.changesOpen, func() {
									a.showChanges(assistant.ConfigChanges(t.saved, t.original))
								})
							}
						})
					})
				}).Style(fillW, s.MaxHeight(func() s.Length { return s.Px(max(150, min(510, size.Get().Height-275))) }))
				ui.Dynamic(func() {
					a.watch()
					ui.Row().Style(fillW, s.Wrap(true), s.Gap(sp2), s.Align(s.Center), s.Justify(s.End)).Children(func() {
						ghostButton(a.T("common.close"), func() { t.open = false; a.bump() })
						switch t.mode {
						case trialInspect:
							if t.key != "" {
								a.askButton(a.T("repo.askAssistant"), func() {
									t.open = false
									a.askAt(assistant.Focus{Area: "review", PR: t.key, Head: t.head}, a.T("guide.effect"))
								})
							}
						case trialOnce:
							primaryButton(a.T("trial.checkRetry"), func() { a.acceptTrial(t) }).Disabled(!a.trialActionReady(t))
						default:
							primaryButton(a.T("guide.take"), func() { a.acceptTrial(t) }).Disabled(!a.trialActionReady(t))
						}
					})
				})
			})
		})
	})
}

func (a *App) trialScope(t *reviewTrial) {
	if t.key == "" {
		return
	}
	ui.DynamicOn(func() [3]bool { a.watch(); return [3]bool{t.baseReady, t.target.AttemptID != "", t.rule >= 0} }, func(opts [3]bool) {
		ui.Row().Style(fillW, s.Wrap(true), s.Gap(sp2), s.Align(s.Center)).Children(func() {
			var labels, modes []string
			for _, v := range []struct {
				mode, label string
				show        bool
			}{
				{trialInspect, "trial.effective", true}, {trialOnce, "trial.once", opts[0] && opts[1]}, {trialRepo, "trial.repo", opts[0]}, {trialRule, "trial.rule", opts[0] && opts[2]},
			} {
				if !v.show {
					continue
				}
				labels = append(labels, a.T(v.label))
				modes = append(modes, v.mode)
			}
			selection := bindValue(a, func() string {
				for i, k := range modes {
					if k == t.mode {
						return labels[i]
					}
				}
				return labels[0]
			})
			navigation.UnderlineTabs(a.T("trial.title"), labels, selection).OnChange(func() {
				for i, label := range labels {
					if label == selection.Peek() {
						a.chooseTrial(t, modes[i])
						return
					}
				}
			})
		})
	})
	ui.Show(func() bool { a.watch(); return t.mode != trialInspect }, func() {
		dur := bindSignal(a, &t.duration)
		ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp2)).Children(func() {
			ui.Text(a.T("field.timeout"))
			ui.TextInput(dur).Label(a.T("field.timeout")).Key("trial.duration").Placeholder(a.T("trial.duration")).Style(grow1, s.MaxWidth(225)).OnChange(func() {
				t.serial++
				t.duration = dur.Peek()
				t.errorText = ""
				t.loading = false
				t.effects = nil
				if !validPositiveTimeout(t.duration) {
					t.errorText = a.T("trial.invalid")
				}
				a.bump()
			})
			actionButton(a.T("trial.calculate"), func() { a.runTrial(t) }).Disabled(func() bool {
				a.watch()
				return t.loading || !a.currentTrial(t)
			})
			infoTip(a.T("field.duration"))
		})
	})
}

func (a *App) trialResults(t *reviewTrial) {
	row := t.effects[0]
	if t.mode == trialInspect {
		if a.cfg.dirty() {
			muted(a.T("trial.compare")).Style(fillW)
		} else {
			muted(a.T("trial.current")).Style(fillW)
		}
		if t.jobLimit != "" && t.key != "" {
			muted(a.Tf("trial.job", a.settingValue(settingOf(row.Before, "watch.job_timeout")))).Style(fillW)
		}
	} else if t.mode == trialOnce {
		muted(a.T("trial.temporary")).Style(fillW)
	} else if t.mode == trialRule && t.rule >= 0 {
		name := fallback(t.original.Routes[t.rule].Name, a.T("rule.unnamed"))
		ui.Text(a.Tf("trial.allMatches", name)).Style(fillW, s.TextColor(s.Palette.Warning))
	} else {
		muted(a.T("trial.fallback")).Style(fillW)
	}
	if !row.Unavailable && t.mode != trialInspect {
		st := settingOf(row.After, "timeout")
		if t.mode == trialRepo && t.rule >= 0 {
			ui.Text(a.Tf("trial.covered", a.settingOrigin(st), a.settingValue(st))).Style(fillW, s.TextColor(s.Palette.Warning), s.FontWeight(s.Semibold))
		}
		limit, _ := time.ParseDuration(settingOf(row.After, "watch.job_timeout").Value)
		d, _ := time.ParseDuration(st.Value)
		if limit > 0 && d >= limit {
			ui.Text(a.Tf("trial.bound", compactDuration(limit))).Style(fillW, s.TextColor(s.Palette.Warning))
		}
	}
	for i, r := range t.effects {
		ui.Column().Key(i).Style(fillW, s.Gap(sp1), s.Padding(sp2, 0), s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider)).Children(func() {
			if r.Unavailable {
				ui.Text(r.Ref).Style(fillW, s.FontWeight(s.Semibold))
				muted(a.T("trial.unavailable")).Style(fillW)
				return
			}
			ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
				ui.Text(r.Ref).Style(grow1, s.SingleLine(true), s.FontWeight(s.Semibold)).Tooltip(r.Ref)
				if t.mode != trialInspect {
					before, after := settingOf(r.Before, "timeout"), settingOf(r.After, "timeout")
					if i == 0 && t.mode == trialOnce {
						before.Value = t.onceBase
					}
					if a.settingValue(before) == a.settingValue(after) {
						muted(a.Tf("trial.same", a.settingValue(after)))
					} else {
						ui.Text(a.settingValue(before)+"  →  "+a.settingValue(after)).Style(s.TextColor(colAccentInk), s.FontWeight(s.Semibold))
					}
				}
			})
			if t.mode == trialInspect {
				a.ruleSummaryLine(r)
			} else {
				muted(a.settingOrigin(settingOf(r.After, "timeout"))).Style(fillW)
			}
			if settingOf(r.After, "review.decision").Value == "unknown" {
				ui.Text(a.T("trial.unknown")).Style(fillW, s.TextColor(s.Palette.Warning))
			}
			if i == 0 && t.mode == trialInspect {
				a.collapsible("effective-details", a.T("trial.sources"), &t.expanded, func() { a.ruleResults(r.After) })
			}
		})
	}
}

func (a *App) ruleSummaryLine(row api.RuleEffect) {
	keys := []string{"review.decision", "model", "intensity", "timeout", "review.auto_post"}
	mode := settingOf(row.After, "repo.watch_mode")
	if mode.Value == "exclude" || mode.Value == "unconfigured" || mode.Value == "config_conflict" {
		keys = []string{"repo.watch_mode", "model", "timeout"}
	}
	var labels []string
	for _, k := range keys {
		st := settingOf(row.After, k)
		if st.Value == "" {
			continue
		}
		v := a.settingValue(st)
		if k == "review.auto_post" {
			if st.Value == "true" {
				v = a.T("trial.auto")
			} else if st.Value == "false" {
				v = a.T("trial.local")
			}
		}
		labels = append(labels, v)
		if k == "review.decision" && (st.Value == "skip" || st.Value == "unknown") {
			break
		}
	}
	ui.Text(strings.Join(labels, "  ·  ")).Style(fillW).Selectable()
	for _, after := range row.After {
		before := settingOf(row.Before, after.Key)
		if after.Key == "review.rule" || after.Key == "repo.indices" {
			continue
		}
		beforeVal, afterVal := a.settingValue(before), a.settingValue(after)
		if before.Value == after.Value && beforeVal == afterVal {
			continue
		}
		text := fmt.Sprintf("%s   %s  →  %s", a.settingName(after.Key), beforeVal, afterVal)
		ui.Text(text).Style(fillW, s.FontSize(fsSmall), s.TextColor(colAccentInk)).Selectable()
	}
}
