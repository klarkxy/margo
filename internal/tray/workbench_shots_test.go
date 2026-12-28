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
		{"draft", PagePRs, "en", func(a *App) { a.openPR("klarkxy/dorothy", 7) }},
		{"history-small", PageHistory, "zh", showSampleHistory},
		{"manual", PagePRs, "ja", func(a *App) { a.prs.manual.open = true }},
		{"reviewing", PagePRs, "zh", func(a *App) { a.openPR("klarkxy/margo", 414) }},
		{"directions-small", PagePRs, "zh", showSampleDirections},
		{"directions-retrying", PagePRs, "zh", showSampleRetryingWorkers},
		{"worker-stream-small", PagePRs, "zh", showSampleWorkerStream},
		{"queue-wait", PagePRs, "zh", func(a *App) {
			s := *a.snap
			s.Items = append([]PRItem(nil), s.Items...)
			for i := range s.Items {
				item := &s.Items[i]
				if item.Kind == kindQueued {
					item.Attention = attnBlocked
					item.Reason = string(policy.ReasonTokenBudgetRepo)
					item.View.Current = &engine.RunStatus{State: "candidate", NextAt: time.Now().Add(12 * time.Minute)}
					a.prs.selected = item.Key
				}
			}
			s.Status.Concurrency, s.Status.Running = 5, 6
			a.snap = &s
			a.selectQueue(queueWaiting)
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
			a.selectQueue(queueWaiting)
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
			a.selectQueue(queueFailed)
		}},
		{"workers", PagePRs, "zh", func(a *App) {
			a.openPR("klarkxy/margo", 414)
			s := *a.snap
			s.Live, s.LiveLoaded = sampleLiveWorkers(), true
			a.snap = &s
		}},
		{"workers-error", PagePRs, "zh", func(a *App) {
			a.openPR("klarkxy/margo", 414)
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
		{"repo-detail", PageRepos, "zh", func(a *App) { a.repos.selected = "Fei-Craft/DS-Bot" }},
		{"repo-expanded", PageRepos, "en", func(a *App) { a.repos.selected, a.repos.reviewOpen = "Fei-Craft/DS-Bot", true }},
		{"rules", PageRepos, "zh", func(a *App) { a.repos.tab = 1 }},
		{"edit-rule", PageRepos, "en", func(a *App) { a.repos.tab = 1; a.editRule(0) }},
		{"discover", PageRepos, "ja", func(a *App) {
			a.repos.editorRev, a.repos.discovery = a.cfg.revision, true
			a.repos.owners = []string{"klarkxy"}
		}},
		{"settings-review", PageSettings, "zh", func(a *App) { a.settings.jump = "review" }},
		{"settings-reviewer", PageSettings, "zh", func(a *App) { a.settings.search = "方向审查" }},
		{"settings-limits", PageSettings, "ja", func(a *App) { a.settings.jump = "limits" }},
		{"settings-schedule", PageSettings, "en", func(a *App) { a.settings.jump = "schedule" }},
		{"settings-general", PageSettings, "zh", func(a *App) { a.settings.jump = "general" }},
		{"settings-search", PageSettings, "zh", func(a *App) { a.settings.search = a.T("field.tokens") }},
		{"invite", PageRepos, "zh", func(a *App) {
			repo := &a.snap.Inventory.Repos[0]
			repo.Sources = []string{"invitation"}
			a.repos.selected, a.repos.inviteRepo = repo.Name, repo.Name
			a.repos.inviteIdentity, a.repos.invite = a.invitationLogin(), true
		}},
		{"cancel-review", PagePRs, "ja", func(a *App) {
			a.openPR("klarkxy/margo", 414)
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
				done()
			}
		})
	}
}
func sampleBatch(a *App) batchView {
	return batchView{open: true, revision: a.snap.Config.Revision, id: "sample", excluded: map[string]bool{}, preview: engine.BatchPreview{ID: "sample-preview", Account: a.identity(), Retryable: 1, Verify: 1, Items: []engine.BatchItem{
		{Key: mustKey("fei-craft/ds-bot#4616"), Status: "ready", AttemptID: "one", Head: "aaa111"},
		{Key: mustKey("klarkxy/doro#12"), Status: "verify", AttemptID: "two", Head: "bbb222"},
		{Key: mustKey("klarkxy/margo#414"), Status: "skipped", Reason: "head_changed", AttemptID: "three", Head: "ccc333"},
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
				Blocks:    []assistant.Block{{Kind: assistant.BlockText, Text: "把并发改成 2、审查强度设为标准，顺便给 klarkxy/margo 开启自动发布。"}},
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
							Summary: "This change enables automatic GitHub posting for klarkxy/margo.",
							Details: []string{"Publishing as @margorita", "+ klarkxy/margo", "repo:klarkxy/margo: watch=follow -> watch=include, auto_post=true"},
							Danger:  true,
						},
					}},
					{Kind: assistant.BlockText, Text: "已经将全局 **并发** 调整为 `2`，**审查强度** 设为 `medium`。\n\n为 `klarkxy/margo` 开启自动发布涉及直接向 GitHub 提交评论，请核对上方确认卡片后点击 **确认执行**。"},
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

func init() {
	extraShots["history"] = showSampleHistory
	extraShots["directions"] = showSampleDirections
	extraShots["worker-stream"] = showSampleWorkerStream
	extraShots["assistant-chat"] = func(a *App) { a.page = string(PageAssistant); populateSampleAssistantChat(a) }
	extraShots["repo-open"] = func(a *App) { a.page = string(PageRepos); a.repos.selected = "Fei-Craft/DS-Bot" }
	extraShots["pr-draft"] = func(a *App) { a.openPR("klarkxy/dorothy", 7); a.OpenURL = func(string) error { return nil } }
	extraShots["settings-providers"] = func(a *App) { a.page = string(PageSettings); a.settings.jump = "models" }
}
