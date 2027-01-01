package tray

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/assistant"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

// Additional panels exercise the real window's minimum dimensions. The same
// fixtures run without rendering files in ordinary local and CI test runs.
func TestWorkbenchShots(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name    string
		page    Page
		lang    string
		prepare func(*App)
	}{
		{"history-timeout", PageHistory, "zh", func(a *App) {
			a.snap = &Snapshot{Err: context.DeadlineExceeded, lastStatusAt: time.Now().Add(-time.Minute), accountPending: true}
		}},
		{"status-timeout", PagePRs, "zh", func(a *App) {
			a.snap = &Snapshot{Err: context.DeadlineExceeded, lastStatusAt: time.Now().Add(-time.Minute), accountPending: true}
		}},
		{"breaker", PagePRs, "zh", func(a *App) {
			now := time.Now()
			until := now.Add(5 * time.Minute)
			a.snap.Status.Alerts = []api.Alert{{Code: "breaker_open", Until: &until}}
			a.snap.Status.BreakerDetails = []policy.BreakerDetail{
				{Model: "gateway/model-a", Until: until, BreakerCause: policy.BreakerCause{At: now, Reason: "provider_stream_breaker", Drops: 2, Idle: 2 * time.Minute, PR: "example/core#414"}},
				{Model: "gateway/model-b", Until: now.Add(time.Hour), BreakerCause: policy.BreakerCause{At: now, Reason: "provider_quota", HTTPStatus: 403, PR: "example/chat#7"}},
			}
			for _, al := range a.collectAlerts() {
				if al.action == a.T("breaker.view") {
					al.run()
				}
			}
			if !a.breakerView.open || len(a.breakerView.details) != 2 {
				t.Fatal("missing breaker details")
			}
		}},
		{"draft", PagePRs, "en", func(a *App) { a.openPR("example/chat", 7) }},
		{"history-small", PageHistory, "zh", showSampleHistory},
		{"manual", PagePRs, "ja", func(a *App) { a.prs.manual.open = true }},
		{"retry-pending", PagePRs, "zh", func(a *App) {
			for i := range a.snap.Items {
				it := &a.snap.Items[i]
				if it.Key != "acme/web-app#4616" {
					continue
				}
				it.Kind = kindQueued
				it.Attention = attnNone
				it.Reason = string(policy.ReasonRetryBackoff)
				it.View.MatchedRuleName = "review-default"
				it.View.Reason = policy.ReasonRetryBackoff
				it.View.Action = policy.ActionWait
				it.View.Current = &engine.RunStatus{State: "retry", Retry: 2, RetryLimit: 3, NextAt: time.Now().Add(5 * time.Minute), LastFailure: it.View.Last}
			}
			a.openPR("acme/web-app", 4616)
		}},
		{"reviewing", PagePRs, "zh", func(a *App) { a.openPR("example/core", 414) }},
		{"directions-small", PagePRs, "zh", showSampleDirections},
		{"directions-retrying", PagePRs, "zh", showSampleRetryingWorkers},
		{"worker-stream-small", PagePRs, "zh", showSampleWorkerStream},
		{"queue-wait", PagePRs, "zh", func(a *App) {
			prepareMixedWaitingShot(a, prFilterAll, queueWaiting, "")
		}},
		{"queue-draft-timeout", PagePRs, "zh", func(a *App) {
			s := *a.snap
			s.DraftErr, s.Drafts, s.Items, s.Status.Running = context.DeadlineExceeded, nil, nil, 0
			for _, it := range a.snap.Items {
				if queueFor(it) == queueWaiting {
					s.Items = append(s.Items, it)
				}
			}
			a.snap = &s
		}},
		{"queue-stale", PagePRs, "ja", func(a *App) {
			showScope(a, queueWaiting)
			s := *a.snap
			s.PRsErr, s.Status.Running, s.Status.Paused = context.DeadlineExceeded, 0, true
			a.snap = &s
		}},
		{"queue-poll", PagePRs, "zh", func(a *App) {
			s := *a.snap
			last := time.Now().Add(-time.Hour)
			s.Status.Health = &api.DaemonHealth{PollSummary: &api.PollSummary{FailureKind: "timeout"}, LastSuccessfulPollAt: &last}
			s.Status.Alerts = []api.Alert{{Code: "dayQuota"}}
			a.snap = &s
			a.settings.alertsExpanded = true
		}},
		{"queue-error", PagePRs, "en", func(a *App) {
			for _, it := range a.snap.Items {
				if at := it.failureAttempt(); at != nil {
					at.ErrorClass = policy.ErrClassProviderTransient
					at.Error = "model API returned HTTP 429: usage_limit_reached"
				}
			}
			showScope(a, queueFailed)
		}},
		{"workers", PagePRs, "zh", func(a *App) {
			a.openPR("example/core", 414)
			s := *a.snap
			s.Live, s.LiveLoaded = sampleLiveWorkers(), true
			a.snap = &s
		}},
		{"workers-error", PagePRs, "zh", func(a *App) {
			a.openPR("example/core", 414)
			s := *a.snap
			s.LiveErr = errors.New("unavailable")
			s.Items = append([]PRItem(nil), s.Items...)
			for i, it := range s.Items {
				if it.View.Running != nil {
					at := *it.View.Running
					at.StageAt = time.Now().Add(-time.Minute)
					s.Items[i].View.Running = &at
				}
			}
			a.snap = &s
		}},
		{"retry", PagePRs, "zh", func(a *App) {
			for _, it := range a.snap.Items {
				if it.Attention == attnFailed {
					a.reviewAgain(it)
					break
				}
			}
		}},
		{"batch", PagePRs, "zh", func(a *App) { a.prs.batch = sampleBatch(a) }},
		{"batch-missing", PagePRs, "en", func(a *App) {
			b := sampleBatch(a)
			b.pending = engine.BatchCommit{Account: a.identity(), BatchID: b.id, PreviewID: b.preview.ID, AttemptIDs: []string{"two"}}
			b.preview.Items = b.preview.Items[1:2]
			b.notice = "batch.missing"
			a.prs.batch = b
		}},
		{"batch-unknown", PagePRs, "ja", func(a *App) {
			b := sampleBatch(a)
			b.pending = engine.BatchCommit{Account: a.identity(), BatchID: b.id, PreviewID: b.preview.ID, AttemptIDs: []string{"one", "two"}}
			b.preview.Items = b.preview.Items[:2]
			b.notice = "batch.unknown"
			a.prs.batch = b
		}},
		{"batch-unavailable", PagePRs, "en", func(a *App) {
			items := sampleBatch(a).preview.Items[:2]
			a.prs.batch = batchView{id: "sample", open: true, notice: "batch.unavailable", others: []string{"other"},
				progress: engine.BatchProgress{BatchID: "sample", Account: a.identity(), Items: items}}
		}},
		{"batch-running", PagePRs, "ja", func(a *App) {
			items := sampleBatch(a).preview.Items[:2]
			items[0].Status, items[1].Status = "running", "queued"
			a.prs.batch = batchView{id: "sample", open: true, others: []string{"other"},
				progress: engine.BatchProgress{BatchID: "sample", Account: a.identity(), Items: items}}
		}},
		{"batch-stopping", PagePRs, "zh", func(a *App) {
			items := sampleBatch(a).preview.Items[:2]
			items[0].Status, items[1].Status = "running", "stopped"
			a.prs.batch = batchView{id: "sample", open: true, others: []string{"other"},
				progress: engine.BatchProgress{BatchID: "sample", Account: a.identity(), Stopped: true, Items: items}}
		}},
		{"assistant-empty", PageAssistant, "zh", func(a *App) {}},
		{"assistant-chat-small", PageAssistant, "zh", populateSampleAssistantChat},
		{"repo-detail", PageRepos, "zh", func(a *App) { a.repos.selected = "Acme/Web-App" }},
		{"repo-expanded", PageRepos, "en", func(a *App) { a.repos.selected, a.repos.reviewOpen = "Acme/Web-App", true }},
		{"rules", PageRules, "zh", func(a *App) {}},
		{"rule-authors", PageRules, "zh", func(a *App) {
			a.rulesTab = rulesAuthors
			a.cfg.work.People = []store.PersonConfig{{Login: "reviewer", Model: "@daily", Effort: "high"}}
			a.cfg.base = cloneConfig(a.cfg.work)
		}},
		{"rule-trial", PageRules, "zh", func(a *App) {
			a.rulesTab = rulesTrial
			cfg := cloneConfig(a.cfg.work)
			cfg.Owners = []store.OwnerConfig{{Name: "acme", Timeout: "15m"}}
			a.cfg.work, a.cfg.base = cloneConfig(cfg), cloneConfig(cfg)
			e := &a.repos.rule
			e.ref, e.author, e.resultConfig = "acme/web-app", "reviewer", &cfg
			e.result = []store.EffectiveSetting{
				{Key: "model", Value: "@daily", Source: "repos[0] (Acme/Web-App)"},
				{Key: "timeout", Value: "15m", Source: "owners[0] (acme)"},
				{Key: "language", Value: "zh", Source: "config"},
			}
		}},
		{"edit-rule", PageRules, "en", func(a *App) { a.editRule(0) }},
		{"discover", PageRepos, "ja", func(a *App) { a.jumpWatchSettings("Acme") }},
		{"settings-review", PageSettings, "zh", func(a *App) { a.settings.jump = "review" }},
		{"settings-reviewer", PageSettings, "zh", func(a *App) { a.settings.search = "方向审查" }},
		{"settings-limits", PageSettings, "ja", func(a *App) { a.settings.jump = "limits" }},
		{"settings-schedule", PageSettings, "en", func(a *App) { a.settings.jump = "schedule" }},
		{"settings-general", PageSettings, "zh", func(a *App) { a.settings.jump = "general" }},
		{"settings-overview", PageSettings, "zh", func(a *App) {}},
		{"caught-up", PagePRs, "zh", func(a *App) {
			a.prs.filter, a.prs.filterChosen = prFilterAttention, true
			var rows []PRItem
			for _, r := range a.snap.Items {
				if !needsDecision(r) {
					rows = append(rows, r)
				}
			}
			a.snap.Items = rows
		}},
		{"settings-overview-en", PageSettings, "en", func(a *App) {}},
		{"assistant-repository", PageAssistant, "zh", func(a *App) { a.assistant.focus = assistant.Focus{Area: "repositories", Repo: "example/core"} }},
		{"usage-details", PageUsage, "zh", func(a *App) {
			a.usage.insights = true
			a.snap.Metrics.Observations = api.ReviewObservations{ReportedFailures: 12, FailedTokens: 26400000, Timeouts: 5, Repeated: []api.RepeatedReview{{PR: "acme/web-app#4616", Head: "aaa111", Tokens: 6284000, Reviews: 2, Failed: 2, Reported: 2}}}
		}},
		{"settings-search", PageSettings, "zh", func(a *App) { a.settings.search = a.T("field.tokens") }},
		{"invite", PageRepos, "zh", func(a *App) {
			repo := &a.snap.Inventory.Repos[0]
			repo.Sources = []string{"invitation"}
			a.repos.selected, a.repos.inviteRepo = repo.Name, repo.Name
			a.repos.inviteIdentity, a.repos.invite = a.invitationLogin(), true
		}},
		{"cancel-review", PagePRs, "ja", func(a *App) {
			a.openPR("example/core", 414)
			it, _ := a.selectedPR()
			a.askReview(it, "stop")
		}},
		{"usage-small", PageUsage, "en", func(a *App) {}},
		{"usage-cache", PageUsage, "ja", func(a *App) {
			a.usage.rangeIdx = len(metricWindows) - 1
			s := *a.snap
			s.MetricsRange, s.metricsAt = api.MetricsRangeAll, time.Now().Add(-10*time.Minute)
			s.metricsRequest, s.metricsUnsupported = api.MetricsRange7d, true
			a.snap = &s
		}},
		{"provider", PageSettings, "zh", func(a *App) { a.settings.jump = "models"; a.editProvider(0) }},
		{"models", PageSettings, "en", func(a *App) { a.settings.jump = "models" }},
		{"github", PageSettings, "en", func(a *App) { a.settings.jump = "github" }},
		{"pool", PageSettings, "zh", func(a *App) { a.openPool("daily") }},
		{"setup", PagePRs, "zh", func(a *App) {
			s := *a.snap
			s.Auth = api.GitHubAuthStatus{GHAvailable: true}
			s.Providers = nil
			a.snap = &s
			a.cfg.base = store.DefaultConfig()
			a.cfg.work = store.DefaultConfig()
			a.setup.force = true
		}},
		{"save", PageSettings, "ja", func(a *App) { a.cfg.work.Model = "deepseek/deepseek-chat"; a.settings.jump = "models" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, dark := range []bool{false, true} {
				a := newTestApp(sampleClient())
				a.drain()
				a.navigate(tc.page)
				a.OpenURL = func(string) error { return nil }
				a.mu.Lock()
				a.lang = tc.lang
				a.mu.Unlock()
				tc.prepare(a)
				tt, done := newScopedTester(t, a.View, 800, 560, ui.TesterOptions{Dark: dark})
				settleFrames(tt)
				a.stopAssistantStream()
				if dir != "" {
					name := tc.name
					if dark {
						name += "-dark"
					}
					writePNG(t, filepath.Join(dir, name+".png"), tt)
				}
				if tc.name == "breaker" {
					_ = tt.Click(a.Tf("breaker.pr", "example/core#414"))
					settleFrames(tt)
					if a.breakerView.open || a.prs.selected != prKey("example/core", 414) {
						t.Error("failed to open triggering PR")
					}
				}
				done()
			}
		})
	}
}
func sampleBatch(a *App) batchView {
	return batchView{open: true, revision: a.snap.Config.Revision, id: "sample", excluded: map[string]bool{}, preview: engine.BatchPreview{ID: "sample-preview", Account: a.identity(), Retryable: 1, Verify: 1, Items: []engine.BatchItem{
		{Key: mustKey("acme/web-app#4616"), Status: "ready", AttemptID: "one", Head: "aaa111"},
		{Key: mustKey("example/cli#12"), Status: "verify", AttemptID: "two", Head: "bbb222"},
		{Key: mustKey("example/core#414"), Status: "skipped", Reason: "head_changed", AttemptID: "three", Head: "ccc333"},
	}}}
}

func populateSampleAssistantChat(a *App) {
	now := time.Now().Add(-2 * time.Minute)
	snap := assistant.Snapshot{
		SessionID: "asst-sample",
		Messages: []assistant.Message{
			{
				ID:        "m1",
				Role:      "user",
				CreatedAt: now,
				Blocks:    []assistant.Block{{Kind: assistant.BlockText, Text: "把并发改成 2、审查强度设为标准，顺便给 example/core 开启自动发布。"}},
			},
			{
				ID:        "m2",
				Role:      "assistant",
				CreatedAt: now.Add(5 * time.Second),
				Model:     "@daily",
				Blocks: []assistant.Block{
					{Kind: assistant.BlockTool, Tool: &assistant.ToolBlock{
						ID:      "t1",
						Name:    "update_settings",
						Status:  assistant.ToolStatusDone,
						Summary: "Updated 2 setting(s)",
						Changes: []assistant.FieldChange{
							{Field: "concurrency", Before: "10", After: "2"},
							{Field: "intensity", Before: "light", After: "medium"},
						},
					}},
					{Kind: assistant.BlockTool, Tool: &assistant.ToolBlock{
						ID:      "t2",
						Name:    "manage_repos",
						Status:  assistant.ToolStatusPendingConfirm,
						Summary: "Awaiting confirmation for auto-post expansion",
						Confirm: &assistant.ConfirmInfo{
							ID:      "cfm-1",
							Action:  assistant.ConfirmActionConfigAutoPost,
							Title:   "Confirm automatic publication scope",
							Summary: "This change enables automatic GitHub posting for example/core.",
							Details: []string{"Publishing as @reviewer", "+ example/core", "repo:example/core: watch=follow -> watch=include, auto_post=true"},
							Danger:  true,
						},
					}},
					{Kind: assistant.BlockText, Text: "已经将全局 **并发** 调整为 `2`，**审查强度** 设为 `medium`。\n\n为 `example/core` 开启自动发布涉及直接向 GitHub 提交评论，请核对上方确认卡片后点击 **确认执行**。"},
				},
			},
		},
	}
	a.assistant.loaded = true
	a.assistant.snap = cloneAssistantSnapshot(snap)
	if fc, ok := a.client.(*fakeClient); ok {
		fc.mu.Lock()
		fc.assistant = cloneAssistantSnapshot(snap)
		fc.mu.Unlock()
	}
}

func TestWorkbenchShotsStatusMenu(t *testing.T) {
	for _, lang := range []string{"zh", "en", "ja"} {
		for _, dark := range []bool{false, true} {
			a := newTestApp(sampleClient())
			prepareMixedWaitingShot(a, prFilterAll, "", "")
			a.lang = lang
			a.prs.split = 242
			width, height := float32(800), float32(560)
			if lang == "zh" {
				a.prs.split = 342
				width, height = 1168, 720
			}
			tt := openTester(t, a.View, width, height, ui.TesterOptions{Dark: dark})
			settleFrames(tt)
			shot := func(mode string) {
				if dir := os.Getenv("MARGO_WORKBENCH_SHOTS"); dir != "" {
					if dark {
						mode += "-dark"
					}
					writePNG(t, filepath.Join(dir, "status-"+lang+"-"+mode+".png"), tt)
				}
			}
			shot("all")
			status, ok := tt.AccessByRole(ui.RoleMenuButton, a.T("queue.filter"))
			tab, found := tt.AccessByRole(ui.RoleTab, a.T("pr.all"))
			if !ok || !found || status.Offscreen || status.Bounds.Center().Y != tab.Bounds.Center().Y || status.Bounds.X < tab.Bounds.X+tab.Bounds.W {
				t.Fatalf("%s: status and tabs not on one row: %+v %+v", lang, status.Bounds, tab.Bounds)
			}
			tt.ClickAt(status.Bounds.Center())
			tt.Frame()
			settleFrames(tt)
			shot("menu")
			tt.Key(0, ui.KeyEscape)
			tt.Frame()
			settleFrames(tt)
			if a.prs.scope != "" || !a.prs.showHistory() {
				t.Fatal("dismissal changed filter")
			}
			pickStatus(t, tt, a, waitBucketButton(a, waitOther))
			shot("selected")
			q, ok := tt.AccessByRole(ui.RoleMenuButton, a.T("queue.filter"))
			if !ok || q.Offscreen || a.prs.wait != waitOther || q.Bounds.X < tab.Bounds.X+tab.Bounds.W {
				t.Fatalf("%s: active status clipped: %+v", lang, q.Bounds)
			}
			click(t, tt, a.T("pr.all"))
			if !a.prs.showHistory() {
				t.Fatal("All did not clear the specific status")
			}
		}
	}
}

func prepareMixedWaitingShot(a *App, filter int, scope queueScope, bucket waitBucket) {
	a.drain()
	now := time.Now()
	s := *a.snap
	// Replace the two simple sample waits with a realistic mixed waiting set.
	filtered := make([]api.WorkbenchPull, 0, len(s.PRs)+10)
	for _, row := range s.PRs {
		if row.Key.String() == "acme/web-app#2644" || row.Key.String() == "acme/web-app#3377" {
			continue
		}
		filtered = append(filtered, row)
	}
	for _, v := range mixedWaitingPRs(now) {
		filtered = append(filtered, api.WorkbenchPull{PRView: v, Review: api.DescribePull(v, nil)})
	}
	s.PRs = filtered
	s.Items = inbox(filtered, s.Drafts)
	s.Status.Concurrency, s.Status.Running = 5, 1
	a.snap = &s
	a.prs.filter, a.prs.filterChosen = filter, true
	a.prs.scope, a.prs.wait = scope, bucket
	a.prs.selected = "acme/web-app#15"
	if bucket == waitReady {
		a.prs.selected = "acme/web-app#11"
	}
}

func init() {
	extraShots["history"] = showSampleHistory
	extraShots["directions"] = showSampleDirections
	extraShots["worker-stream"] = showSampleWorkerStream
	extraShots["assistant-chat"] = func(a *App) { a.page = string(PageAssistant); populateSampleAssistantChat(a) }
	extraShots["repo-open"] = func(a *App) { a.page = string(PageRepos); a.repos.selected = "Acme/Web-App" }
	extraShots["pr-draft"] = func(a *App) { a.openPR("example/chat", 7); a.OpenURL = func(string) error { return nil } }
	extraShots["settings-providers"] = func(a *App) { a.page = string(PageSettings); a.settings.jump = "models" }
	extraShots["queue-waiting"] = func(a *App) {
		a.OpenURL = func(string) error { return nil }
		prepareMixedWaitingShot(a, prFilterActive, "", "")
	}
	extraShots["queue-waiting-en"] = func(a *App) {
		a.OpenURL = func(string) error { return nil }
		a.mu.Lock()
		a.lang = "en"
		a.mu.Unlock()
		prepareMixedWaitingShot(a, prFilterActive, queueWaiting, waitReady)
	}
}
