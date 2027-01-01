package tray

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/assistant"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// fakeClient is an in-memory service for tests. Fields hold canned answers;
// calls records the actions taken. Tests may change fields between frames
// while holding mu.
type fakeClient struct {
	mu sync.Mutex

	offline      bool
	status       api.Status
	prs          []engine.PRView
	drafts       []store.DraftSummary
	full         map[string]store.Draft
	attempts     map[string][]engine.AttemptView // by PR key string
	config       api.ConfigSnapshot
	effective    api.EffectiveConfig
	inventory    api.WatchInventory
	auth         api.GitHubAuthStatus
	providers    []api.ProviderStatus
	models       map[string][]llm.ProviderModel
	metrics      api.Metrics
	perfSnap     perf.Snapshot
	live         api.LiveSnapshot
	streamWorker func(context.Context, string, func(review.LiveStreamPacket)) error
	preview      api.WatchPreview
	assistant    assistant.Snapshot

	saveErr error
	calls   []string
}

var errOffline = api.ErrNotRunning

func (f *fakeClient) Workbench(ctx context.Context) ([]api.WorkbenchPull, string, error) {
	prs, inv, err := f.PRsWithInventory(ctx)
	var out []api.WorkbenchPull
	for _, p := range prs {
		if p.Action == policy.ActionIdle && p.Running == nil && p.Dispatch != nil && p.Dispatch.Error == "" {
			p.Dispatch = p.Dispatch.Compact()
		}
		out = append(out, api.WorkbenchPull{PRView: p, Review: api.DescribePull(p, nil)})
	}
	return out, inv, err
}

func (f *fakeClient) PR(ctx context.Context, key state.PRKey) (engine.PRView, error) {
	prs, _, err := f.PRsWithInventory(ctx)
	if err != nil {
		return engine.PRView{}, err
	}
	for _, p := range prs {
		if p.Key == key {
			return p, nil
		}
	}
	return engine.PRView{}, &api.Error{Status: 404}
}

func (f *fakeClient) Timeline(ctx context.Context, key state.PRKey, before string) (api.Timeline, error) {
	ats, err := f.PRAttempts(ctx, key, 40)
	return api.BuildTimeline(nil, ats, 40), err
}
func (f *fakeClient) Attempts(context.Context, int, string) ([]engine.AttemptView, error) {
	return nil, nil
}
func (f *fakeClient) CompareRules(_ context.Context, in api.RuleComparison) ([]api.RuleEffect, error) {
	f.record("compare rules")
	f.mu.Lock()
	defer f.mu.Unlock()
	snap := &engine.Snapshot{Me: f.inventory.Login}
	for i := range f.prs {
		snap.PRs = append(snap.PRs, &f.prs[i])
	}
	return api.CompareRuleExamples(in, snap), nil
}

func (f *fakeClient) TestRules(_ context.Context, in api.RuleTest) ([]store.EffectiveSetting, error) {
	f.record("test rules " + in.Ref)
	return store.ExplainConfig(in.Config, store.ExplainScope{RepoIndex: -1, PersonIndex: -1, Author: in.Author, RepoName: in.Ref})
}
func (f *fakeClient) DraftReview(ctx context.Context, id string, drop []string) (api.DraftReview, error) {
	d, body, err := f.DraftPreview(ctx, id, drop)
	return api.DraftReview{Owner: d.Owner, Repo: d.Repo, Number: d.Number, HeadSHA: d.HeadSHA, Body: body}, err
}
func (f *fakeClient) BatchRetryProgress(_ context.Context, id string) (engine.BatchProgress, error) {
	return engine.BatchProgress{BatchID: id, Account: "reviewer", Done: true}, nil
}
func (f *fakeClient) StopBatchRetry(_ context.Context, id string) (engine.BatchProgress, error) {
	f.record("stop " + id)
	return engine.BatchProgress{BatchID: id, Account: "reviewer", Stopped: true}, nil
}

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

func (f *fakeClient) RetryReview(_ context.Context, pr string, _ state.ReviewParams, target engine.ReviewTarget) (state.PRKey, string, error) {
	f.record("retry " + pr + " " + target.AttemptID + " " + target.Head + " " + target.Account)
	key, err := state.ParsePRKey(pr)
	return key, "retry-1", err
}

func (f *fakeClient) CancelReviewTarget(_ context.Context, pr string, target engine.ReviewTarget) error {
	f.record("cancel " + pr + " " + target.RequestID + " " + target.AttemptID + " " + target.Head)
	return nil
}

func (f *fakeClient) PreviewBatchRetry(context.Context, engine.BatchFilter) (engine.BatchPreview, error) {
	f.record("batch preview")
	return engine.BatchPreview{ID: "batch-preview", Retryable: 1, Account: "reviewer", Items: []engine.BatchItem{{AttemptID: "att-fail", Status: "ready", Key: mustKey("acme/web-app#4616")}}}, nil
}

func (f *fakeClient) CommitBatchRetry(_ context.Context, commit engine.BatchCommit) (engine.BatchProgress, error) {
	f.record("batch commit")
	return engine.BatchProgress{BatchID: commit.BatchID, Account: commit.Account}, nil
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

func (f *fakeClient) PostDraftAs(_ context.Context, id string, _ []string, login, head string) (runner.PostResult, error) {
	if login == "" || head == "" {
		return runner.PostResult{}, errors.New("missing publication guard")
	}
	f.record("post " + id)
	return runner.PostResult{ReviewID: 1, HTMLURL: "https://github.com/o/r/pull/1#review"}, nil
}

func (f *fakeClient) PostDraftConfirmed(ctx context.Context, id string, drop []string, login, head, digest string) (runner.PostResult, error) {
	f.record("confirmed " + digest)
	return f.PostDraftAs(ctx, id, drop, login, head)
}

func (f *fakeClient) TakeOverDraft(_ context.Context, id, head, login string) error {
	f.record("takeover " + id)
	return nil
}

func (f *fakeClient) ReconcileDraftAs(_ context.Context, id, _, _ string) (runner.PostResult, error) {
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

func (f *fakeClient) AcceptRepoInvitationAs(_ context.Context, repo, login string) (api.AcceptInvitationResult, error) {
	f.record("accept " + repo + " " + login)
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

func (f *fakeClient) StreamWorker(ctx context.Context, id string, onPacket func(review.LiveStreamPacket)) error {
	if f.streamWorker != nil {
		return f.streamWorker(ctx, id, onPacket)
	}
	return &api.Error{Status: 404, Message: "expired"}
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
	return []store.DoctorResult{{Provider: name, Model: model, Protocol: store.ProtocolOpenAIChat, SystemOK: true, ToolsOK: true}}, store.ProtocolOpenAIChat, nil
}

func cloneAssistantSnapshot(snap assistant.Snapshot) assistant.Snapshot {
	out := snap
	if snap.Messages != nil {
		out.Messages = make([]assistant.Message, len(snap.Messages))
		for i, m := range snap.Messages {
			mc := m
			if m.Blocks != nil {
				mc.Blocks = make([]assistant.Block, len(m.Blocks))
				for j, b := range m.Blocks {
					bc := b
					if b.Tool != nil {
						tb := *b.Tool
						tb.Args = slices.Clone(tb.Args)
						tb.Changes = slices.Clone(tb.Changes)
						if tb.Confirm != nil {
							cf := *tb.Confirm
							cf.Details = slices.Clone(cf.Details)
							tb.Confirm = &cf
						}
						bc.Tool = &tb
					}
					mc.Blocks[j] = bc
				}
			}
			out.Messages[i] = mc
		}
	}
	return out
}

func (f *fakeClient) Assistant(context.Context) (assistant.Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return cloneAssistantSnapshot(f.assistant), nil
}

func (f *fakeClient) StreamAssistant(ctx context.Context, onEvent func(assistant.StreamEvent)) error {
	f.mu.Lock()
	snap := cloneAssistantSnapshot(f.assistant)
	f.mu.Unlock()
	if onEvent != nil {
		onEvent(assistant.StreamEvent{Op: "snapshot", Snapshot: &snap})
	}
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakeClient) SendAssistantMessage(_ context.Context, text, model string) (assistant.Snapshot, error) {
	f.record("assistant send " + text)
	f.mu.Lock()
	defer f.mu.Unlock()
	if model != "" {
		f.assistant.Model = model
	}
	now := time.Now()
	f.assistant.Messages = append(f.assistant.Messages,
		assistant.Message{ID: fmt.Sprintf("u-%d", len(f.assistant.Messages)), Role: "user", CreatedAt: now, Blocks: []assistant.Block{{Kind: assistant.BlockText, Text: text}}},
		assistant.Message{ID: fmt.Sprintf("a-%d", len(f.assistant.Messages)+1), Role: "assistant", CreatedAt: now, Model: "@daily", Blocks: []assistant.Block{{Kind: assistant.BlockText, Text: "Received: " + text}}},
	)
	return cloneAssistantSnapshot(f.assistant), nil
}

func (f *fakeClient) ComposeAssistant(ctx context.Context, req assistant.ComposeRequest) (assistant.Snapshot, error) {
	snap, err := f.SendAssistantMessage(ctx, req.Text, req.Model)
	if err == nil && len(snap.Messages) >= 2 {
		snap.Messages[len(snap.Messages)-2].Context = req.Focus
	}
	return snap, err
}

func (f *fakeClient) ResolveAssistantProposal(context.Context, assistant.ProposalDecision) (assistant.ProposalResult, error) {
	return assistant.ProposalResult{}, assistant.ErrConfirmNotFound
}

func (f *fakeClient) ConfirmAssistantAction(_ context.Context, id string, approved bool) (assistant.Snapshot, error) {
	stateLabel := "reject"
	if approved {
		stateLabel = "approve"
	}
	f.record("assistant " + stateLabel + " " + id)
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.assistant.Messages {
		for j := range f.assistant.Messages[i].Blocks {
			tb := f.assistant.Messages[i].Blocks[j].Tool
			if tb != nil && tb.Confirm != nil && tb.Confirm.ID == id {
				if approved {
					tb.Status = assistant.ToolStatusDone
					tb.Confirm.Resolved = "approved"
				} else {
					tb.Status = assistant.ToolStatusRejected
					tb.Confirm.Resolved = "rejected"
				}
			}
		}
	}
	return cloneAssistantSnapshot(f.assistant), nil
}

func (f *fakeClient) StopAssistant(context.Context) (assistant.Snapshot, error) {
	f.record("assistant stop")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.assistant.Running = false
	return cloneAssistantSnapshot(f.assistant), nil
}

func (f *fakeClient) ClearAssistant(context.Context) (assistant.Snapshot, error) {
	f.record("assistant clear")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.assistant.Messages = nil
	return cloneAssistantSnapshot(f.assistant), nil
}

func (f *fakeClient) SetAssistantModel(_ context.Context, model string) (assistant.Snapshot, error) {
	f.record("assistant model " + model)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.assistant.Model = model
	return cloneAssistantSnapshot(f.assistant), nil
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
		Workbench: true, Assistant: true, AssistantDrafts: true, TargetedActions: true, RulePreviews: true,
		Version: "v0.9.0", APIVersion: api.APIVersion, Language: "zh-CN", Readiness: api.DaemonReady,
		InventoryVersion: "inv-1", Concurrency: 10, Running: 2,
		Health: &api.DaemonHealth{Readiness: api.DaemonReady, LastSuccessfulPollAt: &poll},
	}
	f.status.Watch.Hour, f.status.Watch.HourLimit = 13, 1000
	f.status.Watch.Day, f.status.Watch.DayLimit = 468, 10000
	f.status.Watch.DayTokens = 5_359_670_000
	f.status.Watch.RepoDayTokens = map[string]int64{"acme/web-app": 4_157_730_000, "example/cli": 413_120_000}

	attempt := func(id, pr, outcome string, start time.Duration, dur time.Duration) engine.AttemptView {
		a := engine.AttemptView{ID: id, PR: pr, Head: "aaa111", Trigger: policy.TriggerWatch, Model: "@daily",
			StartedAt: ago(start), Outcome: outcome, Usage: &state.Usage{UncachedInput: 3_100_000, Output: 42_000}}
		if outcome != "" && outcome != "running" {
			a.FinishedAt = a.StartedAt.Add(dur)
		}
		return a
	}
	running := attempt("att-run", "example/core#414", "", 4*time.Minute, 0)
	running.Stage = "reviewing"
	failed := attempt("att-fail", "acme/web-app#4616", state.OutcomeFailed, 30*time.Minute, 11*time.Minute)
	failed.ErrorClass, failed.Error = policy.ErrClassTimeout, "review direction 3/5 timed out after 20m"
	done := attempt("att-done", "example/cli#12", state.OutcomeSucceeded, 3*time.Hour, 9*time.Minute)
	done.DraftID = "draft-cli-12"
	ready := attempt("att-ready", "example/chat#7", state.OutcomeSucceeded, 50*time.Minute, 12*time.Minute)
	ready.DraftID = "draft-chat-7"

	pr := func(key, title, author, st string, reason policy.Reason) engine.PRView {
		return engine.PRView{Key: mustKey(key), Title: title, Author: author, Head: "aaa111", State: "open",
			Tracked: true, Eligible: true, Reason: reason, Current: &engine.RunStatus{State: st, Reason: string(reason)}}
	}
	p1 := pr("example/core#414", "docs: reposition README around CLI core", "example", "running", "")
	p1.Running, p1.Current.Latest = &running, &running
	p2 := pr("acme/web-app#4616", "fix(code-mode): harden IPC slot restoration", "alice", "failed", policy.ReasonFailed)
	p2.Last, p2.Current.Latest, p2.Current.LastFailure, p2.Current.Attempts = &failed, &failed, &failed, 3
	p3 := pr("example/chat#7", "feat: add streaming replies", "bob", "done", policy.ReasonAlreadyReviewed)
	p3.Last, p3.Current.Latest = &ready, &ready
	p4 := pr("acme/web-app#2644", "fix(app): show a notice for long-running MCP tool calls", "carol", "ci", policy.ReasonChecksPending)
	p4.Action, p4.At = policy.ActionWait, now.Add(25*time.Minute)
	p5 := pr("example/cli#12", "refactor: split code mode runtime", "example", "done", policy.ReasonAlreadyReviewed)
	p5.Last, p5.Current.Latest = &done, &done
	p6 := pr("example/archive#8", "chore: bump deps", "dependabot", "filtered", policy.ReasonRuleSkip)
	p6.Action = policy.ActionIdle
	p7 := pr("acme/web-app#3377", "feat(sidebar): show CLI Bot identity and role tags", "dave", "candidate", policy.ReasonDebounce)
	p7.Action, p7.At = policy.ActionWait, now.Add(3*time.Minute)
	f.prs = []engine.PRView{p1, p2, p3, p4, p5, p6, p7}

	f.attempts[p2.Key.String()] = []engine.AttemptView{failed, attempt("att-fail-0", p2.Key.String(), state.OutcomeFailed, 2*time.Hour, 10*time.Minute)}
	f.attempts[p3.Key.String()] = []engine.AttemptView{ready}
	f.attempts[p5.Key.String()] = []engine.AttemptView{done}

	f.drafts = []store.DraftSummary{
		{ID: "draft-chat-7", Owner: "example", Repo: "chat", Number: 7, Title: p3.Title, HeadSHA: "aaa111",
			Status: store.DraftOpen, CreatedAt: ready.FinishedAt, PostableCount: 3,
			FindingCounts: map[string]int{"critical": 1, "error": 1, "warning": 1}},
		{ID: "draft-cli-12", Owner: "example", Repo: "cli", Number: 12, Title: p5.Title, HeadSHA: "aaa111",
			Status: store.DraftPosted, CreatedAt: done.FinishedAt, PostedAt: done.FinishedAt.Add(time.Minute),
			PostedHTMLURL: "https://github.com/example/cli/pull/12#pullrequestreview-1", FindingCounts: map[string]int{"warning": 2}},
	}

	f.config = api.ConfigSnapshot{Revision: "rev-1", Path: `C:\Users\me\.margo\config.json`, ActiveGitHubUser: "reviewer",
		Config: store.Config{
			Model: "@daily", Effort: "", Language: "zh", Concurrency: 10, Plan: "",
			Watch: store.WatchConfig{Interval: "2m", Debounce: "5m", MaxJobs: 10, JobTimeout: "90m", AutoPost: true,
				Owners: []string{"example", "Acme"}, Limits: store.WatchLimitsConfig{PerHour: 1000, PerDay: 10000}},
			Providers: []store.ProviderConfig{{Name: "deepseek", Protocol: "openai-chat", BaseURL: "https://api.deepseek.com"}},
			Pools:     map[string]store.PoolConfig{"daily": {Models: []string{"deepseek/deepseek-chat"}}},
			Repos: []store.RepoConfig{
				{Name: "Acme/Web-App", Model: "@daily", MaxLines: 5000},
				{Name: "example/archive", WatchMode: store.RepoWatchExclude},
			},
			Routes: []store.RouteConfig{{Name: "skip bots", Authors: []string{"dependabot[bot]"}, Action: store.RouteActionSkip}},
			GitHub: store.GitHubConfig{User: "reviewer", Accounts: []string{"reviewer"}},
		}}

	open := func(n int) *int { return &n }
	f.inventory = api.WatchInventory{InventoryVersion: "inv-1", Login: "reviewer", State: "ready",
		LastFullCoverageAt: &poll,
		Summary:            engine.WatchSummary{Discovered: 6, InScope: 5, Success: 5},
		Owners:             []engine.WatchOwner{{Name: "example", State: "ok"}, {Name: "Acme", State: "ok"}},
		Repos: []engine.WatchRepo{
			{Name: "Acme/Web-App", Sources: []string{"owner"}, InScope: true, ReadPulls: "ok", WriteReview: "ok", Scan: "ok", OpenCount: open(377)},
			{Name: "Acme/web-plugins", Sources: []string{"owner"}, InScope: true, ReadPulls: "ok", WriteReview: "ok", Scan: "ok", OpenCount: open(12)},
			{Name: "example/cli", Sources: []string{"owner"}, InScope: true, ReadPulls: "ok", WriteReview: "ok", Scan: "ok", OpenCount: open(4)},
			{Name: "example/chat", Sources: []string{"owner"}, InScope: true, ReadPulls: "ok", WriteReview: "ok", Scan: "ok", OpenCount: open(11)},
			{Name: "example/core", Sources: []string{"owner"}, InScope: true, ReadPulls: "ok", WriteReview: "ok", Scan: "ok", OpenCount: open(3)},
			{Name: "example/archive", Sources: []string{"owner"}, WatchMode: store.RepoWatchExclude, ScopeReason: "excluded", OpenCount: open(1)},
		}}

	f.auth = api.GitHubAuthStatus{Mode: "managed", ConfiguredUser: "reviewer", ActiveUser: "reviewer", VerifiedLogin: "reviewer",
		Source: "keyring", Accounts: []api.GitHubManagedAccount{{Login: "reviewer", Source: "keyring", Active: true}}}
	f.providers = []api.ProviderStatus{{Name: "deepseek", Protocol: "openai-chat", BaseURL: "https://api.deepseek.com", KeySource: "keyring"}}
	f.models["deepseek"] = []llm.ProviderModel{{ID: "deepseek-chat", ContextWindow: 128000}, {ID: "deepseek-reasoner", ContextWindow: 128000}}

	f.metrics = api.Metrics{TotalJobs: 516, DoneJobs: 455, ErrorJobs: 20, RunningJobs: 2, QueuedJobs: 4, CanceledJobs: 39,
		SuccessRate: 0.958, UsageJobs: 351, FinishedUsageJobs: 351, MissingUsageJobs: 124, AvgDurationSec: 650,
		Usage: llm.Usage{CacheRead: 4_766_337_000, UncachedInput: 529_593_000, Output: 63_740_000},
		ByRepo: []api.RepoMetrics{
			{Repo: "acme/web-app", Runs: 402, UsageRuns: 301, Errors: 19, Usage: llm.Usage{UncachedInput: 4_100_000_000, Output: 57_730_000}, AvgDuration: 637},
			{Repo: "example/runner", Runs: 44, UsageRuns: 30, Errors: 1, Usage: llm.Usage{UncachedInput: 510_000_000, Output: 4_180_000}, AvgDuration: 718},
			{Repo: "example/cli", Runs: 27, UsageRuns: 20, Usage: llm.Usage{UncachedInput: 410_000_000, Output: 3_120_000}, AvgDuration: 822},
		},
		ByModel: []api.ModelMetrics{
			{Model: "deepseek/deepseek-v4.1-flash", Runs: 366, UsageRuns: 260, Errors: 14, Usage: llm.Usage{CacheRead: 3_854_337_000, UncachedInput: 441_593_000, Output: 50_000_000}},
			{Model: "openai/gpt-6.3-astra", Runs: 109, UsageRuns: 91, Errors: 6, Usage: llm.Usage{CacheRead: 912_000_000, UncachedInput: 88_000_000, Output: 13_740_000}},
		},
	}
	f.full["draft-chat-7"] = store.Draft{ID: "draft-chat-7", Owner: "example", Repo: "chat", Number: 7, HeadSHA: p3.Head, Title: p3.Title, Status: store.DraftOpen, Assessment: &finding.Assessment{Verdict: "changes_requested", Summary: "流式回复的重试路径需要处理连接中断。"}, Findings: []finding.Finding{
		{ID: "c1", Kind: finding.KindBug, Path: "internal/stream/flush.go", StartLine: 120, Severity: finding.SeverityCritical, Title: "连接关闭后仍然写入响应", Scenario: "连接中断时，写入循环没有退出。", Fix: "监听请求上下文的取消事件。"},
		{ID: "e1", Kind: finding.KindBug, Path: "internal/stream/session.go", StartLine: 54, Severity: finding.SeverityError, Title: "重试后消息重复发送"},
		{ID: "w1", Kind: finding.KindBug, Path: "cmd/server/main.go", StartLine: 22, Severity: finding.SeverityWarning, Title: "响应超时未配置"},
	}}
	for j, v := range []int{10, 9, 8, 22, 31, 12, 23, 27, 19, 42, 26, 46, 35, 52, 33, 40, 38, 50, 35, 45, 29, 38, 33, 24} {
		f.metrics.Trend = append(f.metrics.Trend, api.MetricBucket{Start: ago(time.Duration(23-j) * time.Hour).Truncate(time.Hour), Reviews: v/2 + j%9, Tokens: int64(v) * 7_000_000})
	}
	f.perfSnap = perf.Snapshot{Live: perf.Sample{SystemCPU: 27, MargoCPU: 4.7, MemoryMB: 476}, SystemSupported: true, DiskFree: 125 << 30, DiskTotal: 512 << 30}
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
