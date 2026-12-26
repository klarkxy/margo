package tray

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// fakeClient is an in-memory service for tests. Fields hold canned answers;
// calls records the actions taken. Tests may change fields between frames
// while holding mu.
type fakeClient struct {
	mu sync.Mutex

	offline   bool
	status    api.Status
	prs       []engine.PRView
	drafts    []store.DraftSummary
	full      map[string]store.Draft
	attempts  map[string][]engine.AttemptView // by PR key string
	config    api.ConfigSnapshot
	effective api.EffectiveConfig
	inventory api.WatchInventory
	auth      api.GitHubAuthStatus
	providers []api.ProviderStatus
	models    map[string][]llm.ProviderModel
	metrics   api.Metrics
	perfSnap  perf.Snapshot
	live      api.LiveSnapshot
	preview   api.WatchPreview

	saveErr error
	calls   []string
}

var errOffline = api.ErrNotRunning

func (f *fakeClient) record(call string) {
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
}

func (f *fakeClient) called(call string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == call {
			return true
		}
	}
	return false
}

func (f *fakeClient) down() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.offline
}

func (f *fakeClient) Status(context.Context) (api.Status, error) {
	if f.down() {
		return api.Status{}, errOffline
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status, nil
}

func (f *fakeClient) PRsWithInventory(context.Context) ([]engine.PRView, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]engine.PRView(nil), f.prs...), f.status.InventoryVersion, nil
}

func (f *fakeClient) PRAttempts(_ context.Context, key state.PRKey, _ int) ([]engine.AttemptView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]engine.AttemptView(nil), f.attempts[key.String()]...), nil
}

func (f *fakeClient) Attempt(_ context.Context, id string) (engine.AttemptView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, list := range f.attempts {
		for _, a := range list {
			if a.ID == id {
				return a, nil
			}
		}
	}
	return engine.AttemptView{}, errors.New("not found")
}

func (f *fakeClient) RequestReview(_ context.Context, pr string, _ state.ReviewParams, _ string) (state.PRKey, string, error) {
	f.record("review " + pr)
	key, err := state.ParsePRKey(pr)
	return key, "req-1", err
}

func (f *fakeClient) CancelReview(_ context.Context, pr string) error {
	f.record("cancel " + pr)
	return nil
}

func (f *fakeClient) PreviewBatchRetry(context.Context, engine.BatchFilter) (engine.BatchPreview, error) {
	f.record("batch preview")
	return engine.BatchPreview{ID: "batch-preview", Retryable: 2}, nil
}

func (f *fakeClient) CommitBatchRetry(_ context.Context, commit engine.BatchCommit) (engine.BatchProgress, error) {
	f.record("batch commit")
	return engine.BatchProgress{BatchID: "batch-1"}, nil
}

func (f *fakeClient) Drafts(context.Context) ([]store.DraftSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]store.DraftSummary(nil), f.drafts...), nil
}

func (f *fakeClient) DraftPreview(_ context.Context, id string, _ []string) (store.Draft, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.full[id]
	if !ok {
		return store.Draft{}, "", store.ErrDraftNotFound
	}
	return d, "## Margo review\n\nPreview of the comment body.", nil
}

func (f *fakeClient) PostDraft(_ context.Context, id string, _ []string) (runner.PostResult, error) {
	f.record("post " + id)
	return runner.PostResult{ReviewID: 1, HTMLURL: "https://github.com/o/r/pull/1#review"}, nil
}

func (f *fakeClient) ReconcileDraft(_ context.Context, id, _ string) (runner.PostResult, error) {
	f.record("reconcile " + id)
	return runner.PostResult{Reconciled: true}, nil
}

func (f *fakeClient) DiscardDraft(_ context.Context, id string) error {
	f.record("discard " + id)
	return nil
}

func (f *fakeClient) Pause(context.Context) error  { f.record("pause"); return nil }
func (f *fakeClient) Resume(context.Context) error { f.record("resume"); return nil }

func (f *fakeClient) WatchRepos(context.Context) (api.WatchInventory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inventory, nil
}

func (f *fakeClient) RefreshWatch(context.Context) (api.WatchRefresh, error) {
	f.record("refresh watch")
	return api.WatchRefresh{RefreshID: "r1", State: "running"}, nil
}

func (f *fakeClient) AcceptRepoInvitation(_ context.Context, repo string) (api.AcceptInvitationResult, error) {
	f.record("accept " + repo)
	return api.AcceptInvitationResult{Repo: repo}, nil
}

func (f *fakeClient) PreviewWatch(context.Context, store.Config, string) (api.WatchPreview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.preview, nil
}

func (f *fakeClient) Config(context.Context) (api.ConfigSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.config, nil
}

func (f *fakeClient) ConfigEffective(context.Context) (api.EffectiveConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.effective, nil
}

func (f *fakeClient) SaveConfig(_ context.Context, cfg store.Config, revision string) (api.ConfigSnapshot, error) {
	f.record("save config")
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saveErr != nil {
		return api.ConfigSnapshot{}, f.saveErr
	}
	f.config.Config = cfg
	f.config.Revision = revision + "+1"
	return f.config, nil
}

func (f *fakeClient) authCall(call string) (api.GitHubAuthStatus, error) {
	f.record(call)
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.auth, nil
}

func (f *fakeClient) GitHubAuth(context.Context, bool, bool) (api.GitHubAuthStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.auth, nil
}
func (f *fakeClient) ImportDefaultGitHub(_ context.Context, login string) (api.GitHubAuthStatus, error) {
	return f.authCall("import " + login)
}
func (f *fakeClient) LoginGitHubToken(context.Context, string) (api.GitHubAuthStatus, error) {
	return f.authCall("token login")
}
func (f *fakeClient) StartGitHubWebLogin(context.Context) (api.GitHubAuthStatus, error) {
	return f.authCall("web login")
}
func (f *fakeClient) CancelGitHubWebLogin(context.Context, string) (api.GitHubAuthStatus, error) {
	return f.authCall("cancel web login")
}
func (f *fakeClient) SelectGitHubAccount(_ context.Context, login string) (api.GitHubAuthStatus, error) {
	return f.authCall("select " + login)
}
func (f *fakeClient) DeleteGitHubAccount(_ context.Context, login string) (api.GitHubAuthStatus, error) {
	return f.authCall("delete " + login)
}

func (f *fakeClient) Metrics(context.Context) (api.Metrics, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.metrics, nil
}

func (f *fakeClient) MetricsRange(_ context.Context, window string) (api.Metrics, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.metrics
	m.Range = window
	return m, nil
}

func (f *fakeClient) Perf(context.Context) (perf.Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.perfSnap, nil
}

func (f *fakeClient) Live(context.Context) (api.LiveSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.live, nil
}

func (f *fakeClient) Providers(context.Context) ([]api.ProviderStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]api.ProviderStatus(nil), f.providers...), nil
}

func (f *fakeClient) SetProviderKey(_ context.Context, name, _ string) (api.ProviderStatus, error) {
	f.record("set key " + name)
	return api.ProviderStatus{Name: name, KeySource: "keyring"}, nil
}

func (f *fakeClient) DeleteProviderKey(_ context.Context, name string) (api.ProviderStatus, error) {
	f.record("delete key " + name)
	return api.ProviderStatus{Name: name}, nil
}

func (f *fakeClient) ProviderModels(_ context.Context, name string, _ bool) ([]llm.ProviderModel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.models[name], nil
}

func (f *fakeClient) ProbeProvider(_ context.Context, name, model string) ([]store.DoctorResult, string, error) {
	f.record("probe " + name + " " + model)
	return nil, model, nil
}

// Sample data --------------------------------------------------------------

func mustKey(s string) state.PRKey {
	k, err := state.ParsePRKey(s)
	if err != nil {
		panic(err)
	}
	return k
}

// sampleClient is a service in a typical busy state, used by tests and
// screenshots.
func sampleClient() *fakeClient {
	now := time.Now()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	f := &fakeClient{
		full:     map[string]store.Draft{},
		attempts: map[string][]engine.AttemptView{},
		models:   map[string][]llm.ProviderModel{},
	}
	poll := ago(40 * time.Second)
	f.status = api.Status{
		Version: "v0.9.0", APIVersion: 3, Language: "zh-CN", Readiness: api.DaemonReady,
		InventoryVersion: "inv-1", Concurrency: 10, Running: 2,
		Health: &api.DaemonHealth{Readiness: api.DaemonReady, LastSuccessfulPollAt: &poll},
	}
	f.status.Watch.Hour, f.status.Watch.HourLimit = 13, 1000
	f.status.Watch.Day, f.status.Watch.DayLimit = 468, 10000
	f.status.Watch.DayTokens = 5_359_670_000

	attempt := func(id, pr, outcome string, start time.Duration, dur time.Duration) engine.AttemptView {
		a := engine.AttemptView{ID: id, PR: pr, Head: "aaa111", Trigger: policy.TriggerWatch, Model: "@daily",
			StartedAt: ago(start), Outcome: outcome, Usage: &state.Usage{UncachedInput: 3_100_000, Output: 42_000}}
		if outcome != "" && outcome != "running" {
			a.FinishedAt = a.StartedAt.Add(dur)
		}
		return a
	}
	running := attempt("att-run", "klarkxy/margo#414", "", 4*time.Minute, 0)
	running.Stage = "reviewing"
	failed := attempt("att-fail", "fei-craft/ds-bot#4616", state.OutcomeFailed, 30*time.Minute, 11*time.Minute)
	failed.ErrorClass, failed.Error = policy.ErrClassTimeout, "review direction 3/5 timed out after 20m"
	done := attempt("att-done", "klarkxy/doro#12", state.OutcomeSucceeded, 3*time.Hour, 9*time.Minute)
	done.DraftID = "draft-doro-12"
	ready := attempt("att-ready", "klarkxy/dorothy#7", state.OutcomeSucceeded, 50*time.Minute, 12*time.Minute)
	ready.DraftID = "draft-dorothy-7"

	pr := func(key, title, author, st string, reason policy.Reason) engine.PRView {
		return engine.PRView{Key: mustKey(key), Title: title, Author: author, Head: "aaa111", State: "open",
			Tracked: true, Eligible: true, Reason: reason, Current: &engine.RunStatus{State: st, Reason: string(reason)}}
	}
	p1 := pr("klarkxy/margo#414", "docs: reposition README around CLI core", "klarkxy", "running", "")
	p1.Running, p1.Current.Latest = &running, &running
	p2 := pr("fei-craft/ds-bot#4616", "fix(code-mode): harden IPC slot restoration", "alice", "failed", policy.ReasonFailed)
	p2.Last, p2.Current.Latest, p2.Current.LastFailure, p2.Current.Attempts = &failed, &failed, &failed, 3
	p3 := pr("klarkxy/dorothy#7", "feat: add streaming replies", "bob", "done", policy.ReasonAlreadyReviewed)
	p3.Last, p3.Current.Latest = &ready, &ready
	p4 := pr("fei-craft/ds-bot#2644", "fix(app): show a notice for long-running MCP tool calls", "carol", "ci", policy.ReasonChecksPending)
	p4.Action, p4.At = policy.ActionWait, now.Add(25*time.Minute)
	p5 := pr("klarkxy/doro#12", "refactor: split code mode runtime", "klarkxy", "done", policy.ReasonAlreadyReviewed)
	p5.Last, p5.Current.Latest = &done, &done
	p6 := pr("klarkxy/novel-net#8", "chore: bump deps", "dependabot", "filtered", policy.ReasonRuleSkip)
	p6.Action = policy.ActionIdle
	p7 := pr("fei-craft/ds-bot#3377", "feat(sidebar): show CLI Bot identity and role tags", "dave", "candidate", policy.ReasonDebounce)
	p7.Action, p7.At = policy.ActionWait, now.Add(3*time.Minute)
	f.prs = []engine.PRView{p1, p2, p3, p4, p5, p6, p7}

	f.attempts[p2.Key.String()] = []engine.AttemptView{failed, attempt("att-fail-0", p2.Key.String(), state.OutcomeFailed, 2*time.Hour, 10*time.Minute)}
	f.attempts[p3.Key.String()] = []engine.AttemptView{ready}
	f.attempts[p5.Key.String()] = []engine.AttemptView{done}

	f.drafts = []store.DraftSummary{
		{ID: "draft-dorothy-7", Owner: "klarkxy", Repo: "dorothy", Number: 7, Title: p3.Title, HeadSHA: "aaa111",
			Status: store.DraftOpen, CreatedAt: ready.FinishedAt, PostableCount: 3,
			FindingCounts: map[string]int{"critical": 1, "error": 1, "warning": 1}},
		{ID: "draft-doro-12", Owner: "klarkxy", Repo: "doro", Number: 12, Title: p5.Title, HeadSHA: "aaa111",
			Status: store.DraftPosted, CreatedAt: done.FinishedAt, PostedAt: done.FinishedAt.Add(time.Minute),
			PostedHTMLURL: "https://github.com/klarkxy/doro/pull/12#pullrequestreview-1", FindingCounts: map[string]int{"warning": 2}},
	}

	f.config = api.ConfigSnapshot{Revision: "rev-1", Path: `C:\Users\me\.margo\config.json`, ActiveGitHubUser: "margorita",
		Config: store.Config{
			Model: "@daily", Effort: "", Language: "zh-CN", Concurrency: 10, Plan: "",
			Watch: store.WatchConfig{Interval: "2m", Debounce: "5m", MaxJobs: 10, JobTimeout: "90m", AutoPost: true,
				Owners: []string{"klarkxy", "Fei-Craft"}, Limits: store.WatchLimitsConfig{PerHour: 1000, PerDay: 10000}},
			Providers: []store.ProviderConfig{{Name: "deepseek", Protocol: "openai-chat", BaseURL: "https://api.deepseek.com"}},
			Pools:     map[string]store.PoolConfig{"daily": {Models: []string{"deepseek/deepseek-chat"}}},
			Repos: []store.RepoConfig{
				{Name: "Fei-Craft/DS-Bot", Model: "@daily", MaxLines: 5000},
				{Name: "klarkxy/novel-net", WatchMode: store.RepoWatchExclude},
			},
			Routes: []store.RouteConfig{{Name: "skip bots", Authors: []string{"dependabot[bot]"}, Action: store.RouteActionSkip}},
			GitHub: store.GitHubConfig{User: "margorita", Accounts: []string{"margorita"}},
		}}

	open := func(n int) *int { return &n }
	f.inventory = api.WatchInventory{InventoryVersion: "inv-1", Login: "margorita", State: "ready",
		LastFullCoverageAt: &poll,
		Summary:            engine.WatchSummary{Discovered: 6, InScope: 5, Success: 5},
		Owners:             []engine.WatchOwner{{Name: "klarkxy", State: "ok"}, {Name: "Fei-Craft", State: "ok"}},
		Repos: []engine.WatchRepo{
			{Name: "Fei-Craft/DS-Bot", Sources: []string{"owner"}, InScope: true, ReadPulls: "ok", WriteReview: "ok", Scan: "ok", OpenCount: open(377)},
			{Name: "Fei-Craft/ds-bot-plugins", Sources: []string{"owner"}, InScope: true, ReadPulls: "ok", WriteReview: "ok", Scan: "ok", OpenCount: open(12)},
			{Name: "klarkxy/doro", Sources: []string{"owner"}, InScope: true, ReadPulls: "ok", WriteReview: "ok", Scan: "ok", OpenCount: open(4)},
			{Name: "klarkxy/dorothy", Sources: []string{"owner"}, InScope: true, ReadPulls: "ok", WriteReview: "ok", Scan: "ok", OpenCount: open(11)},
			{Name: "klarkxy/margo", Sources: []string{"owner"}, InScope: true, ReadPulls: "ok", WriteReview: "ok", Scan: "ok", OpenCount: open(3)},
			{Name: "klarkxy/novel-net", Sources: []string{"owner"}, WatchMode: store.RepoWatchExclude, ScopeReason: "excluded", OpenCount: open(1)},
		}}

	f.auth = api.GitHubAuthStatus{Mode: "managed", ConfiguredUser: "margorita", ActiveUser: "margorita", VerifiedLogin: "margorita",
		Source: "keyring", Accounts: []api.GitHubManagedAccount{{Login: "margorita", Source: "keyring", Active: true}}}
	f.providers = []api.ProviderStatus{{Name: "deepseek", Protocol: "openai-chat", BaseURL: "https://api.deepseek.com", KeySource: "keyring"}}
	f.models["deepseek"] = []llm.ProviderModel{{ID: "deepseek-chat", ContextWindow: 128000}, {ID: "deepseek-reasoner", ContextWindow: 128000}}

	f.metrics = api.Metrics{TotalJobs: 516, DoneJobs: 455, ErrorJobs: 20, RunningJobs: 2, QueuedJobs: 4, CanceledJobs: 39,
		SuccessRate: 0.958, UsageJobs: 351, FinishedUsageJobs: 351, MissingUsageJobs: 124, AvgDurationSec: 650,
		Usage: llm.Usage{UncachedInput: 5_295_930_000, Output: 63_740_000},
		ByRepo: []api.RepoMetrics{
			{Repo: "fei-craft/ds-bot", Runs: 402, Usage: llm.Usage{UncachedInput: 4_100_000_000, Output: 57_730_000}, AvgDuration: 637},
			{Repo: "klarkxy/bunny-acp-conductor", Runs: 44, Usage: llm.Usage{UncachedInput: 510_000_000, Output: 4_180_000}, AvgDuration: 718},
			{Repo: "klarkxy/doro", Runs: 27, Usage: llm.Usage{UncachedInput: 410_000_000, Output: 3_120_000}, AvgDuration: 822},
		},
		ByModel: []api.ModelMetrics{{Model: "deepseek/deepseek-chat", Runs: 470, Usage: llm.Usage{UncachedInput: 5_295_930_000, Output: 63_740_000}}},
	}
	return f
}

// newTestApp creates an app over the sample service, refreshed once.
func newTestApp(f *fakeClient) *App {
	a := NewApp(f)
	a.SetWindowVisible(true)
	if _, err := a.Refresh(context.Background()); err != nil && !errors.Is(err, errOffline) {
		panic(fmt.Sprint("refresh: ", err))
	}
	return a
}
