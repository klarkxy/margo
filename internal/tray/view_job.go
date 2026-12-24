package tray

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func (m *Model) openJob(attempt engine.AttemptView) {
	repo, number := attemptPRParts(attempt)
	if repo != "" {
		m.Select(repo, number)
	} else {
		m.mu.Lock()
		m.notification = nil
		m.runsPRTarget = nil
		m.mu.Unlock()
	}
	m.setManualReviewOpen(false)
	if sv := m.workerStreamSnapshot(); sv.worker != nil && sv.worker.AttemptID != attempt.ID {
		m.closeWorkerStream()
	}
	m.selectedAttempt = attempt
	m.streamInlineRevealKey = ""
	m.compactDetail = true
	if m.Redraw != nil {
		m.Redraw()
	}
}

type jobDraftData struct {
	sum     store.DraftSummary
	full    store.Draft
	loaded  bool
	posting bool
	err     error
}

func (m *Model) jobDraftData(attempt engine.AttemptView, drafts []store.DraftSummary) jobDraftData {
	if attempt.DraftID == "" {
		return jobDraftData{}
	}
	sum := store.DraftSummary{ID: attempt.DraftID}
	for _, candidate := range drafts {
		if candidate.ID == attempt.DraftID {
			sum = candidate
			break
		}
	}
	full, loaded, err := m.fullDraftFor(sum)
	return jobDraftData{sum: sum, full: full, loaded: loaded, posting: sum.Posting || m.isPostingDraft(sum.ID), err: err}
}

func jobPR(attempt engine.AttemptView, prs []engine.PRView) (engine.PRView, bool) {
	repo, number := attemptPRParts(attempt)
	for _, view := range prs {
		if strings.EqualFold(view.Key.FullName(), repo) && view.Key.Number == number {
			return view, true
		}
	}
	return engine.PRView{}, false
}

func jobPRInGroups(repo string, number int, groups []RepoGroup) bool {
	for _, group := range groups {
		for _, item := range group.Items {
			if strings.EqualFold(item.Repo, repo) && item.Number == number {
				return true
			}
		}
	}
	return false
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func jobTime(t time.Time) string {
	if t.IsZero() {
		return "--"
	}
	return t.Local().Format(time.DateTime)
}

type jobKVItem struct {
	label string
	value string
	tip   string
}

func jobKVRow(c *ui.Context, item jobKVItem) {
	uiDataRow(c, item.label, item.value, item.tip)
}

func (m *Model) jobDetailWide(c *ui.Context) bool {
	width, _ := c.Size()
	return m.jobDetailWideAt(width)
}

// jobDetailWideAt decides from the width left for the detail pane, not the
// window width alone, so dragging the sidebar across 639/640 switches columns.
func (m *Model) jobDetailWideAt(width float32) bool {
	if width < compactWidth {
		return false
	}
	return width-m.workbenchSidebarWidth(width) >= 640
}

func (m *Model) jobKVList(c *ui.Context, items []jobKVItem) {
	if m.jobDetailWide(c) && len(items) > 3 {
		rows := (len(items) + 1) / 2
		ui.Row(c).FillWidth().Gap(18).AlignItems(ui.Start).Children(func() {
			for column := 0; column < 2; column++ {
				column := column
				ui.Column(c).Grow(1).Basis(0).MinWidth(0).Gap(8).Children(func() {
					start := column * rows
					end := min(start+rows, len(items))
					for _, item := range items[start:end] {
						jobKVRow(c, item)
					}
				})
			}
		})
		return
	}
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		for _, item := range items {
			jobKVRow(c, item)
		}
	})
}

func jobPanel(c *ui.Context, title string, body func()) {
	ui.Column(c).FillWidth().Gap(layoutControlGap).Children(func() {
		uiPageHeader(c, title, "", nil)
		uiGroup(c, "", false, body)
	})
}

func jobParamsText(m *Model, params *state.ReviewParams) string {
	if params == nil {
		return ""
	}
	parts := make([]string, 0, 6)
	add := func(label, value string, localize func(string) string) {
		if value != "" {
			parts = append(parts, fmt.Sprintf("%s %s", label, localize(value)))
		}
	}
	add(m.Text("runPreviewEffort"), params.Effort, m.effortValueLabel)
	add(m.Text("runPreviewPlan"), params.Plan, m.planValueLabel)
	add(m.Text("cfgIntensity"), params.Intensity, m.intensityValueLabel)
	add(m.Text("jobTimeout"), params.Timeout, strings.TrimSpace)
	if params.Full {
		parts = append(parts, m.Text("jobFull"))
	}
	if params.Fresh {
		parts = append(parts, m.Text("jobFresh"))
	}
	return strings.Join(parts, " · ")
}

func (m *Model) jobRuntimePanel(c *ui.Context, attempt engine.AttemptView) {
	jobPanel(c, m.Text("jobRuntime"), func() {
		stage := attempt.Stage
		if stage != "" && !attempt.StageAt.IsZero() {
			stage = fmt.Sprintf(m.Text("jobStageSince"), stage, attempt.StageAt.Local().Format(time.DateTime))
		}
		items := []jobKVItem{
			{label: m.Text("jobStage"), value: stage},
			{label: m.Text("jobStarted"), value: jobTime(attempt.StartedAt)},
			{label: m.Text("jobFinished"), value: jobTime(attempt.FinishedAt)},
			{label: m.Text("jobDuration"), value: attemptDurationText(attempt, time.Now())},
			{label: m.Text("jobTrigger"), value: attemptTriggerText(m, attempt.Trigger)},
			{label: m.Text("jobModel"), value: attempt.Model},
		}
		if source := m.localizedModelSource(attempt.ModelSource); source != "" {
			items = append(items, jobKVItem{label: m.Text("jobModelSource"), value: source})
		}
		if attempt.Head != "" {
			items = append(items, jobKVItem{label: m.Text("jobHeadSHA"), value: shortSHA(attempt.Head), tip: attempt.Head})
		}
		items = append(items, jobKVItem{label: m.Text("jobAttemptID"), value: attempt.ID})
		if params := jobParamsText(m, attempt.Params); params != "" {
			items = append(items, jobKVItem{label: m.Text("jobParams"), value: params})
		}
		m.jobKVList(c, items)
	})
}

func (m *Model) jobResources(c *ui.Context, attempt engine.AttemptView) {
	if attempt.Usage == nil && attempt.Perf == nil {
		if attemptRunning(attempt) {
			ui.Text(c, m.Text("jobUsagePending")).FontSize(12).TextColor(pal(c).TextMuted)
		}
		return
	}
	jobPanel(c, m.Text("jobResources"), func() {
		var items []jobKVItem
		if usage := attempt.Usage; usage != nil {
			input := usage.UncachedInput + usage.CacheRead + usage.CacheWrite
			cacheRate := "--"
			if input > 0 {
				cacheRate = formatPercent(float64(usage.CacheRead) / float64(input))
			}
			items = append(items,
				jobKVItem{label: m.Text("uUncachedIn"), value: formatTokens(usage.UncachedInput)},
				jobKVItem{label: m.Text("uCacheRead"), value: formatTokens(usage.CacheRead)},
				jobKVItem{label: m.Text("uCacheWrite"), value: formatTokens(usage.CacheWrite)},
				jobKVItem{label: m.Text("uOutput"), value: formatTokens(usage.Output)},
				jobKVItem{label: m.Text("uReasoning"), value: formatTokens(usage.Reasoning)},
				jobKVItem{label: m.Text("uCacheRate"), value: cacheRate},
			)
		}
		if perf := attempt.Perf; perf != nil {
			items = append(items,
				jobKVItem{label: m.Text("jobToolCalls"), value: fmt.Sprint(perf.ToolCalls)},
				jobKVItem{label: m.Text("jobToolTime"), value: fmt.Sprintf("%.1fs", perfToolSec(*perf))},
				jobKVItem{label: m.Text("jobSubprocesses"), value: fmt.Sprintf(m.Text("jobSubprocessesValue"), perf.Subprocs, perf.PeakSubprocs, perfSubprocCPUSec(*perf))},
			)
			if perf.Samples > 0 {
				items = append(items, jobKVItem{label: m.Text("jobSysCPU"), value: fmt.Sprintf(m.Text("jobSysCPUValue"), perfSysCPUAvg(*perf), perf.SysCPUPeak)})
			}
		}
		m.jobKVList(c, items)
	})
}

func jobFindingSummary(m *Model, draft store.Draft) string {
	counts := map[finding.Severity]int{}
	for _, item := range draft.Findings {
		counts[item.Severity.Canonical()]++
	}
	var parts []string
	unrated := len(draft.Findings)
	for _, severity := range []finding.Severity{finding.SeverityCritical, finding.SeverityError, finding.SeverityWarning, finding.SeverityInfo} {
		if counts[severity] > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", m.severityText(severity), counts[severity]))
			unrated -= counts[severity]
		}
	}
	if unrated > 0 {
		parts = append(parts, fmt.Sprintf(m.Text("jobUnratedFindings"), unrated))
	}
	if len(draft.Findings) == 0 {
		parts = append(parts, m.Text("jobNoFindings"))
	}
	if len(draft.Rechecks) > 0 {
		parts = append(parts, fmt.Sprintf(m.Text("jobRechecksCount"), len(draft.Rechecks)))
	}
	return strings.Join(parts, " · ")
}

// draftTimedOutPaths lists files left unreviewed because the review time
// budget ran out, so the detail view can name the timeout instead of the
// generic incomplete-draft line.
func draftTimedOutPaths(d store.Draft) []string {
	var paths []string
	for _, item := range d.Excluded {
		if item.Reason == diff.ExclusionTimedOut {
			paths = append(paths, item.Path)
		}
	}
	return paths
}

func draftFailedPaths(d store.Draft) []string {
	var paths []string
	for _, item := range d.Excluded {
		if item.Reason == diff.ExclusionAgentFailed {
			paths = append(paths, item.Path)
		}
	}
	return paths
}

func (m *Model) jobResult(c *ui.Context, attempt engine.AttemptView, data jobDraftData) {
	pal := pal(c)
	hasResult := attemptError(attempt) || attempt.Publish != nil || attempt.DraftID != ""
	if !hasResult {
		return
	}
	jobPanel(c, m.Text("jobResult"), func() {
		if attemptError(attempt) {
			ui.Text(c, m.runFailureLabel(attempt)).FontSize(13).Bold().TextColor(pal.Danger)
			if attempt.Error != "" {
				ui.Text(c, m.attemptErrorText(attempt)).FontSize(12.5).LineHeight(1.4).TextColor(pal.Text)
			}
		}
		if data.posting {
			ui.Text(c, m.Text("publishingDraft")).FontSize(12.5).Bold().TextColor(pal.Accent)
		} else {
			m.attemptPublication(c, attempt)
			if attempt.Publish != nil && attempt.Publish.Status == "posted" && strings.HasPrefix(attempt.Publish.HTMLURL, "https://") {
				ui.Link(c, m.Text("notificationPostedReview"), attempt.Publish.HTMLURL).TextColor(pal.Accent)
			}
		}
		if attempt.DraftID == "" {
			return
		}
		switch {
		case data.err != nil:
			ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, m.Text("jobDraftUnavailable")).FontSize(12.5).TextColor(pal.TextMuted)
				if uiButtonSmall(c, m.Text("retry"), btnSecondary).Clicked() {
					m.requestFullDraft(data.sum)
				}
			})
		case !data.loaded:
			ui.Text(c, m.Text("notificationLoading")).FontSize(12).TextColor(pal.TextDim)
		default:
			draft := data.full
			ui.Text(c, jobFindingSummary(m, draft)).FontSize(12.5).Bold().TextColor(pal.Text)
			if len(draft.IncompleteDirections) > 0 {
				ui.Text(c, fmt.Sprintf(m.Text("jobIncompleteWarning"), strings.Join(draft.IncompleteDirections, "; "))).FontSize(12.5).LineHeight(1.4).TextColor(pal.Warning)
			}
			if failed := draftFailedPaths(draft); len(failed) > 0 {
				ui.Text(c, fmt.Sprintf(m.Text("jobIncompleteFiles"), strings.Join(failed, ", "))).FontSize(12.5).LineHeight(1.4).TextColor(pal.Warning)
			}
			if timedOut := draftTimedOutPaths(draft); len(timedOut) > 0 {
				ui.Text(c, fmt.Sprintf(m.Text("jobIncompleteTimedOut"), strings.Join(timedOut, ", "))).FontSize(12.5).LineHeight(1.4).TextColor(pal.Warning)
			}
			m.assessmentCard(c, draft)
			if len(draft.Findings) > 0 {
				dropped := draftDisplayDrops(m, &draft)
				ui.Column(c).FillWidth().Gap(10).Children(func() {
					for _, item := range draft.Findings {
						item := item
						kept := isPostableKind(item.Kind) && !slices.Contains(dropped, item.ID)
						m.findingCardForDraft(c, draft, item, kept, false)
					}
				})
			}
		}
	})
}

func (m *Model) jobOpenLog(c *ui.Context, attempt engine.AttemptView) {
	if attempt.LogDir != "" && m.OpenPath != nil && uiButtonSmall(c, m.Text("openLog"), btnSecondary).Clicked() {
		if err := m.OpenPath(attempt.LogDir); err != nil {
			_ = m.record(err)
		}
	}
}

func (m *Model) jobLogs(c *ui.Context, attempt engine.AttemptView) {
	pal := pal(c)
	jobPanel(c, m.Text("jobLogs"), func() {
		if attempt.LogDir == "" {
			ui.Text(c, m.Text("jobNoLog")).FontSize(12.5).TextColor(pal.TextMuted)
			return
		}
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
			ui.Text(c, attempt.LogDir).FontSize(12.5).TextColor(pal.Text).
				Grow(1).Shrink(1).Basis(0).MinWidth(120).MaxLines(1).Ellipsis("...").Tooltip(attempt.LogDir)
			m.jobOpenLog(c, attempt)
		})
	})
}

// Publication actions are tied to the selected run and its exact draft; the
// PR's current publication state alone says nothing about a historical run.
func (m *Model) jobPublishCheck(c *ui.Context, pr engine.PRView, attempt engine.AttemptView, data jobDraftData, groups []RepoGroup) {
	if data.posting {
		return
	}
	if pr.Current != nil {
		latest := queueLatest(pr)
		if pr.Current.State != "publish" || latest == nil || latest.ID != attempt.ID || latest.DraftID != attempt.DraftID {
			return
		}
	} else if !publishFailed(attempt) || pr.Last == nil || pr.Last.ID != attempt.ID ||
		pr.Last.DraftID != attempt.DraftID || pr.Head != "" && !strings.EqualFold(pr.Head, attempt.Head) {
		return
	}
	draft := data.sum
	if draft.ID != "" && draft.HasPublishIntent && draft.PublishIntentID != "" {
		if uiButtonSmall(c, m.Text("reconcileDraft"), btnPrimary).AlignSelf(ui.Start).Clicked() {
			m.Run(m.publishPreviewAction(draft.ID, draft.PublishIntentID))
		}
		return
	}
	repo, number := attemptPRParts(attempt)
	item, ok := findPRItem(groups, strings.ToLower(repo), number)
	if !ok {
		return
	}
	if draft.ID != "" && item.HasDraft && item.Summary.ID == draft.ID && !draft.HasPublishIntent {
		if uiButtonSmall(c, m.Text("draftPreviewPublish"), btnPrimary).AlignSelf(ui.Start).Clicked() {
			m.Run(m.publishPreviewAction(draft.ID, ""))
		}
	} else if draft.ID == "" && !item.hasDraftWork() && len(item.publishingDrafts) == 0 {
		// Older services can report a publication failure without a draft ID.
		// Only offer navigation when there is no other draft to mistake for it.
		if uiButtonSmall(c, m.Text("reconcileDraft"), btnPrimary).AlignSelf(ui.Start).Clicked() {
			m.openRunsPRDetails(repo, number)
		}
	}
}

func (m *Model) jobActions(c *ui.Context, attempt engine.AttemptView, repo string, number int, pr engine.PRView, groups []RepoGroup) {
	if repo == "" {
		return
	}
	canRetry := canRetryAttempt(attempt, pr)
	showPR := jobPRInGroups(repo, number, groups)
	showCancel := attemptRunning(attempt)
	if s := pr.Current; s != nil {
		latest := queueLatest(pr)
		selected := latest != nil && latest.ID == attempt.ID
		canRetry = canRetry && selected
		showCancel = showCancel && selected && s.State == "running"
	} else if pr.Head != "" && !strings.EqualFold(pr.Head, attempt.Head) {
		showCancel = false
	}
	if !showPR && !showCancel && !canRetry {
		return
	}
	jobPanel(c, m.Text("jobActions"), func() {
		ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
			if showPR && uiButtonSmall(c, m.Text("jobViewPR"), btnSecondary).Clicked() {
				m.openRunsPRDetails(repo, number)
			}
			if showCancel && uiButtonSmall(c, m.Text("cancel"), btnDanger).Clicked() {
				m.Run(func(ctx context.Context) error { return m.Cancel(ctx, repo, number) })
			} else if canRetry {
				if uiButtonSmall(c, m.Text("jobRetryOriginal"), btnPrimary).Tooltip(m.Text("auditRetryOverridesHint")).Clicked() {
					m.runRetry(repo, number, attempt.ID)
				}
				if uiButtonSmall(c, m.Text("jobRerunCurrent"), btnSecondary).Tooltip(m.Text("auditRetryCurrentHint")).Clicked() {
					m.runRetryWithCurrentSettings(repo, number, attempt.ID)
				}
			}
		})
	})
}

func (m *Model) jobAttemptSections(c *ui.Context, attempt engine.AttemptView, drafts []store.DraftSummary) {
	data := m.jobDraftData(attempt, drafts)
	m.jobRuntimePanel(c, attempt)
	m.jobResources(c, attempt)
	m.jobResult(c, attempt, data)
}

func (m *Model) jobDetail(c *ui.Context, attempt engine.AttemptView, prs []engine.PRView, groups []RepoGroup, drafts []store.DraftSummary) {
	pal := pal(c)
	repo, number := attemptPRParts(attempt)
	pr, _ := jobPR(attempt, prs)
	if latest := queueLatest(pr); latest != nil && latest.ID == attempt.ID && attemptRunning(attempt) && !attemptRunning(*latest) {
		attempt = *latest
	}
	data := m.jobDraftData(attempt, drafts)
	if pr.Publishing && attempt.DraftID != "" && pr.Last != nil && pr.Last.ID == attempt.ID && pr.Last.DraftID == attempt.DraftID {
		data.posting = true
	}
	title := pr.Title
	if title == "" && data.loaded {
		title = data.full.Title
	}
	htmlURL := pr.HTMLURL
	if htmlURL == "" && repo != "" {
		htmlURL = fmt.Sprintf("https://github.com/%s/pull/%d", repo, number)
	}
	ui.Column(c).Fill().MinHeight(0).Children(func() {
		ui.Scroll(c).Key("job:" + attempt.ID).Grow(1).MinHeight(0).Background(pal.Canvas).Children(func() {
			ui.Column(c).Padding(20, 24, 24, 24).Gap(14).Children(func() {
				ui.Column(c).FillWidth().Padding(2, 0, 14, 0).BorderWidth(0, 0, 1, 0).BorderColor(pal.Border).Gap(9).Children(func() {
					ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
						if attemptRunning(attempt) && m.WindowVisible() {
							ui.Spinner(c).Size(13, 13).TextColor(pal.Accent)
						}
						ui.Text(c, m.Text("runSelectedAttempt")).FontSize(12).TextColor(pal.TextMuted)
						uiBadge(c, attemptStatusText(m, attempt), attemptTone(attempt)).Tooltip(attempt.ID)
						if repo != "" {
							ui.Text(c, prRef(repo, number)).FontSize(14).Bold().TextColor(pal.Accent)
						}
						ui.Spacer(c)
						if htmlURL != "" {
							ui.Link(c, m.Text("openGitHub"), htmlURL).TextColor(pal.Accent).Shrink(0)
						}
					})
					if title != "" {
						ui.Text(c, title).FontSize(18).Bold().TextColor(pal.Text).LineHeight(1.3)
					}
				})
				m.runDecision(c, pr, attempt)
				m.jobPublishCheck(c, pr, attempt, data, groups)
				m.jobLiveWorkers(c, attempt)
				m.jobResult(c, attempt, data)
				m.jobActions(c, attempt, repo, number, pr, groups)
				m.jobRuntimePanel(c, attempt)
				m.jobResources(c, attempt)
				m.jobLogs(c, attempt)
			})
		})
	})
}
