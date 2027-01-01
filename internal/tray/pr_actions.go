package tray

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	cuiChoice "github.com/ELY-Open-Source/CrychicUI/choice"
	"github.com/ELY-Open-Source/CrychicUI/layout"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

func (a *App) prActions(it PRItem, d *prDetails, menu *ui.Signal[bool]) {
	disabled := func() bool {
		a.watch()
		return !a.canAct() || a.isBusy("pr.action") || a.isBusy("pr.preview")
	}
	ui.Row().Style(fillW, s.Wrap(true), s.Gap(sp2), s.Align(s.Center)).Children(func() {
		showDiscard := false
		switch {
		case it.Attention == attnReconcile:
			primaryButton(a.T("pr.reconcile"), func() {
				a.askReview(it, "reconcile")
			}).Disabled(disabled)
		case it.Kind == kindRunning && (it.View.Publishing || it.Draft != nil && it.Draft.Posting):
			muted(a.T("stage.publishing"))
		case it.Kind == kindRunning || it.View.Request != nil:
			a.targetButtonDyn(actionButton(a.T("pr.stop"), func() {
				a.askReview(it, "stop")
			}), disabled)
		case it.Draft != nil && it.Draft.Status == store.DraftOpen && it.Kind != kindClosed:
			primaryButton(a.T("pr.publish"), func() {
				a.previewPublication(it, d)
			}).Disabled(func() bool {
				return disabled() || !a.snap.Status.Workbench || !d.readyToPost(it)
			})
			showDiscard = true
		case it.Kind == kindFailed && it.Attention == attnFailed:
			retry := func() { a.reviewAgain(it) }
			var retryButton ui.Element
			tune := isTimeout(it) && a.snap.Status.RulePreviews && a.configReady() && a.snap.workbenchCurrent()
			n, _ := a.repeatedReview(it, d)
			if tune && n >= 2 {
				primaryButton(a.T("trial.tune"), func() { a.openTrial(it, true) })
				retryButton = ghostButton(a.T("common.retry"), retry)
			} else {
				retryButton = primaryButton(a.T("common.retry"), retry)
				if tune {
					actionButton(a.T("trial.tune"), func() { a.openTrial(it, true) })
				}
			}
			a.targetButtonDyn(retryButton, func() bool {
				_, retryable := a.retryTarget(it)
				return disabled() || !retryable
			})
			if modelFailure(it.failureAttempt()) {
				actionButton(a.T("failure.models"), func() {
					a.jumpSettings("models")
				})
			}
		case it.Kind != kindClosed:
			actionButton(a.T("pr.review"), func() {
				a.reviewAgain(it)
			}).Disabled(disabled)
		}
		ghostButton(a.T("common.openGH"), func() {
			if a.OpenURL != nil && it.URL != "" {
				a.toastErr(a.OpenURL(it.URL))
			}
		}).Disabled(func() bool { return a.OpenURL == nil || it.URL == "" })
		type menuState struct{ busy, showTrial, canInspect, canRemove bool }
		ui.DynamicOn(func() menuState {
			return menuState{
				busy: disabled(), showTrial: a.snap.Status.RulePreviews && a.cfg.loaded,
				canInspect: a.configReady() && a.snap.workbenchCurrent(), canRemove: a.canRemove(),
			}
		}, func(state menuState) {
			var actions []secondaryAction
			if state.showTrial {
				actions = append(actions, secondaryAction{label: a.T("trial.effective"), disabled: !state.canInspect, run: func() {
					if a.configReady() && a.snap.workbenchCurrent() && a.prs.detail == d {
						a.openTrial(it, false)
					}
				}})
			}
			if showDiscard {
				actions = append(actions, secondaryAction{label: a.T("pr.discard"), danger: true, disabled: state.busy, run: func() {
					if !disabled() && a.prs.detail == d {
						a.askReview(it, "discard")
					}
				}})
			}
			actions = append(actions, secondaryAction{label: a.T("remove.action"), danger: true, disabled: !state.canRemove, run: func() {
				if a.canRemove() && a.prs.detail == d {
					a.askRemoval([]PRItem{it}, false)
				}
			}})
			a.moreActions(menu, actions)
		})
	})
}

func (a *App) reviewAgain(it PRItem) {
	m := manualForm{open: true, repo: it.Repo, number: strconv.Itoa(it.Number)}
	// Failed attempts never fall back to an unpinned manual submission.
	if it.Attention == attnFailed {
		target, ok := a.retryTarget(it)
		if !ok {
			return
		}
		at := it.failureAttempt()
		m.retryID, m.lastAttemptID, m.head, m.account = target.AttemptID, target.LastAttemptID, target.Head, target.Account
		if at.Params != nil {
			m.params = *at.Params
			m.params.Fresh = false
		}
	}
	m.advanced = m.hasAdvancedParams()
	a.prs.manual = m
	a.bump()
}

func pastedPR(text string) (string, int, bool) {
	owner, repo, number, err := gh.ParseRef(strings.TrimSpace(text))
	if err != nil || !store.ValidRepoName(owner+"/"+repo) {
		return "", 0, false
	}
	return owner + "/" + repo, number, true
}

func (a *App) manualDialog() {
	m := &a.prs.manual
	openSig := bindSignal(a, &m.open)
	ui.Watch(openSig.Get, func(v, prev bool) {
		if v && !prev {
			if want := m.hasAdvancedParams(); m.advanced != want {
				m.advanced = want
				a.bump()
			}
		} else if !v && prev && m.open {
			m.open = false
			a.bump()
		}
	})
	repoSig := bindSignal(a, &m.repo)
	numSig := bindSignal(a, &m.number)
	fullSig := bindSignal(a, &m.params.Full)
	freshSig := bindSignal(a, &m.params.Fresh)
	namesMemo := ui.NewMemoFunc(func() []string {
		a.watch()
		names := []string{}
		for _, r := range a.snap.Inventory.Repos {
			if r.InScope {
				names = append(names, r.Name)
			}
		}
		return names
	}, slices.Equal)

	resolveTarget := func() (repo string, num int, pasted bool, numberErr error) {
		if m.retryID == "" {
			repo, num, pasted = pastedPR(m.repo)
		}
		if !pasted {
			repo = strings.TrimSpace(m.repo)
			num, numberErr = strconv.Atoi(strings.TrimSpace(m.number))
		}
		return
	}

	size := ui.Current().Size()
	ui.Dialog(openSig, func(panel ui.Element) {
		panel.Style(
			s.MaxWidth(func() s.Length { return s.Px(min(max(320, size.Get().Width-48), 560)) }),
			s.MaxHeight(func() s.Length { return s.Px(max(280, size.Get().Height-48)) }),
		)
		ui.Column().Style(
			s.Width(func() s.Length { return s.Px(min(495, max(320, size.Get().Width-96))) }),
			s.Gap(sp3),
		).Children(func() {
			ui.Text(a.T("pr.manual")).Style(s.FontSize(fsTitle), s.FontWeight(s.Bold), s.TextColor(s.Palette.Text))
			ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Disabled(func() bool {
				a.watch()
				return m.retryID != ""
			}).Children(func() {
				ui.Combobox(repoSig, namesMemo).Placeholder(a.T("pr.paste")).Label(a.T("nav.repos")).
					Style(grow1).OnChange(func() {
					m.repo = repoSig.Peek()
					a.bump()
				})
				ui.Show(func() bool {
					a.watch()
					_, _, pasted, _ := resolveTarget()
					return !pasted
				}, func() {
					ui.Row().Style(s.Gap(sp2), s.Align(s.Center)).Children(func() {
						ui.Text("#")
						ui.TextInput(numSig).Placeholder("123").Label(a.T("pr.number")).
							Style(s.Width(100)).OnChange(func() {
							m.number = numSig.Peek()
							a.bump()
						})
					})
				})
			})
			ui.Show(func() bool {
				a.watch()
				_, _, pasted, _ := resolveTarget()
				return pasted
			}, func() {
				chip(func() string {
					a.watch()
					repo, num, pasted, _ := resolveTarget()
					if !pasted {
						return ""
					}
					return prRef(repo, num)
				}, toneInfo).Style(s.AlignSelf(s.Start))
			}, func() {
				ui.Show(func() bool {
					a.watch()
					return m.retryID == ""
				}, func() {
					muted(a.T("pr.pasteHint")).Style(fillW)
				})
			})
			layout.ScrollArea(func() {
				ui.Column().Style(fillW, s.Gap(sp2), s.Padding(0, sp2, 0, 0)).Children(func() {
					fieldRow(a.T("pr.model"), "", func() {
						// A previous manual selection may differ from the rule for this request.
						a.modelPicker("manual.model", &m.params.Model, a.T("manual.followRules"))
					})
					effortField(a, &m.params.Effort, a.cfg.base.Effort)
					optText(a, "manual.timeout", a.T("field.timeout"), a.T("pr.timeoutHint"), &m.params.Timeout, "")
					ui.Show(func() bool { a.watch(); return !validManualTimeout(m.params.Timeout) }, func() {
						ui.Text(a.T("pr.timeoutInvalid")).Style(fillW, s.TextColor(colDangerInk))
					})
					cuiChoice.Check(a.T("pr.full"), fullSig).OnChange(func() {
						m.params.Full = fullSig.Peek()
						a.bump()
					})
					cuiChoice.Check(a.T("pr.fresh"), freshSig).OnChange(func() {
						m.params.Fresh = freshSig.Peek()
						a.bump()
					})
					a.collapsible("manual-options", a.T("set.advanced"), &m.advanced, func() {
						intensityField(a, &m.params.Intensity, "")
						planField(a, &m.params.Plan, "")
						optChoice(a, a.T("set.backend"), a.T("set.backendHelp"), &m.params.FSBackend, a.choices("local", "git-tree", "layerfs"), fallback(a.cfg.base.FS.Backend, store.DefaultFSBackend))
					})
				})
			}).Style(fillW, s.MaxHeight(func() s.Length { return s.Px(max(154, size.Get().Height-300)) }))
			ui.Show(func() bool {
				a.watch()
				return m.retryID != ""
			}, func() {
				ui.Show(func() bool {
					a.watch()
					repo, num, _, _ := resolveTarget()
					return !a.retryCurrent(*m, repo, num)
				}, func() {
					ui.Text(a.T("pr.changed")).Style(s.TextColor(colDangerInk))
				}, func() {
					muted(a.T("pr.retryLocal")).Style(fillW)
				})
			})
			a.dialogButtons(&m.open, a.T("pr.start"), func() bool {
				repo, num, _, numberErr := resolveTarget()
				ok := store.ValidRepoName(repo) && numberErr == nil && num > 0 && a.canAct()
				if m.retryID != "" && !a.retryCurrent(*m, repo, num) {
					ok = false
				}
				return ok && validManualTimeout(m.params.Timeout) && !a.isBusy("pr.action")
			}, false, func() {
				repo, num, _, _ := resolveTarget()
				a.submitReview(*m, repo, num)
			})
		})
	})
}

func validManualTimeout(s string) bool {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return true
	}
	d, err := time.ParseDuration(raw)
	return err == nil && d >= 0
}

func validPositiveTimeout(s string) bool {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return true
	}
	d, err := time.ParseDuration(raw)
	return err == nil && d > 0
}

func (a *App) askReview(it PRItem, action string) {
	dialog := reviewDialog{open: true, action: action, key: it.Key, head: it.View.Head, identity: a.identity(), revision: a.snap.Config.Revision}
	if it.View.Request != nil {
		dialog.requestID = it.View.Request.ID
	}
	if it.View.Running != nil {
		dialog.attemptID = it.View.Running.ID
	}
	if it.Draft != nil && action != "stop" {
		dialog.id, dialog.intent, dialog.draftHead = it.Draft.ID, it.Draft.PublishIntentID, it.Draft.HeadSHA
	}
	a.prs.dialog = dialog
	a.bump()
}

func (a *App) openHistorical(id, key string) {
	var result api.DraftReview
	legacy, account := !a.snap.Status.Workbench, a.identity()
	a.query("pr.preview", func(ctx context.Context) error {
		if !legacy {
			var err error
			result, err = a.client.DraftReview(ctx, id, nil)
			// A non-nil list, including [], identifies reviews with complete
			// recheck and partial-receipt metadata.
			if err != nil || result.PendingRecheckIDs != nil {
				return err
			}
		}
		d, body, err := a.client.DraftPreview(ctx, id, nil)
		if err != nil {
			return err
		}
		if d.ID != id {
			return store.ErrDraftNotFound
		}
		if legacy {
			result = api.DraftReview{Owner: d.Owner, Repo: d.Repo, Number: d.Number, HeadSHA: d.HeadSHA, Body: body}
		} else if result.HeadSHA != d.HeadSHA || prKey(result.Owner+"/"+result.Repo, result.Number) != prKey(d.Owner+"/"+d.Repo, d.Number) {
			return store.ErrDraftNotFound
		}
		result.Rechecks, result.Incomplete = d.ReviewRechecks(), coverageIncomplete(d)
		result.PendingRechecks, result.PendingRecheckIDs = len(d.PendingRechecks), d.PendingRechecks
		if d.Posted != nil && d.Posted.Partial {
			result.Partial, result.PlannedVerdict = true, d.Posted.Verdict
		}
		return nil
	}, func(err error) {
		if err != nil {
			a.toastErr(err)
			return
		}
		if a.identity() == account && a.prs.selected == key && key == prKey(result.Owner+"/"+result.Repo, result.Number) {
			a.prs.dialog = reviewDialog{open: true, action: "older", key: key, preview: result, head: result.HeadSHA}
		}
	})
}

func (a *App) previewPublication(it PRItem, d *prDetails) {
	a.askReview(it, "publish")
	q := a.prs.dialog
	a.prs.dialog.open = false
	q.detail = d
	q.drops = d.drops()
	a.query("pr.preview", func(ctx context.Context) error {
		var err error
		q.preview, err = a.client.DraftReview(ctx, q.id, q.drops)
		return err
	}, func(err error) {
		if err != nil {
			a.toastErr(err)
			return
		}
		if !a.reviewValid(q) {
			a.toast(a.T("pr.changed"))
			return
		}
		delete(a.prs.receipts, q.key)
		a.prs.dialog = q
	})
}

func (a *App) reviewValid(q reviewDialog) bool {
	it, ok := a.selectedPR()
	if !ok || a.snap.isRemoved(it) || it.Key != q.key || it.View.Head != q.head || a.identity() != q.identity || a.snap.Config.Revision != q.revision || !a.canAct() {
		return false
	}
	if q.action == "stop" {
		if !a.snap.Status.TargetedActions || Page(a.page) != PagePRs || it.View.Publishing || it.Draft != nil && it.Draft.Posting ||
			(q.requestID == "" && q.attemptID == "") {
			return false
		}
		req, running := it.View.Request, it.View.Running
		return (req == nil && q.requestID == "" || req != nil && req.ID != "" && req.ID == q.requestID) &&
			(running == nil && q.attemptID == "" || running != nil && running.ID == q.attemptID)
	}
	d := it.Draft
	if d == nil || d.ID != q.id || d.HeadSHA != q.draftHead || d.Posting || it.View.Publishing || d.PublishIntentID != q.intent {
		return false
	}
	if q.action == "reconcile" {
		return q.intent != "" && d.HasPublishIntent && q.identity != ""
	}
	if d.HasPublishIntent || d.Status != store.DraftOpen || it.Kind == kindClosed {
		return false
	}
	if q.action == "discard" {
		return true
	}
	if q.action == "takeover" {
		return d.CanTakeOver && d.PublishStatus == engine.PublicationDeferred && q.identity != "" && q.draftHead != "" &&
			(q.head == "" || strings.EqualFold(q.draftHead, q.head)) && (q.detail == nil || q.detail == a.prs.detail)
	}
	if q.action != "publish" || q.preview.PendingRechecks > 0 || q.detail == nil || a.prs.detail != q.detail || !q.detail.readyToPost(it) || !slices.Equal(q.detail.drops(), q.drops) {
		return false
	}
	return a.snap.Status.Workbench && q.identity != "" && a.snap.AuthErr == nil && a.snap.Auth.IdentityError == "" &&
		strings.EqualFold(q.head, q.preview.HeadSHA) && prKey(q.preview.Owner+"/"+q.preview.Repo, q.preview.Number) == q.key
}

func (a *App) prDialogs() {
	q := &a.prs.dialog
	openSig := bindSignal(a, &q.open)
	ui.Watch(openSig.Get, func(v, prev bool) {
		if !v && prev && q.open {
			q.open = false
			a.bump()
		}
	})
	size := ui.Current().Size()
	ui.Dialog(openSig, func(panel ui.Element) {
		panel.Style(
			s.MaxWidth(func() s.Length { return s.Px(min(max(320, size.Get().Width-48), 728)) }),
			s.MaxHeight(func() s.Length { return s.Px(max(280, size.Get().Height-48)) }),
		)
		ui.Column().Style(
			s.Width(func() s.Length { return s.Px(min(680, max(320, size.Get().Width-96))) }),
			s.Gap(sp3),
		).Children(func() {
			ui.Dynamic(func() {
				a.watch()
				if !q.open {
					return
				}
				ui.Text(a.T("pr."+q.action)).Style(s.FontSize(fsSection), s.FontWeight(s.Bold), s.TextColor(s.Palette.Text))
				ui.Text(q.key + "  " + shortHead(fallback(q.draftHead, q.head))).Selectable()
				if q.draftHead != "" && q.head != "" && !strings.EqualFold(q.draftHead, q.head) {
					ui.Text(a.Tf("delivery.otherHead", shortHead(q.head))).Style(fillW, s.TextColor(s.Palette.Warning))
				}
				if q.action == "publish" || q.action == "older" {
					if q.action == "publish" {
						ui.Text(a.Tf("pr.publishAs", q.identity, len(q.preview.Comments), len(q.drops))).Style(fillW)
					}
					layout.ScrollArea(func() {
						ui.Column().Style(fillW, s.Gap(sp2), s.Padding(sp2)).Children(func() {
							if q.action == "older" {
								if q.preview.Incomplete {
									chip(a.T("pr.partial"), toneWarning).Style(s.AlignSelf(s.Start))
								}
								if q.preview.Partial {
									a.partialPublication(q.preview.PlannedVerdict)
								}
								if q.preview.PendingRechecks > 0 {
									ui.Text(a.Tf("delivery.pending", q.preview.PendingRechecks)).Style(fillW, s.TextColor(s.Palette.Warning))
								}
								a.recheckDetails(q.preview.Rechecks, q.preview.PendingRecheckIDs, q.preview.Partial)
							} else if q.preview.Incomplete || q.detail != nil && coverageIncomplete(q.detail.draft) {
								ui.Text(a.T("delivery.confirmPartial")).Style(fillW, s.TextColor(s.Palette.Warning))
							}
							if q.action == "publish" && q.preview.ResolutionReplies > 0 {
								muted(a.Tf("delivery.resolutions", q.preview.ResolutionReplies)).Style(fillW)
							}
							if q.preview.BodyTruncated {
								ui.Text(a.T("delivery.truncated")).Style(fillW, s.TextColor(s.Palette.Warning))
							}
							renderMD(q.preview.Body)
							for _, line := range q.preview.Comments {
								ui.Text(fmt.Sprintf("%s:%d", line.Path, line.Line)).Style(fillW, s.FontWeight(s.Semibold))
								renderMD(line.Body)
							}
						})
					}).Style(
						fillW,
						s.Height(func() s.Length { return s.Px(min(470, max(160, size.Get().Height-255))) }),
					)
				} else {
					if q.action == "reconcile" && q.identity != "" {
						ui.Text(a.Tf("delivery.account", q.identity)).Style(fillW)
					}
					ui.Text(a.T("pr.ask." + q.action)).Style(fillW)
				}
				if q.action == "older" {
					actionButton(a.T("common.close"), func() {
						q.open = false
						a.bump()
					})
					return
				}
				valid := a.reviewValid(*q)
				if !valid {
					ui.Text(a.T("pr.changed")).Style(s.TextColor(colDangerInk))
				}
				label := a.T("pr." + q.action)
				switch q.action {
				case "takeover", "reconcile", "publish":
					label = a.T("delivery.confirm." + q.action)
				}
				snapshot := *q
				a.dialogButtons(&q.open, label, func() bool {
					return a.reviewValid(snapshot) && !a.isBusy("pr.action")
				}, q.action == "discard" || q.action == "stop", func() {
					a.executeReview(snapshot)
				})
			})
		})
	})
}

func (a *App) executeReview(q reviewDialog) {
	if !a.reviewValid(q) {
		a.toast(a.T("pr.changed"))
		return
	}
	if q.action == "stop" {
		epoch := a.targetEpoch
		target := engine.ReviewTarget{RequestID: q.requestID, AttemptID: q.attemptID, Head: q.head, Account: q.identity}
		a.do("pr.action", func(ctx context.Context) error {
			return a.client.CancelReviewTarget(ctx, q.key, target)
		}, func(err error) {
			if epoch != a.targetEpoch || a.prs.selected != q.key {
				return
			}
			if err != nil {
				a.targetError(err)
			} else {
				a.toast(a.T("common.done"))
			}
		})
		return
	}
	original := a.prs.detail
	previous, hadEdit := a.prs.exclusions[q.id][q.findingID]
	var result runner.PostResult
	changed := errors.New(a.T("pr.changed"))
	a.do("pr.action", func(ctx context.Context) error {
		var err error
		if q.action == "publish" || q.action == "reconcile" {
			auth, e := a.client.GitHubAuth(ctx, true, false)
			if e != nil {
				return e
			}
			if auth.IdentityError != "" || !strings.EqualFold(auth.VerifiedLogin, q.identity) {
				return changed
			}
		}
		switch q.action {
		case "publish":
			latest, e := a.client.DraftReview(ctx, q.id, q.drops)
			if e != nil {
				return e
			}
			if !reflect.DeepEqual(q.preview, latest) {
				return changed
			}
			if q.preview.Digest != "" {
				result, err = a.client.PostDraftConfirmed(ctx, q.id, q.drops, q.identity, q.draftHead, q.preview.Digest)
			} else {
				// Older workbench services still get the account, head and client-side comparison.
				result, err = a.client.PostDraftAs(ctx, q.id, q.drops, q.identity, q.draftHead)
			}
		case "takeover":
			err = a.client.TakeOverDraft(ctx, q.id, q.draftHead, q.identity)
		case "reconcile":
			result, err = a.client.ReconcileDraftAs(ctx, q.id, q.intent, q.identity)
		case "discard":
			err = a.client.DiscardDraft(ctx, q.id)
		default:
			return changed
		}
		return err
	}, func(err error) {
		if err != nil {
			a.toastErr(err)
		} else {
			a.toast(a.T("common.done"))
		}
		if err == nil && a.identity() == q.identity {
			switch q.action {
			case "takeover":
				// A poll may already have replaced the deferred draft. Apply
				// only the requested change, without undoing a newer choice.
				d := a.prs.detail
				current, edited := a.prs.exclusions[q.id][q.findingID]
				if q.detail != nil && q.findingID != "" && d != nil && d.key == q.key && d.head == q.head &&
					d.draftID == q.id && d.account == q.identity && edited == hadEdit && current == previous {
					a.excludeFinding(d, q.findingID, q.exclude)
				}
			case "publish", "discard", "reconcile":
				delete(a.prs.exclusions, q.id)
			}
		}
		if q.action == "publish" || q.action == "reconcile" {
			if a.identity() == q.identity {
				if a.prs.receipts == nil {
					a.prs.receipts = map[string]postReceipt{}
				}
				a.prs.receipts[q.key] = postReceipt{id: q.id, identity: q.identity, head: q.draftHead, result: result, err: err}
			}
		}
		if d := a.prs.detail; d != nil && d.key == q.key && (q.action != "takeover" || d == original) {
			a.prs.detail = nil
		}
	})
}

func failedIDs(rows []PRItem) []string {
	var out []string
	for _, it := range rows {
		if it.Attention != attnFailed {
			continue
		}
		if at := it.failureAttempt(); at != nil && at.ID != "" && (it.View.Head == "" || strings.EqualFold(it.View.Head, at.Head)) {
			out = append(out, at.ID)
		}
	}
	return out
}

func init() {
	register(map[string]msg{
		"stage.ready":          {"可重试", "Ready", "再試行可能"},
		"stage.verify":         {"待核实", "Needs verification", "要確認"},
		"stage.deferred":       {"等待处理", "Deferred", "保留"},
		"stage.paused":         {"已暂停", "Paused", "一時停止"},
		"stage.stale":          {"已失效", "Outdated", "期限切れ"},
		"stage.head_changed":   {"已有新提交", "New revision", "新しいリビジョン"},
		"stage.no_permission":  {"权限不足", "No permission", "権限不足"},
		"stage.closed":         {"已关闭", "Closed", "終了"},
		"stage.rate_limit":     {"等待额度", "Waiting for quota", "上限待ち"},
		"stage.retrying":       {"正在重试", "Retrying", "再試行中"},
		"stage.draft":          {"已有草稿", "Draft exists", "下書きあり"},
		"stage.publish_failed": {"发布失败", "Publication failed", "公開失敗"},
		"stage.missing_head":   {"缺少提交版本", "Missing revision", "リビジョン不明"},
		"stage.stopped":        {"已停止", "Stopped", "停止済み"},
		"stage.submitted":      {"已提交", "Submitted", "送信済み"},
	})
}

func init() {
	register(map[string]msg{
		"pr.timeoutHint":    {"留空沿用配置，15m 表示 15 分钟，0s 取消本次审查时限。后台任务总时限仍生效。", "Leave blank to inherit, use 15m for 15 minutes or 0s for no active review limit. The job deadline still applies.", "空欄は既定値、15m は15分、0s は今回のレビュー時間制限を解除します。ジョブの期限は有効です。"},
		"pr.timeoutInvalid": {"请输入有效时长（例如 15m），或输入 0s 取消本次审查时限。", "Enter a valid duration such as 15m, or 0s for no active review limit.", "15m などの有効な時間、または制限解除の 0s を入力してください。"},
		"pr.retryLocal":     {"这次重试会生成本地草稿，发布需另行确认。", "This retry creates a local draft. Publishing requires confirmation.", "再試行の結果は下書きに保存され、公開には確認が必要です。"},
		"pr.batchWarning":   {"批量重试遵循监控规则，符合自动发布条件的结果会直接发到 GitHub。", "Batch retries follow watch rules. Eligible reviews will be published to GitHub automatically.", "一括再試行では監視ルールに従い、対象のレビューは GitHub に自動公開されます。"},
	})
}

func init() {
	register(map[string]msg{
		"pr.review":        {"发起审查", "Review", "レビュー"},
		"pr.number":        {"PR 编号", "PR number", "PR 番号"},
		"pr.model":         {"模型", "Model", "モデル"},
		"pr.fresh":         {"不复用上次审查进度", "Start without a checkpoint", "前回の進捗を使わない"},
		"pr.full":          {"审查完整变更", "Review the full diff", "差分全体をレビュー"},
		"pr.start":         {"开始审查", "Start review", "レビュー開始"},
		"pr.requested":     {"已提交审查请求", "Review requested", "レビューを依頼しました"},
		"pr.stop":          {"取消审查", "Cancel review", "レビューを中止"},
		"pr.publish":       {"发布", "Publish", "公開"},
		"pr.discard":       {"丢弃草稿", "Discard draft", "下書きを破棄"},
		"pr.reconcile":     {"核对发布结果", "Check publication", "公開結果を照合"},
		"pr.ask.stop":      {"取消此 PR 的审查请求或正在执行的审查？", "Cancel the request or running review for this PR?", "この PR の依頼または進行中のレビューを中止しますか？"},
		"pr.ask.discard":   {"草稿将被丢弃，无法恢复。", "This will permanently discard the draft.", "この下書きを破棄すると元に戻せません。"},
		"pr.ask.reconcile": {"将核对上次发布。如果只发出了一部分，Margo 可能继续向 GitHub 发送剩余评论和审查正文，并完成回复、标签同步或清理未提交的审查。继续吗？", "Check the previous publication. If only part was sent, Margo may publish the remaining comments and review to GitHub, finish replies, sync labels or clean up pending reviews. Continue?", "前回の公開結果を照合します。一部のみ送信済みの場合、残りのコメントやレビューを GitHub に送信し、返信、ラベル同期、未送信レビューの削除を行うことがあります。続けますか？"},
		"pr.publishAs":     {"以 @%s 发布，行内评论 %d 条，已排除 %d 条", "Posting as @%s · %d inline · %d excluded", "@%s として公開、行内 %d 件、除外 %d 件"},
		"pr.batchConfirm":  {"已选 %d / %d 个重试任务 · @%s", "Selected %d of %d retries · @%s", "再試行 %d / %d 件選択 · @%s"},
		"pr.stopBatch":     {"停止剩余任务", "Stop remaining jobs", "残りを停止"},
	})
}
