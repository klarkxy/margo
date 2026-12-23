package tray

import (
	"context"
	"errors"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestWorkbenchShots(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude}}
	status := api.Status{Language: "zh", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion, Version: "dev"}
	status.Watch.Hour, status.Watch.HourLimit = 7, 20
	status.Watch.Day, status.Watch.DayLimit = 32, 100
	f := &fakeClient{status: status, cfg: cfg, hasCfg: true}
	m := NewModel(f)
	m.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
	shot := func(name string, w, h int) {
		t.Helper()
		if _, err := m.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		_ = ui.Render(m.View, w, h, 1)
		time.Sleep(90 * time.Millisecond)
		img := ui.Render(m.View, w, h, 1)
		file, err := os.Create(filepath.Join(dir, name+".png"))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if err = png.Encode(file, img); err != nil {
			t.Fatal(err)
		}
	}
	shot("start", 1180, 760)

	receipt := draft("unconfirmed-review")
	receipt.PublishIntent = &store.PublishIntent{ID: "verify-only"}
	closed := testPRView("o/r", receipt.Number)
	closed.State, closed.Reason, closed.Eligible = "closed", policy.ReasonClosed, false
	closed.Title = "fix: handle partial responses"
	f.prs, f.drafts = []engine.PRView{closed}, []store.Draft{receipt}
	shot("closed-inbox", 1180, 760)
	m.SetWBMode(wbModePRs)
	shot("closed-reconcile", 1180, 760)
	f.prs, f.drafts = nil, nil

	const repo = "klarkxy/margo"
	cfg.Model = "magpie/klarkxy/deepseek-v4.1-flash"
	cfg.Providers = []store.ProviderConfig{{Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1"}}
	cfg.Pools = map[string]store.PoolConfig{"daily": {Strategy: store.PoolStrategyFailover, Models: []string{cfg.Model, "magpie/qwen3-coder"}}}
	cfg.Routes = []store.RouteConfig{{
		Name:      "external-contributors",
		Repos:     []string{"klarkxy/*"},
		Authors:   []string{"CONTRIBUTOR"},
		Model:     "magpie/qwen3-coder",
		Intensity: store.IntensityHeavy,
		Effort:    "high",
	}}
	cfg.Repos = append(cfg.Repos, store.RepoConfig{Name: "klarkxy/ds-dot", WatchMode: store.RepoWatchInclude})
	f.cfg = cfg
	f.effective = api.EffectiveConfig{Notices: []store.ConfigNotice{
		{Field: "repos[2]", Code: store.NoticeLegacyPathOnlyRepo, Value: "D:/legacy/app"},
		{Field: "routes[0].repos[1]", Code: store.NoticeRoutePathPattern, Value: "D:/workspace/app"},
	}}
	f.providerStatuses = []api.ProviderStatus{{Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: cfg.Providers[0].BaseURL, KeySource: "magpie"}}
	f.providerModels = map[string][]llm.ProviderModel{"magpie": {{ID: "klarkxy/deepseek-v4.1-flash", ContextWindow: 131072}, {ID: "qwen3-coder", ContextWindow: 262144}}}
	usage := llm.Usage{UncachedInput: 50000, CacheRead: 150000, Output: 40000}
	f.metrics = api.Metrics{
		TotalJobs: 16, DoneJobs: 15, ErrorJobs: 1, SuccessRate: 0.9375, UsageJobs: 16, FinishedUsageJobs: 16, Usage: usage, CacheHitRate: 0.75, AvgDurationSec: 12.5, AvgTokSec: 32.0,
		ByModel: []api.ModelMetrics{{Model: cfg.Model, Runs: 16, UsageRuns: 16, Errors: 1, Usage: usage, CacheHitRate: 0.75, AvgDuration: 12.5, AvgTokSec: 32}},
		ByRepo:  []api.RepoMetrics{{Repo: repo, Runs: 16, UsageRuns: 16, Errors: 1, Usage: usage, AvgDuration: 12.5}},
		Doctor:  []store.DoctorResult{{Provider: "magpie", Model: "klarkxy/deepseek-v4.1-flash", Protocol: llm.ProtocolOpenAIResponses, SystemOK: true, ToolsOK: true, CacheOK: true, CheckedAt: time.Now()}},
	}
	m = NewModel(f)
	m.SetWindowVisible(true)
	m.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}

	d := draft("example")
	d.Owner, d.Repo, d.Number, d.HeadSHA = "klarkxy", "margo", 154, "32cca84"
	d.Assessment = &finding.Assessment{
		Verdict:   "approved",
		Summary:   "核验了 `internal/tray/model.go` 的草稿选中态刷新链路与 `internal/tray/view.go` 的失败回退缓存，确认跨仓库切换时保留本地筛选状态。",
		Direction: "将异步拉取序号收口至 `Model` 状态锁统一校验，避免了在视图渲染层分散比对草稿 ID，分层边界清晰且维护成本低。",
	}
	d.Findings = []finding.Finding{
		{ID: "race", Kind: finding.KindBug, Severity: finding.SeverityHigh, Path: "internal/tray/model.go", StartLine: 983, EndLine: 991, Title: "切换仓库后，较早返回的请求可能覆盖当前草稿", Scenario: "前一个请求晚于新请求完成时，界面仍会写入旧结果。", Fix: "在写入前核对草稿 ID 和请求序号。"},
		{ID: "cache", Kind: finding.KindBug, Severity: finding.SeverityMedium, Path: "internal/tray/view.go", StartLine: 218, EndLine: 223, Title: "刷新失败时清空了上次可用的结果"},
		{ID: "timeout", Kind: finding.KindInvestigate, Severity: finding.SeverityLow, Path: "internal/api/client.go", StartLine: 77, EndLine: 80, Title: "确认慢速连接下的超时策略是否符合预期"},
	}
	other := draft("other")
	other.Owner, other.Repo, other.Number = "klarkxy", "margo", 151
	f.drafts = []store.Draft{d, other}
	a := testAttempt("run-154", repo, 154, state.OutcomeSucceeded)
	a.Head, a.DraftID = d.HeadSHA, d.ID
	a.Model, a.ModelSource = cfg.Model, "route external-contributors"
	a.Params = &state.ReviewParams{Effort: "high", Plan: "groups", Intensity: string(store.IntensityHeavy), Timeout: "20m", Full: true}
	a.Usage = &state.Usage{UncachedInput: 52000, CacheRead: 148000, CacheWrite: 9000, Output: 38000, Reasoning: 12000}
	a.Perf = &state.Perf{Subprocs: 18, PeakSubprocs: 5, SubprocCPUMs: 21400, ToolCalls: 43, ToolMs: 9700, Samples: 42, SysCPUSum: 1260, SysCPUPeak: 61}
	a.Publish = &state.Publication{Status: "posted", ReviewID: 701, HTMLURL: "https://github.com/klarkxy/margo/pull/154#pullrequestreview-701"}
	b := testRunningAttempt("run-155", repo, 155)
	b.Stage = "review"
	failed := errorPRView(repo, 152, "run-152")
	failed.Title = "fix(api): restore offline state"
	failed.Last.Error = "context deadline exceeded\nplanner stream ended before the final response"
	f.attempts = []engine.AttemptView{b, a, *failed.Last}
	f.prs = []engine.PRView{testPRView(repo, 154), testPRView(repo, 151), failed, testPRView(repo, 155), testPRView(repo, 156)}
	f.prs[0].Head, f.prs[0].Title, f.prs[0].Author = d.HeadSHA, "fix(tray): keep draft selection across refreshes", "klarkxy"
	f.prs[0].Last = &a
	f.prs[0].Current = &engine.RunStatus{State: "done", Latest: &a, Attempts: 1}
	f.prs[1].Title = "feat(engine): reuse review checkpoints"
	f.prs[1].Current = &engine.RunStatus{State: "done", Attempts: 1}
	f.prs[2].Current = &engine.RunStatus{State: "failed", Latest: failed.Last, LastFailure: failed.Last, Attempts: 1}
	f.prs[3].Title = "feat(tray): stream active review status"
	f.prs[3].Running = &b
	f.prs[3].Current = &engine.RunStatus{State: "running", Latest: &b, Attempts: 1}
	f.prs[4].Title = "chore(queue): schedule queued review"
	f.prs[4].Request = &state.Request{Via: "tray"}
	f.prs[4].Current = &engine.RunStatus{State: "candidate"}
	m.Select(repo, 154)
	shot("review", 1180, 760)
	m.historyDraft = d.ID
	shot("history", 1180, 760)
	m.historyDraft = ""
	m.compactDetail = true
	shot("compact", 480, 750)
	m.compactDetail = false
	shot("list", 360, 550)
	m.themeMode = 1
	shot("light", 1180, 760)
	m.themeMode = 2
	m.SetWBMode(wbModePRs)
	shot("pulls", 1180, 760)
	m.historyDraft = d.ID
	shot("pullHistory", 1180, 760)
	m.historyDraft = ""
	for i, name := range []string{"pending", "active", "errors"} {
		m.filterTab = i + 1
		shot(name, 1180, 760)
		if i == 0 {
			m.historyDraft = d.ID
			shot("pendingHistory", 1180, 760)
			m.historyDraft = ""
		}
	}
	m.filterTab = 0
	m.Select(repo, 154)
	m.navigate(navRuns)
	shot("jobs", 1180, 760)
	m.selectedAttempt = a
	shot("jobsDetail", 1180, 760)
	m.compactDetail = true
	shot("jobsDetailCompact", 480, 750)
	m.compactDetail = false
	m.selectedAttempt = *failed.Last
	shot("jobsDetailFailed", 1180, 760)
	m.compactDetail = true
	shot("jobsDetailNarrow", 360, 550)
	m.compactDetail = false
	m.selectedAttempt = engine.AttemptView{}
	for _, qf := range []struct {
		filter int
		name   string
	}{
		{queueFilterRunning, "jobsRunning"},
		{queueFilterWaiting, "jobsWaiting"},
		{queueFilterFailed, "jobsFailed"},
		{queueFilterDone, "jobsDone"},
	} {
		matched := false
		for _, pr := range f.prs {
			if matchesQueueFilter(pr, qf.filter) {
				matched = true
				break
			}
		}
		if !matched {
			t.Fatalf("%s shot fixture has no matching PR for filter %d", qf.name, qf.filter)
		}
		m.queueFilter = qf.filter
		shot(qf.name, 1180, 760)
	}
	m.queueFilter = queueFilterAll
	shot("jobsCompact", 480, 750)
	shot("jobsNarrow", 360, 550)
	m.navigate(navRuns)
	m.setManualReviewOpen(true)
	m.enqueuePR = "#154"
	m.selectedEnqRepo = repo
	shot("manual", 1180, 760)
	shot("manualCompact", 480, 750)
	shot("manualNarrow", 360, 550)
	m.setManualReviewOpen(false)
	m.SetActivePage(PageRepos)
	shot("repos", 1180, 760)
	m.repoTab = reposDiscovery
	shot("discovery", 1180, 760)
	m.repoTab = reposScope
	shot("scope", 1180, 760)
	m.repoTab = reposRoutes
	m.previewOpen = true
	m.runPreviewRepo = "klarkxy/margo"
	m.runPreviewAuthor = "alice"
	for i, role := range knownRoles {
		if role == "CONTRIBUTOR" {
			m.runPreviewRoleIdx = i + 1
		}
	}
	shot("routes", 1180, 760)
	m.navigate(navModels)
	shot("default-model", 1180, 760)
	shot("default-model-compact", 480, 750)
	shot("default-model-narrow", 360, 550)
	m.modelTab = modelsProviders
	shot("providers", 1180, 760)
	shot("providers-compact", 480, 750)
	shot("providers-narrow", 360, 550)
	m.modelTab = modelsPools
	shot("pools", 1180, 760)
	shot("pools-compact", 480, 750)
	shot("pools-narrow", 360, 550)
	m.navigate(navTelemetry)

	shot("usage", 1180, 760)
	m.telemetryTab = telemetryResources
	shot("resources", 1180, 760)
	m.navigate(navSettings)
	for i, name := range []string{"params", "poll", "publish", "general"} {
		m.SetConfigSubPage(ConfigSubReview + i)
		shot(name, 1180, 760)
	}
	// T13 preview opt-in states for wide, compact and narrow windows.
	m.SetConfigSubPage(ConfigSubReview)
	m.prPreview = prPreviewPicker{}
	shot("settings-preview-closed-1180x760", 1180, 760)
	m.prPreview.open = true
	shot("settings-preview-open-1180x760", 1180, 760)
	m.executionOpen = true
	shot("settings-preview-open-480x750", 480, 750)
	shot("settings-preview-open-360x550", 360, 550)
	m.SetConfigSubPage(ConfigSubPolling)
	m.executionOpen = false
	m.advPollingOpen = true
	m.prPreview.showAll = true
	shot("polling-preview-open-1180x760", 1180, 760)
	m.prPreview = prPreviewPicker{}
	m.advPollingOpen = false

	shot("config", 740, 740)

	f.cfg.Watch.Owners = []string{"klarkxy"}
	f.cfg.Repos = []store.RepoConfig{{Name: "klarkxy/margo", Watch: true, Model: "local", Effort: "high"}, {Name: " Klarkxy/Margo ", WatchMode: store.RepoWatchExclude}}
	m = NewModel(f)
	m.SetActivePage(PageRepos)
	m.SetWindowVisible(true)
	shot("discovery-conflict", 1180, 760)
	f.cfg.Repos = nil
	f.cfg.Watch.Owners = []string{"klarkxy"}
	f.inventory = discoveryF58(false)
	m = NewModel(f)
	m.SetActivePage(PageRepos)
	m.SetWindowVisible(true)
	shot("discovery-f58", 1180, 760)
	m.cfgForm.Repos = []store.RepoConfig{{Name: "example/preview", WatchMode: store.RepoWatchExclude}}
	m.stageConfigEdit()
	m.inventoryFilter, m.repoQuery = inventoryExcluded, "preview"
	shot("discovery-staged", 820, 740)
	m.cfgForm.Repos = nil
	m.stageConfigEdit()
	m.SetActivePage(PageRuns)
	m.enqueueAdvOpen, m.selectedEnqRepo, m.enqueuePR = true, "example/preview", "#12"
	f.status.WatchedRepos = []string{"example/preview", "example/tools"}
	f.watchErr = &api.Error{Status: 503, Message: "Inventory temporarily unavailable (503)"}
	shot("discovery-manual-fallback", 820, 740)
	f.watchErr, f.status.WatchedRepos = nil, nil
	m.enqueueAdvOpen, m.selectedEnqRepo, m.enqueuePR = false, "", ""
	m.SetActivePage(PageRepos)
	m.repoQuery = "DeepSeek"
	m.inventoryFilter = inventoryAll
	shot("discovery-fork", 480, 750)
	m.repoQuery = ""
	m.inventoryFilter = inventoryWatched
	f.inventory.Summary.Success = 0
	f.inventory.Summary.Blocked = 22
	f.inventory.State = "partial"
	for i, r := range f.inventory.Repos {
		if r.InScope {
			r.Scan = "blocked"
			r.ReadPulls = "no_access"
			r.LastOpenCount = r.OpenCount
			r.OpenCount = nil
			r.Stale = true
			f.inventory.Repos[i] = r
		}
	}
	shot("discovery-blocked", 820, 740)
	f.inventory = discoveryF58(true)
	f.inventory.Repos = nil
	f.inventory.Summary = api.WatchSummary{}
	shot("discovery-empty", 820, 740)
	f.inventory = discoveryF58(false)
	f.prs = []engine.PRView{{Key: state.NewPRKey("klarkxy", "dsh-spaces", 61), Title: "Verify discovery status", State: "open", VerificationPending: true}}
	f.attempts = nil
	f.drafts = nil
	m.JumpToPR("klarkxy/dsh-spaces", 61)
	shot("discovery-verification", 1180, 760)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubPublish)
	shot("discovery-settings", 1180, 760)
	if err := m.prepareAutoPostConfirmation()(t.Context()); err != nil {
		t.Fatal(err)
	}
	shot("discovery-confirm", 1180, 760)
	shot("discovery-confirm-compact", 480, 660)

	// Unified configuration draft and cross-page action bar states.
	saveState := func(name string, w, h int) {
		t.Helper()
		_ = ui.Render(m.View, w, h, 1)
		time.Sleep(90 * time.Millisecond)
		img := ui.Render(m.View, w, h, 1)
		file, err := os.Create(filepath.Join(dir, name+".png"))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if err = png.Encode(file, img); err != nil {
			t.Fatal(err)
		}
	}
	draftCfg := store.DefaultConfig()
	draftCfg.Model = "magpie/klarkxy/deepseek-v4.1-flash"
	draftCfg.Providers = []store.ProviderConfig{{Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1"}}
	draftCfg.Repos = []store.RepoConfig{{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude}, {Name: "klarkxy/ds-dot", WatchMode: store.RepoWatchInclude}}
	draftCfg.Watch.Owners = []string{"klarkxy"}
	draftClient := &crossPageClient{
		fakeClient: fakeClient{
			status: status,
			cfg:    draftCfg,
			hasCfg: true,
			effective: api.EffectiveConfig{Notices: []store.ConfigNotice{
				{Field: "repos[2]", Code: store.NoticeLegacyPathOnlyRepo, Value: "D:/legacy/app"},
			}},
			providerStatuses: []api.ProviderStatus{{Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: draftCfg.Providers[0].BaseURL, KeySource: "magpie"}},
			providerModels: map[string][]llm.ProviderModel{"magpie": {
				{ID: "klarkxy/deepseek-v4.1-flash", ContextWindow: 131072},
				{ID: "qwen3-coder", ContextWindow: 262144},
			}},
		},
		revision: "r1",
	}
	m = NewModel(draftClient)
	m.SetWindowVisible(true)
	m.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
	m.SetActivePage(PageRepos)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	m.cfgForm.Repos[0].Effort = "high"
	m.stageConfigEdit()
	m.cfgForm.Model = "magpie/qwen3-coder"
	m.stageConfigEdit()
	m.cfgForm.Concurrency = "3"
	m.stageConfigEdit()
	m.cfgForm.LogsKeepDays = "30"
	m.stageConfigEdit()
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubPolling)
	saveState("draft-pending-wide", 1180, 760)
	saveState("draft-pending-compact", 480, 750)
	saveState("draft-pending-narrow", 360, 550)
	m.changesOpen = true
	saveState("draft-changes-wide", 1180, 760)
	saveState("draft-changes-compact", 480, 750)
	saveState("draft-changes-narrow", 360, 550)
	m.changesOpen = false
	m.cfgForm.Concurrency = "-2"
	m.stageConfigEdit()
	m.saveForm()
	saveState("draft-validation-wide", 1180, 760)
	saveState("draft-validation-compact", 480, 750)
	saveState("draft-validation-narrow", 360, 550)
	draftClient.mu.Lock()
	draftClient.revision = "r2"
	draftClient.mu.Unlock()
	m.cfgForm.Concurrency = "3"
	m.stageConfigEdit()
	m.saveForm()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, conflicts := draftClient.counts()
		if conflicts > 0 && m.configApplyError() != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	saveState("draft-conflict-wide", 1180, 760)
	saveState("draft-conflict-compact", 480, 750)
	saveState("draft-conflict-narrow", 360, 550)

	partialCfg := store.DefaultConfig()
	partialCfg.Repos = append([]store.RepoConfig(nil), draftCfg.Repos...)
	pf := &fakeClient{
		status:  status,
		cfg:     partialCfg,
		hasCfg:  true,
		saveErr: errors.New("configuration write failed"),
	}
	m = NewModel(pf)
	m.SetWindowVisible(true)
	m.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubReview)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	m.cfgForm.LogsKeepDays = "30"
	m.stageConfigEdit()
	m.Redraw = func() {}
	m.saveForm()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && m.configApplyError() == nil {
		time.Sleep(5 * time.Millisecond)
	}
	saveState("draft-partial-wide", 1180, 760)

	repairCfg := store.DefaultConfig()
	repairCfg.Repos = append([]store.RepoConfig(nil), draftCfg.Repos...)
	rf := &configReadClient{
		fakeClient: fakeClient{status: status, cfg: repairCfg, hasCfg: true},
		snapshot:   api.ConfigSnapshot{Config: repairCfg, Path: "/tmp/margo/config.json", Revision: "corrupt"},
		err:        &api.Error{Status: 400, Message: "invalid idle_timeout"},
	}
	m = NewModel(rf)
	m.SetWindowVisible(true)
	m.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubReview)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	saveState("draft-repair-wide", 1180, 760)
	saveState("draft-repair-compact", 480, 750)

	saving, proceed := make(chan struct{}), make(chan struct{})
	initialCfg := store.DefaultConfig()
	initialCfg.Repos = append([]store.RepoConfig(nil), draftCfg.Repos...)
	sf := &revisionClient{fakeClient: fakeClient{status: status, cfg: initialCfg, hasCfg: true}, revision: "initial", saving: saving, proceed: proceed}
	m = NewModel(sf)
	m.SetWindowVisible(true)
	m.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubReview)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	m.cfgForm.LogsKeepDays = "30"
	m.stageConfigEdit()
	m.Redraw = func() {}
	m.saveForm()
	<-saving
	saveState("draft-saving-wide", 1180, 760)
	close(proceed)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && m.configSaveInFlight() {
		time.Sleep(5 * time.Millisecond)
	}
	saveState("draft-applied-wide", 1180, 760)

	// Shell states for window, navigation, status and warnings.
	{
		shellStatus := func(lang, version string) api.Status {
			st := api.Status{Language: lang, Version: version, APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}
			st.Watch.Hour, st.Watch.HourLimit = 7, 20
			st.Watch.Day, st.Watch.DayLimit = 32, 100
			return st
		}
		shellCfg := store.DefaultConfig()
		shellCfg.Model = "magpie/klarkxy/deepseek-v4.1-flash"
		shellCfg.Providers = []store.ProviderConfig{{Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1"}}
		shellCfg.Watch.AutoPost = false
		shellCfg.Repos = []store.RepoConfig{{Name: repo, WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(true)}}
		shellShot := func(name string, sm *Model, w, h int, refresh bool) {
			t.Helper()
			if refresh {
				_, _ = sm.Refresh(context.Background())
			}
			_ = ui.Render(sm.View, w, h, 1)
			time.Sleep(90 * time.Millisecond)
			img := ui.Render(sm.View, w, h, 1)
			file, err := os.Create(filepath.Join(dir, name+".png"))
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if err = png.Encode(file, img); err != nil {
				t.Fatal(err)
			}
		}
		sf := &fakeClient{status: shellStatus("zh", "v2.0.0"), cfg: shellCfg, hasCfg: true}
		sm := NewModel(sf)
		sm.SetWindowVisible(true)
		sm.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
		shellShot("shell-online", sm, 1180, 760, true)
		sf.status.Paused = true
		shellShot("shell-paused-1180x760", sm, 1180, 760, true)
		sf.status.Paused = false
		sm.SetActivePage(PageConfig)
		sm.SetConfigSubPage(ConfigSubPublish)
		shellShot("shell-settings-publish-1180x760", sm, 1180, 760, true)
		sm.SetActivePage(PageWorkbench)
		sf.status.Version = "0.1.0"
		sf.attemptsErr = errors.New("jobs unavailable")
		sf.effective = api.EffectiveConfig{Notices: []store.ConfigNotice{
			{Field: "repos[2]", Code: store.NoticeLegacyPathOnlyRepo, Value: "D:/legacy/app"},
			{Field: "routes[0].repos[1]", Code: store.NoticeRoutePathPattern, Value: "D:/workspace/app"},
		}}
		shellShot("shell-warnings-1180x760", sm, 1180, 760, true)
		sm.warningsOpen = true
		shellShot("shell-warnings-expanded-1180x760", sm, 1180, 760, true)
		sm.warningsOpen = false
		shellShot("shell-warnings-480x750", sm, 480, 750, true)
		sfWarning := &fakeClient{status: sf.status, cfg: shellCfg, hasCfg: true, statusErr: errors.New("service unreachable")}
		smOff := NewModel(sfWarning)
		smOff.SetWindowVisible(true)
		smOff.WindowControls = sm.WindowControls
		smOff.StartService = func() {}
		shellShot("shell-offline-1180x760", smOff, 1180, 760, true)
		shellShot("shell-offline-360x550", smOff, 360, 550, true)
		now := time.Now()
		healthStatus := shellStatus("zh", "v2.0.0")
		healthStatus.Health = &api.DaemonHealth{Readiness: api.DaemonReady, DiscoveryPaused: true, LastSuccessfulPollAt: &now}
		sfHealth := &fakeClient{status: healthStatus, cfg: shellCfg, hasCfg: true}
		smHealth := NewModel(sfHealth)
		smHealth.SetWindowVisible(true)
		smHealth.WindowControls = sm.WindowControls
		shellShot("shell-status-details-480x750", smHealth, 480, 750, true)
		smHealth.statusHealthOpen = true
		shellShot("shell-status-details-open-480x750", smHealth, 480, 750, false)
		shellShot("shell-status-details-360x550", smHealth, 360, 550, false)
	}

	// Default-model empty and pool states at wide and narrow sizes.
	emptyClient := &fakeClient{status: status, cfg: store.DefaultConfig(), hasCfg: true}
	m = NewModel(emptyClient)
	m.SetWindowVisible(true)
	m.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubModel)
	m.modelTab = modelsDefault
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	saveState("default-model-empty-1180x760", 1180, 760)
	saveState("default-model-empty-360x550", 360, 550)
	poolCfg := store.DefaultConfig()
	poolCfg.Providers = []store.ProviderConfig{{Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1"}}
	poolCfg.Pools = map[string]store.PoolConfig{"daily": {Strategy: store.PoolStrategyFailover, Models: []string{"magpie/model-a"}}}
	poolCfg.Model = "@daily"
	poolClient := &fakeClient{
		status: status, cfg: poolCfg, hasCfg: true,
		providerStatuses: []api.ProviderStatus{{Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1", KeySource: "magpie"}},
		providerModels:   map[string][]llm.ProviderModel{"magpie": {{ID: "model-a"}}},
	}
	m = NewModel(poolClient)
	m.SetWindowVisible(true)
	m.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubModel)
	m.modelTab = modelsDefault
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	saveState("default-model-pool-1180x760", 1180, 760)
	saveState("default-model-pool-480x750", 480, 750)
	saveState("default-model-pool-360x550", 360, 550)
}
